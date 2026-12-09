package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/identity"
)

// Stage 2 of docs/proposals/a2a-companion-delegation-2026-12-08.md, new against new: a Go client
// speaking A2A JSON-RPC to a real companion (the arrival fixture of hand_test.go — real socket, real
// queue, real receipts) through the door, over both listeners the door has — the fleet door other
// machines reach with mTLS, and the loopback door this machine reaches. Every operation in the
// proposal's section 3.1, and the refusals it promises.

const (
	a2aServerHost = "a2a-server"
	a2aCompanionN = "daemon-s_design" // the arrival fixture's socket, as the URL names it
)

// a2aWorld is one companion behind one door, and the parties that call it.
type a2aWorld struct {
	ar     *arrival
	sock   string
	url    string
	owner  *a2aClient // hands the work over
	other  *a2aClient // admitted too, but not the owner of anything
	nobody *a2aClient // never admitted
}

// a2aClient is one party: an identity and an HTTP client pinned to the server's key.
type a2aClient struct {
	fp   string
	http *http.Client
}

func newA2AClient(t *testing.T, dir, host, serverFP string) *a2aClient {
	t.Helper()
	id, err := identity.Load(dir, host)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{
		Certificates:       []tls.Certificate{id.Cert},
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // pinned below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			if got := identity.FingerprintOf(leaf); got != serverFP {
				return fmt.Errorf("the door is %s, not %s", got, serverFP)
			}
			return nil
		},
	}
	tr := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(tr.CloseIdleConnections)
	return &a2aClient{fp: id.Fingerprint(), http: &http.Client{Transport: tr}}
}

// newA2AWorld publishes a companion and opens a door to it over transport: "remote" (the fleet door,
// mTLS between two machines' keys) or "loopback" (the door a daemon of this account holds).
func newA2AWorld(t *testing.T, transport string) *a2aWorld {
	t.Helper()
	daemon.OpenRelay(true)
	t.Cleanup(func() { daemon.OpenRelay(false) })
	prev := a2aLookEvery
	a2aLookEvery = 50 * time.Millisecond
	t.Cleanup(func() { a2aLookEvery = prev })

	ar := newArrival(t)
	ar.publish("design", "s_design")
	w := &a2aWorld{ar: ar, sock: filepath.Join(ar.cfgDir, a2aCompanionN+".sock")}
	serverID, err := identity.Load(ar.cfgDir, a2aServerHost) // before any goroutine loads it too
	if err != nil {
		t.Fatal(err)
	}
	fp := serverID.Fingerprint()
	admit := func(c *a2aClient) {
		if _, err := identity.Admit(ar.cfgDir, identity.Peer{Fingerprint: c.fp, Label: "peer"}); err != nil {
			t.Fatal(err)
		}
	}
	w.other = newA2AClient(t, t.TempDir(), "other-laptop", fp)
	admit(w.other)
	w.nobody = newA2AClient(t, t.TempDir(), "stranger", fp)
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	t.Cleanup(func() { cancel(); running.Wait() })
	switch transport {
	case "remote":
		w.owner = newA2AClient(t, t.TempDir(), "laptop", fp)
		admit(w.owner)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		running.Add(1)
		go func() { defer running.Done(); fleetServeOn(ctx, ln, ar.cfgDir, a2aServerHost, io.Discard) }()
		w.url = "https://" + ln.Addr().String() + a2aPath + a2aCompanionN
	case "loopback":
		// On this machine the caller presents this machine's own key (D2).
		w.owner = newA2AClient(t, ar.cfgDir, a2aServerHost, fp)
		running.Add(1)
		go func() { defer running.Done(); a2aLoopback(ctx, ar.cfgDir, a2aServerHost, w.sock, io.Discard) }()
		until(t, "the loopback door to open", func() bool { return a2aLoopbackAddr(ar.cfgDir) != "" })
		w.url = "https://" + a2aLoopbackAddr(ar.cfgDir) + a2aPath + a2aCompanionN
	default:
		t.Fatalf("no transport %q", transport)
	}
	return w
}

// rpcOpt changes one request from the well-formed default.
type rpcOpt func(*http.Request)

func withoutVersion() rpcOpt   { return func(r *http.Request) { r.Header.Del(a2a.HeaderVersion) } }
func withoutExtension() rpcOpt { return func(r *http.Request) { r.Header.Del(a2a.HeaderExtensions) } }
func withVersion(v string) rpcOpt {
	return func(r *http.Request) { r.Header.Set(a2a.HeaderVersion, v) }
}

var rpcIDs struct {
	sync.Mutex
	n int
}

// send posts one JSON-RPC call and returns the open response.
func (c *a2aClient) send(t *testing.T, url, method string, params any, opts ...rpcOpt) (*http.Response, error) {
	t.Helper()
	rpcIDs.Lock()
	rpcIDs.n++
	id := rpcIDs.n
	rpcIDs.Unlock()
	p, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(a2a.Request{JSONRPC: "2.0", ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: p})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(a2a.HeaderVersion, "1.0")
	req.Header.Set(a2a.HeaderExtensions, a2a.ExtensionsHeader())
	for _, o := range opts {
		o(req)
	}
	return c.http.Do(req)
}

// rpcAnswer is a JSON-RPC response as a client reads it.
type rpcAnswer struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    []struct {
			Reason string `json:"reason"`
			Domain string `json:"domain"`
		} `json:"data"`
	} `json:"error"`
}

func (a rpcAnswer) reason() string {
	if a.Error == nil || len(a.Error.Data) == 0 {
		return ""
	}
	return a.Error.Data[0].Reason
}

// call is one call that answers once.
func (c *a2aClient) call(t *testing.T, url, method string, params any, opts ...rpcOpt) rpcAnswer {
	t.Helper()
	resp, err := c.send(t, url, method, params, opts...)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s answered %s with %q: %s", method, resp.Status, ct, b)
	}
	var a rpcAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatalf("%s: not JSON-RPC: %s", method, b)
	}
	return a
}

// wantError checks a refusal's code and ErrorInfo reason.
func wantError(t *testing.T, what string, a rpcAnswer, code int, reason string) {
	t.Helper()
	if a.Error == nil {
		t.Fatalf("%s: answered %s, want error %d %s", what, a.Result, code, reason)
	}
	if a.Error.Code != code || a.reason() != reason {
		t.Fatalf("%s: error %d %q (%s), want %d %q", what, a.Error.Code, a.reason(), a.Error.Message, code, reason)
	}
}

// stream is an SSE response read event by event as the door flushes them.
type stream struct {
	events chan rpcAnswer
	body   io.Closer
}

func (c *a2aClient) open(t *testing.T, url, method string, params any) *stream {
	t.Helper()
	resp, err := c.send(t, url, method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != a2a.EventStreamType {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("%s opened no stream (%q): %s", method, ct, b)
	}
	s := &stream{events: make(chan rpcAnswer, 16), body: resp.Body}
	t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var a rpcAnswer
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &a) == nil {
				s.events <- a
			}
		}
	}()
	return s
}

// next is the stream's next event, or a failure if it ended or said nothing in time.
func (s *stream) next(t *testing.T) a2a.StreamResponse {
	t.Helper()
	select {
	case a, ok := <-s.events:
		if !ok {
			t.Fatal("the stream ended early")
		}
		if a.Error != nil {
			t.Fatalf("an error inside the stream: %+v", a.Error)
		}
		var ev a2a.StreamResponse
		if err := json.Unmarshal(a.Result, &ev); err != nil {
			t.Fatal(err)
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("the stream said nothing for five seconds")
	}
	return a2a.StreamResponse{}
}

// ends checks the stream closes with nothing more said.
func (s *stream) ends(t *testing.T) {
	t.Helper()
	select {
	case a, ok := <-s.events:
		if ok {
			t.Fatalf("the stream went on after the task ended: %s", a.Result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream stayed open after the task ended")
	}
}

func handFor(label, text string, now bool) a2a.SendMessageRequest {
	return a2a.SendMessageOf(a2a.Hand{Label: label, Text: text, ReturnImmediately: now}, "m-"+label+"-"+text)
}

func taskOf(t *testing.T, raw json.RawMessage) a2a.Task {
	t.Helper()
	var tk a2a.Task
	if err := json.Unmarshal(raw, &tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func sentTask(t *testing.T, a rpcAnswer) a2a.Task {
	t.Helper()
	if a.Error != nil {
		t.Fatalf("SendMessage was refused: %d %s", a.Error.Code, a.Error.Message)
	}
	var r a2a.SendMessageResponse
	if err := json.Unmarshal(a.Result, &r); err != nil || r.Task == nil {
		t.Fatalf("SendMessage answered no task: %s", a.Result)
	}
	return *r.Task
}

func answerOf(t *testing.T, tk a2a.Task) string {
	t.Helper()
	if len(tk.Artifacts) != 1 || len(tk.Artifacts[0].Parts) != 1 || tk.Artifacts[0].Parts[0].Text == nil {
		t.Fatalf("a completed task carries no answer: %+v", tk)
	}
	return *tk.Artifacts[0].Parts[0].Text
}

// started waits for the n-th handed piece to have reached the companion as a prompt.
func (w *a2aWorld) started(t *testing.T, n int) {
	t.Helper()
	until(t, "the piece to start", func() bool { return len(w.ar.prompts()) >= n })
}

var a2aTransports = []string{"remote", "loopback"}

// Every operation of section 3.1 on both listeners: hand over, look, list, follow to the answer.
func TestA2AOperationsOverBothDoors(t *testing.T) {
	for _, tr := range a2aTransports {
		t.Run(tr, func(t *testing.T) {
			t.Run("SendMessage-GetTask-ListTasks-SubscribeToTask", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				tk := sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "name the tokens", true)))
				if tk.ID == "" || tk.ContextID == "" {
					t.Fatalf("a task with no id or context: %+v", tk)
				}
				if s := tk.Status.State; s != a2a.StateSubmitted && s != a2a.StateWorking {
					t.Fatalf("just handed over, it reads %s", s)
				}
				got := w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: tk.ID})
				if got.Error != nil || taskOf(t, got.Result).ID != tk.ID {
					t.Fatalf("GetTask did not find its own task: %+v %s", got.Error, got.Result)
				}
				var list a2aListTasksResponse
				if l := w.owner.call(t, w.url, a2a.MethodListTasks, map[string]any{}); l.Error != nil {
					t.Fatalf("ListTasks: %+v", l.Error)
				} else if err := json.Unmarshal(l.Result, &list); err != nil {
					t.Fatal(err)
				}
				if list.TotalSize != 1 || len(list.Tasks) != 1 || list.Tasks[0].ID != tk.ID || list.PageSize != 50 {
					t.Fatalf("ListTasks lists %+v", list)
				}

				s := w.owner.open(t, w.url, a2a.MethodSubscribeToTask, a2a.TaskIDRequest{ID: tk.ID})
				if first := s.next(t); first.Task == nil || first.Task.ID != tk.ID {
					t.Fatalf("the first event is not the task as it stands: %+v", first)
				}
				w.started(t, 1)
				w.ar.finishes(w.ar.side("s_design"), "the tokens are named")
				var art *a2a.TaskArtifactUpdateEvent
				for {
					ev := s.next(t)
					if ev.ArtifactUpdate != nil {
						art = ev.ArtifactUpdate
					}
					if ev.StatusUpdate != nil && a2a.Terminal(ev.StatusUpdate.Status.State) {
						if ev.StatusUpdate.Status.State != a2a.StateCompleted {
							t.Fatalf("the work ended %s", ev.StatusUpdate.Status.State)
						}
						break
					}
				}
				if art == nil || *art.Artifact.Parts[0].Text != "the tokens are named" {
					t.Fatalf("the answer did not come before the ending: %+v", art)
				}
				s.ends(t)

				done := taskOf(t, w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: tk.ID}).Result)
				if done.Status.State != a2a.StateCompleted || answerOf(t, done) != "the tokens are named" {
					t.Fatalf("GetTask after the end: %+v", done)
				}
				// An ended task cannot be subscribed to (spec 3.1.6): an error, not a stream.
				wantError(t, "subscribing to an ended task",
					w.owner.call(t, w.url, a2a.MethodSubscribeToTask, a2a.TaskIDRequest{ID: tk.ID}), -32004, "UNSUPPORTED_OPERATION")
			})

			t.Run("SendMessage-blocking", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				got := make(chan rpcAnswer, 1)
				go func() { got <- w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "run the build", false)) }()
				w.started(t, 1)
				select {
				case a := <-got:
					t.Fatalf("a blocking SendMessage answered before the work ended: %s", a.Result)
				case <-time.After(200 * time.Millisecond):
				}
				w.ar.finishes(w.ar.side("s_design"), "the build is green")
				select {
				case a := <-got:
					tk := sentTask(t, a)
					if tk.Status.State != a2a.StateCompleted || answerOf(t, tk) != "the build is green" {
						t.Fatalf("blocking SendMessage answered %+v", tk)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("a blocking SendMessage never answered")
				}
			})

			t.Run("SendStreamingMessage", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				s := w.owner.open(t, w.url, a2a.MethodSendStreamingMessage, handFor("alice", "draw the chart", false))
				first := s.next(t)
				if first.Task == nil {
					t.Fatalf("the stream did not open with the task: %+v", first)
				}
				w.started(t, 1)
				w.ar.finishes(w.ar.side("s_design"), "chart drawn")
				for {
					ev := s.next(t)
					if ev.StatusUpdate != nil && ev.StatusUpdate.Status.State == a2a.StateCompleted {
						break
					}
				}
				s.ends(t)
			})

			t.Run("CancelTask-queued", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				w.ar.work.setBusy("the-person-is-working")
				tk := sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "wait your turn", true)))
				if tk.Status.State != a2a.StateSubmitted {
					t.Fatalf("work behind a busy workspace reads %s, not SUBMITTED", tk.Status.State)
				}
				s := w.owner.open(t, w.url, a2a.MethodSubscribeToTask, a2a.TaskIDRequest{ID: tk.ID})
				if first := s.next(t); first.Task == nil || first.Task.Status.State != a2a.StateSubmitted {
					t.Fatalf("subscribed to queued work: %+v", first)
				}
				c := w.owner.call(t, w.url, a2a.MethodCancelTask, a2a.TaskIDRequest{ID: tk.ID})
				if c.Error != nil || taskOf(t, c.Result).Status.State != a2a.StateCanceled {
					t.Fatalf("CancelTask on queued work: %+v %s", c.Error, c.Result)
				}
				// The subscriber hears it at once, and the stream ends.
				if ev := s.next(t); ev.StatusUpdate == nil || ev.StatusUpdate.Status.State != a2a.StateCanceled {
					t.Fatalf("the subscriber was not told: %+v", ev)
				}
				s.ends(t)
				if g := taskOf(t, w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: tk.ID}).Result); g.Status.State != a2a.StateCanceled {
					t.Fatalf("GetTask after cancel reads %s", g.Status.State)
				}
				// And it never runs once the workspace frees up.
				w.ar.work.setBusy("")
				w.ar.taking.queued.wake()
				time.Sleep(300 * time.Millisecond)
				if n := len(w.ar.prompts()); n != 0 {
					t.Fatalf("withdrawn work started anyway (%d prompts)", n)
				}
				wantError(t, "canceling twice", w.owner.call(t, w.url, a2a.MethodCancelTask, a2a.TaskIDRequest{ID: tk.ID}),
					-32002, "TASK_NOT_CANCELABLE")
			})
		})
	}
}

// The refusals the proposal promises, on both listeners.
func TestA2ARefusesWhatItShould(t *testing.T) {
	for _, tr := range a2aTransports {
		t.Run(tr, func(t *testing.T) {
			t.Run("work-in-progress-is-not-cancelable", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				tk := sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "busy now", true)))
				w.started(t, 1)
				until(t, "it to read as working", func() bool {
					return taskOf(t, w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: tk.ID}).Result).Status.State == a2a.StateWorking
				})
				wantError(t, "canceling work in progress",
					w.owner.call(t, w.url, a2a.MethodCancelTask, a2a.TaskIDRequest{ID: tk.ID}), -32002, "TASK_NOT_CANCELABLE")
			})

			t.Run("another-fingerprint-sees-nothing", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				w.ar.work.setBusy("the-person-is-working") // queued, so cancel would otherwise succeed
				tk := sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "mine", true)))
				for _, m := range []string{a2a.MethodGetTask, a2a.MethodCancelTask, a2a.MethodSubscribeToTask} {
					wantError(t, m+" by another key", w.other.call(t, w.url, m, a2a.TaskIDRequest{ID: tk.ID}), -32001, "TASK_NOT_FOUND")
				}
				// Indistinguishable from a task that does not exist at all.
				wantError(t, "an invented task", w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: "no-such"}), -32001, "TASK_NOT_FOUND")
				var list a2aListTasksResponse
				if err := json.Unmarshal(w.other.call(t, w.url, a2a.MethodListTasks, map[string]any{}).Result, &list); err != nil {
					t.Fatal(err)
				}
				if list.TotalSize != 0 || len(list.Tasks) != 0 || list.Tasks == nil {
					t.Fatalf("another key lists %+v", list)
				}
				// The owner's task is still there and still waiting: the other key's cancel did nothing.
				if g := taskOf(t, w.owner.call(t, w.url, a2a.MethodGetTask, a2a.TaskIDRequest{ID: tk.ID}).Result); g.Status.State != a2a.StateSubmitted {
					t.Fatalf("after another key's cancel the owner's task reads %s", g.Status.State)
				}
			})

			t.Run("an-unadmitted-key-never-reaches-a-route", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				resp, err := w.nobody.send(t, w.url, a2a.MethodListTasks, map[string]any{})
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					t.Fatalf("a key nobody admitted got an answer: %s %s", resp.Status, b)
				}
			})

			t.Run("version", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				wantError(t, "no A2A-Version", w.owner.call(t, w.url, a2a.MethodListTasks, map[string]any{}, withoutVersion()), -32009, "VERSION_NOT_SUPPORTED")
				wantError(t, "A2A-Version 0.3", w.owner.call(t, w.url, a2a.MethodListTasks, map[string]any{}, withVersion("0.3")), -32009, "VERSION_NOT_SUPPORTED")
				if a := w.owner.call(t, w.url, a2a.MethodListTasks, map[string]any{}, withVersion("1.0.2")); a.Error != nil {
					t.Fatalf("a patch number was refused: %+v", a.Error)
				}
			})

			t.Run("looking-extension-is-required", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				wantError(t, "SendMessage without the extension",
					w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("alice", "a question?", true), withoutExtension()), -32008, "EXTENSION_SUPPORT_REQUIRED")
				if n := len(w.ar.prompts()); n != 0 {
					t.Fatalf("undeclared work ran anyway (%d prompts)", n)
				}
			})

			t.Run("refusal-upgrade-push-card", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				wantError(t, "the old hand method", w.owner.call(t, w.url, "hand", map[string]any{}), -32601, "MAGI_UPGRADE_REQUIRED")
				wantError(t, "push", w.owner.call(t, w.url, "CreateTaskPushNotificationConfig", map[string]any{}), -32003, "PUSH_NOTIFICATION_NOT_SUPPORTED")
				// D7: the card is relayed; a companion that publishes nothing answers with a card of no skills,
				// as the older capabilities answered an empty list (a2acapability_test.go has the rest).
				if card := cardOf(t, w.owner.call(t, w.url, a2a.MethodGetExtendedAgentCard, map[string]any{})); len(card.Skills) != 0 {
					t.Fatalf("a companion that publishes nothing has skills %+v", card.Skills)
				}
				if a := w.owner.call(t, w.url, "NoSuchMethod", map[string]any{}); a.Error == nil || a.Error.Code != -32601 || a.reason() != "" {
					t.Fatalf("an unknown method: %+v", a.Error)
				}
				wantError(t, "a companion nobody published",
					w.owner.call(t, strings.TrimSuffix(w.url, a2aCompanionN)+"daemon-nobody", a2a.MethodListTasks, map[string]any{}), -32600, "")
				// D5: a full queue refuses in the companion's own words, as -32004 MAGI_COMPANION_REFUSED.
				w.ar.work.setBusy("the-person-is-working")
				for i := 0; i < maxWaiting; i++ {
					sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor(fmt.Sprint("asker", i), "fill", true)))
				}
				full := w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("late", "one too many", true))
				wantError(t, "a full companion", full, -32004, "MAGI_COMPANION_REFUSED")
				if full.Error.Data[0].Domain != a2a.DomainMagi {
					t.Fatalf("a refusal in domain %q", full.Error.Data[0].Domain)
				}
			})

			t.Run("a-companion-that-cannot-relay-asks-for-a-restart", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				daemon.OpenRelay(false) // what a companion still running an older magi answers
				wantError(t, "an old companion", w.owner.call(t, w.url, a2a.MethodListTasks, map[string]any{}), -32603, "MAGI_RESTART_REQUIRED")
			})
		})
	}
}

// The loopback door says where it is: in fleet-listen.addr, and in each companion's record.
func TestTheLoopbackDoorIsAdvertisedInTheRecord(t *testing.T) {
	w := newA2AWorld(t, "loopback")
	until(t, "the record to carry the address", func() bool {
		in, err := daemon.Published(w.sock)
		return err == nil && in.A2A == w.url
	})
	if !strings.HasPrefix(w.url, "https://127.0.0.1:") {
		t.Fatalf("the loopback door is not on loopback: %s", w.url)
	}
}

// §5.2, old against new (D4): the three methods work was handed over by before A2A are answered, on
// every way in an older magi or editor still uses, with daemon.Retired in the old shape, and nothing
// is handed over. The door answers its two itself, before dialling: the daemon behind it may be one
// that has not restarted since the upgrade, which would still take the work.
func TestTheOldDelegationMethodsAnswerOnlyTheUpgradeSentence(t *testing.T) {
	ar := newArrival(t)
	ar.publish("design", "s_design")
	sock := filepath.Join(ar.cfgDir, a2aCompanionN+".sock")
	old := []daemon.Request{
		{Method: "hand", Name: "laptop", Text: "do it"},
		{Method: "hand-state", Name: "rcpt-1"},
		{Method: "watch", Name: "rcpt-1"},
	}
	retired := func(where string, req daemon.Request, line []byte) {
		t.Helper()
		var resp daemon.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("%s %s: unreadable answer %q: %v", where, req.Method, line, err)
		}
		if resp.Err != daemon.Retired || resp.OK {
			t.Errorf("%s %s answered %+v, want only the upgrade sentence", where, req.Method, resp)
		}
	}

	// The socket: what an older editor sends.
	for _, req := range old {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatal(err)
		}
		line, _ := bufio.NewReader(conn).ReadBytes(10)
		conn.Close()
		retired("the socket", req, line)
	}

	// --fleet-door: what an older magi sends over ssh. One line, and the door hangs up, so the request
	// queued behind it is never read.
	for _, req := range old {
		var in, out, errOut bytes.Buffer
		enc := json.NewEncoder(&in)
		_ = enc.Encode(doorOpen{Socket: sock})
		_ = enc.Encode(req)
		_ = enc.Encode(daemon.Request{Method: "about"})
		if code := fleetDoor(&in, &out, &errOut, ar.cfgDir); code != 0 {
			t.Errorf("--fleet-door %s exited %d: %s", req.Method, code, errOut.String())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("--fleet-door %s wrote %d lines, want one and the end: %q", req.Method, len(lines), out.String())
		}
		retired("--fleet-door", req, []byte(lines[0]))
	}

	// /fleet over TLS: what an older magi sends to an admitted machine with an address.
	serverID, err := identity.Load(ar.cfgDir, a2aServerHost)
	if err != nil {
		t.Fatal(err)
	}
	c := newA2AClient(t, t.TempDir(), "laptop", serverID.Fingerprint())
	if _, err := identity.Admit(ar.cfgDir, identity.Peer{Fingerprint: c.fp, Label: "laptop"}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); fleetServeOn(ctx, ln, ar.cfgDir, a2aServerHost, io.Discard) }()
	t.Cleanup(func() { cancel(); <-done })
	for _, req := range old {
		body, _ := json.Marshal(struct {
			Socket string `json:"socket"`
			daemon.Request
		}{sock, req})
		r, err := c.http.Post("https://"+ln.Addr().String()+fleetPath, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		line, _ := io.ReadAll(r.Body)
		r.Body.Close()
		retired("/fleet", req, bytes.TrimSpace(line))
	}

	if n := len(ar.prompts()); n != 0 {
		t.Fatalf("work was handed over anyway (%d prompts)", n)
	}
}

// The loopback door with several daemons starting at once — the proposal's unverified race (D1).
//
// Real processes, because the lock is the kernel's and what is being tested is what the kernel does
// with it: exactly one holds the door, and when that one is killed without a chance to clean up,
// exactly one other takes it over on a new port and fleet-listen.addr follows.
const a2aContenderEnv = "MAGI_TEST_A2A_CONTENDER"

func init() {
	testRoles = append(testRoles, func() {
		dir := os.Getenv(a2aContenderEnv)
		if dir == "" {
			return
		}
		a2aClaimEvery = 100 * time.Millisecond
		a2aLoopback(context.Background(), dir, a2aServerHost, "", os.Stdout)
		os.Exit(0)
	})
}

var holdingLine = regexp.MustCompile(`A2A loopback door on (\S+) \(pid (\d+)\)`)

func TestOnlyOneDaemonHoldsTheLoopbackDoorAndAnotherTakesOver(t *testing.T) {
	dir := shortSockDir(t)
	id, err := identity.Load(dir, a2aServerHost) // made once, before anybody races to make it
	if err != nil {
		t.Fatal(err)
	}
	type holder struct{ addr, pid string }
	holders := make(chan holder, 16)
	procs := map[string]*exec.Cmd{}
	for i := 0; i < 4; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), a2aContenderEnv+"="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		procs[fmt.Sprint(cmd.Process.Pid)] = cmd
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		go func() {
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				if m := holdingLine.FindStringSubmatch(sc.Text()); m != nil {
					holders <- holder{m[1], m[2]}
				}
			}
		}()
	}
	first := func() holder {
		select {
		case h := <-holders:
			return h
		case <-time.After(10 * time.Second):
			t.Fatal("no daemon took the loopback door")
		}
		return holder{}
	}
	noSecond := func(why string) {
		select {
		case h := <-holders:
			t.Fatalf("%s: a second daemon (pid %s) opened the door too, on %s", why, h.pid, h.addr)
		case <-time.After(time.Second): // ten claim rounds of every contender
		}
	}
	answers := func(addr string) {
		t.Helper()
		c := newA2AClient(t, dir, a2aServerHost, id.Fingerprint())
		resp, err := c.send(t, "https://"+addr+a2aPath+"nobody", a2a.MethodListTasks, map[string]any{})
		if err != nil {
			t.Fatalf("the door at %s does not answer: %v", addr, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("the door at %s answered %s", addr, resp.Status)
		}
	}

	h1 := first()
	noSecond("four daemons starting together")
	if got := a2aLoopbackAddr(dir); got != h1.addr {
		t.Fatalf("fleet-listen.addr says %q, the holder listens on %s", got, h1.addr)
	}
	answers(h1.addr)

	// Killed outright: no defer runs, the address file is left naming a dead port, and the kernel
	// releases the lock with the process.
	if err := procs[h1.pid].Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	h2 := first()
	if h2.pid == h1.pid {
		t.Fatalf("the killed daemon (pid %s) is still the holder", h1.pid)
	}
	noSecond("after the holder was killed")
	if got := a2aLoopbackAddr(dir); got != h2.addr {
		t.Fatalf("after the takeover fleet-listen.addr says %q, the new holder listens on %s", got, h2.addr)
	}
	answers(h2.addr)
}
