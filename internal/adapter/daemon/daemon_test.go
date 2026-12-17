package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/app"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

type fakeEngine struct {
	mu       sync.Mutex
	got      []string
	fail     error
	waiting  *app.Ask // what this engine claims to be blocked on, if anything
	doing    string   // what this engine claims a running tool last reported
	progress *event.Progress
	stages   []event.ProgressStage
}

func (f *fakeEngine) DoingStages(session.SessionID) ([]event.ProgressStage, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stages, len(f.stages) > 0 && f.doing != ""
}

func (f *fakeEngine) Doing(session.SessionID) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doing, f.doing != ""
}

func (f *fakeEngine) DoingProgress(session.SessionID) (event.Progress, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.progress == nil || f.doing == "" {
		return event.Progress{}, false
	}
	return *f.progress, true
}

func (f *fakeEngine) Waiting(session.SessionID) (app.Ask, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiting == nil {
		return app.Ask{}, false
	}
	return *f.waiting, true
}

func (f *fakeEngine) note(s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, s)
	return f.fail
}
func (f *fakeEngine) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

func (f *fakeEngine) Submit(_ context.Context, c command.SubmitPrompt) error {
	return f.note("submit:" + string(c.SessionID) + ":" + textOf(c.Parts))
}
func (f *fakeEngine) Steer(_ context.Context, c command.SubmitPrompt) error {
	return f.note("steer:" + string(c.SessionID) + ":" + textOf(c.Parts))
}
func (f *fakeEngine) Interrupt(_ context.Context, c command.Interrupt) error {
	return f.note("interrupt:" + string(c.SessionID))
}
func (f *fakeEngine) RespondPermission(_ context.Context, c command.RespondPermission) error {
	return f.note("permission:" + c.CallID + ":" + c.Decision)
}
func (f *fakeEngine) RespondQuestion(_ context.Context, c command.RespondQuestion) error {
	return f.note("answer:" + c.CallID + ":" + c.Answer)
}

// shortDir is a temp directory whose PATH fits in a unix socket address. t.TempDir() on macOS is
// about ninety bytes before the file name, which is past the limit — the tests would fail on the
// path length rather than on anything they mean to check.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp(shortRoot(), "magid")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// start runs a daemon on a temp socket and returns a connected client.
func start(t *testing.T, eng Engine) *Client {
	t.Helper()
	path := filepath.Join(shortDir(t), "d.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, eng, path) }()
	var c *Client
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		if c, err = Dial(path); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c == nil {
		t.Fatal("the daemon never came up")
	}
	t.Cleanup(func() {
		c.Close()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not stop when its context was cancelled")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Error("the socket file outlived the daemon")
		}
	})
	return c
}

// The five calls cross, with what they carry.
//
// These are the only things that CANNOT be done in a second process: they touch the goroutine
// driving the run, its cancel, and the tool blocked waiting for an answer. Everything else the
// screen asks is a read both sides can do from the same store.
func TestTheFiveCallsCrossTheSocket(t *testing.T) {
	eng := &fakeEngine{}
	c := start(t, eng)
	ctx := context.Background()
	sid := session.SessionID("s_1")
	parts := []session.Part{{Kind: session.PartText, Text: "do the thing"}}

	for _, err := range []error{
		c.Submit(ctx, command.SubmitPrompt{SessionID: sid, Parts: parts}),
		c.Steer(ctx, command.SubmitPrompt{SessionID: sid, Parts: parts}),
		c.Interrupt(ctx, command.Interrupt{SessionID: sid}),
		c.RespondPermission(ctx, command.RespondPermission{SessionID: sid, CallID: "c1", Decision: "always"}),
		c.RespondQuestion(ctx, command.RespondQuestion{SessionID: sid, CallID: "q1", Answer: "yes"}),
	} {
		if err != nil {
			t.Fatalf("call failed: %v", err)
		}
	}
	want := []string{
		"submit:s_1:do the thing", "steer:s_1:do the thing", "interrupt:s_1",
		"permission:c1:always", "answer:q1:yes",
	}
	got := eng.seen()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("the engine saw\n  %v\nwant\n  %v", got, want)
	}
}

// The engine's error text reaches the caller. A client told only "it failed" cannot tell a rejected
// session id from a dead engine, and would retry both.
func TestTheEnginesReasonComesBack(t *testing.T) {
	eng := &fakeEngine{fail: errors.New("no such session")}
	c := start(t, eng)
	err := c.Interrupt(context.Background(), command.Interrupt{SessionID: "gone"})
	if err == nil {
		t.Fatal("a failing call reported success")
	}
	if !strings.Contains(err.Error(), "no such session") {
		t.Errorf("the reason did not cross: %v", err)
	}
	// And the connection survives it — a UI that asked for something impossible should be told,
	// not disconnected.
	if err := c.Interrupt(context.Background(), command.Interrupt{SessionID: "s_1"}); err == nil ||
		!strings.Contains(err.Error(), "no such session") {
		t.Errorf("the connection did not survive a rejected call: %v", err)
	}
}

// The socket is owner-only. Anything that can write to it can make this engine act, in this
// workspace, with this workspace's permissions.
func TestTheSocketIsOwnerOnly(t *testing.T) {
	// 윈도우에는 확인할 모드가 없다 — AF_UNIX 소켓이 담는 디렉토리의 ACL 을 물려받고, `secureSocket`
	// 의 윈도우 반쪽이 그 사실을 적어 뒀다. 여기서 0600 을 요구하면 이 시험은 없는 보장을 재게 된다.
	if runtime.GOOS == "windows" {
		t.Skip("윈도우에는 소켓 모드가 없다 — 가두는 것은 설정 디렉토리의 ACL 이다(listen_windows.go)")
	}
	path := filepath.Join(shortDir(t), "d.sock")
	ctx, cancel := context.WithCancel(context.Background())
	go Serve(ctx, &fakeEngine{}, path)
	defer cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(path); err == nil {
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("socket mode is %o, want 600", perm)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the socket never appeared")
}

// A socket file left by a killed daemon does not block the next one. SIGKILL leaves it behind, and
// refusing to start over a path nobody is listening on would need a manual delete every crash.
func TestAStaleSocketDoesNotBlockAStart(t *testing.T) {
	path := filepath.Join(shortDir(t), "d.sock")
	// A leftover SOCKET, which is what a crash leaves — bind() makes a socket inode and magi has
	// never written a plain file here. The fixture used to write bytes, which the daemon now
	// refuses to delete (it did not make it), so this would have measured the refusal.
	addr, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, &fakeEngine{}, path)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := Dial(path); err == nil {
			c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a stale socket file kept the daemon from starting")
}

// Two daemons on one workspace is two engines writing one store. The second must refuse.
func TestASecondDaemonRefusesTheSameSocket(t *testing.T) {
	path := filepath.Join(shortDir(t), "d.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, &fakeEngine{}, path)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := Dial(path); err == nil {
			c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	err := Serve(context.Background(), &fakeEngine{}, path)
	if err == nil {
		t.Fatal("a second daemon took over a live socket")
	}
	// "another magi": the claim on the path is what refuses now, and it refuses before anything
	// looks at the socket — so the reason names the other PROCESS rather than the file it holds.
	// The listening-based wording still exists for a daemon that predates the claim (see
	// TestAListenerWithNoClaimIsStillRefused).
	if !strings.Contains(err.Error(), "another magi") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// Dialling nothing says what to do about it.
func TestDiallingNoDaemonSaysHowToStartOne(t *testing.T) {
	_, err := Dial(filepath.Join(shortDir(t), "nothing.sock"))
	if err == nil {
		t.Fatal("dialling a socket that does not exist succeeded")
	}
	if !strings.Contains(err.Error(), "--daemon") {
		t.Errorf("the error does not say how to start one: %v", err)
	}
}

// An unknown method names what IS accepted — a client told only "unknown" cannot tell a typo from
// a version skew, and those want different reactions.
func TestAnUnknownMethodNamesTheOnesThatWork(t *testing.T) {
	eng := &fakeEngine{}
	c := start(t, eng)
	err := c.call(Request{Method: "explode"})
	if err == nil {
		t.Fatal("an unknown method was accepted")
	}
	for _, m := range []string{"submit", "steer", "interrupt", "permission", "answer"} {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("the error does not list %q: %v", m, err)
		}
	}
}

// Two workspaces get two sockets, and the path stays inside what a unix socket allows.
func TestEachWorkspaceGetsItsOwnSocket(t *testing.T) {
	cfg := shortDir(t)
	a := SocketPath(cfg, "/some/deep/path/project-one")
	b := SocketPath(cfg, "/some/other/place/project-one") // same base name, different tree
	if a == b {
		t.Error("two workspaces share one socket — one daemon would answer for the other")
	}
	for _, p := range []string{a, b} {
		if len(p) > 100 {
			t.Errorf("socket path is %d bytes, past what macOS allows: %s", len(p), p)
		}
		if !strings.Contains(p, "project-one") {
			t.Errorf("the path is not recognisable to a person looking for theirs: %s", p)
		}
	}
}

// One directory has one socket, however you got to it.
//
// Go's os.Getwd prefers $PWD when it points at the same place, so a shell that did `cd /tmp/x`
// reports the logical path while a process that chdir'd itself reports /private/tmp/x. Same
// directory, two hashes, and the attach says "no daemon here" while one is running. Found by
// running it.
func TestOneDirectoryHasOneSocketHoweverYouReachedIt(t *testing.T) {
	// 이 시험의 전제가 유닉스 것이다 — `/tmp` 가 `/private/tmp` 의 심링크라는 사실 위에 서 있고,
	// 아래에서 `logical` 을 `/tmp/…` 로 직접 짓는다. 윈도우에는 그 자리가 없어서 여기서 비교하는
	// 둘은 **정말로 다른 디렉토리**다. 없는 세상을 재지 않는다.
	if runtime.GOOS == "windows" {
		t.Skip("이 시험의 전제(/tmp 심링크)가 윈도우에 없다")
	}
	real, err := os.MkdirTemp(shortRoot(), "magiws")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(real)
	// /tmp is a symlink to /private/tmp on macOS; on Linux the two are the same path and this
	// degenerates to comparing a path with itself, which still has to hold.
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	cfg := shortDir(t)
	if a, b := SocketPath(cfg, real), SocketPath(cfg, resolved); a != b {
		t.Errorf("the same directory reached two ways gives two sockets:\n  %s\n  %s", a, b)
	}
}

// The one read that crosses, and why it has to.
//
// Everything else a screen wants is in the log, which both processes share. A prompt the engine is
// blocked on is not: it is a question about what should happen next, so it is never written down,
// and the transient event announcing it is delivered to the bus of the process that is stuck. From
// outside, that agent looks exactly like one running a slow build — and it is the one case where
// looking away costs you the run.
func TestStatusCarriesWhatTheDaemonIsBlockedOn(t *testing.T) {
	eng := &fakeEngine{}
	c := start(t, eng)

	// Nothing pending: the answer is "nothing", not an error and not a guess.
	st, err := c.Status("s_1")
	w := st.Asking
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if w != nil {
		t.Fatalf("an unblocked daemon reported %+v", w)
	}

	since := time.Now().Add(-90 * time.Second).UTC().Truncate(time.Second)
	eng.mu.Lock()
	eng.waiting = &app.Ask{Kind: "permission", What: "bash", Since: since}
	eng.mu.Unlock()

	st, err = c.Status("s_1")
	w = st.Asking
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if w == nil {
		t.Fatal("a blocked daemon reported nothing")
	}
	if w.Kind != "permission" || w.What != "bash" {
		t.Errorf("status carried %+v, want permission on bash", w)
	}
	// The time it has been waiting is the difference between "it just asked" and "it has been
	// stuck since you went to lunch", so it has to survive the wire.
	got, perr := time.Parse(time.RFC3339, w.Since)
	if perr != nil {
		t.Fatalf("since %q does not parse: %v", w.Since, perr)
	}
	if !got.Equal(since) {
		t.Errorf("since came back as %s, want %s", got, since)
	}

	// A status request must not be mistaken for a command: nothing reaches the engine's writes.
	if seen := eng.seen(); len(seen) != 0 {
		t.Errorf("asking for status ran %v on the engine", seen)
	}
}

// controllingEngine is an engine that also accepts the calls which change how it runs.
type controllingEngine struct {
	backend string
	fakeEngine
	rewound  int
	compacts int
	model    string
	perm     string
}

func (c *controllingEngine) Rewind(_ context.Context, _ session.SessionID, n int) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rewound = n
	return int64(n), nil
}
func (c *controllingEngine) Compact(context.Context, command.Compact) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.compacts++
	return nil
}
func (c *controllingEngine) SetModel(_ session.SessionID, m string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.model = m
}

func (c *controllingEngine) UseBackend(_ session.SessionID, base string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.backend = base
	return nil
}
func (c *controllingEngine) SetPermission(p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.perm = p
}
func (c *controllingEngine) Backend() string { return "http://127.0.0.1:1/v1" }

func (c *controllingEngine) Permission() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.perm == "" {
		return "auto"
	}
	return c.perm
}

// The calls that change how the daemon runs have to reach the daemon.
//
// A viewer holds its own throwaway App, so doing these locally changed a copy nobody was using —
// the screen showed a new model while the daemon kept generating with the old one. Rewind and
// Compact were worse: they rewrite the log the daemon owns, under a process whose sequence counter
// knows nothing about it.
func TestTheControlCallsReachTheEngine(t *testing.T) {
	eng := &controllingEngine{}
	c := start(t, eng)
	ctx := context.Background()
	sid := session.SessionID("s_1")

	if _, err := c.Rewind(ctx, sid, 2); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	if err := c.Compact(ctx, command.Compact{SessionID: sid}); err != nil {
		t.Fatalf("compact: %v", err)
	}
	if err := c.SetModel(sid, "gpt-oss:120b-cloud"); err != nil {
		t.Fatalf("model: %v", err)
	}
	if err := c.SetPermission("allow"); err != nil {
		t.Fatalf("permission: %v", err)
	}

	eng.mu.Lock()
	rewound, compacts, model, perm := eng.rewound, eng.compacts, eng.model, eng.perm
	eng.mu.Unlock() // seen() takes the same lock, and holding it across the call is a deadlock
	if rewound != 2 || compacts != 1 || model != "gpt-oss:120b-cloud" || perm != "allow" {
		t.Errorf("the engine saw rewind=%d compact=%d model=%q perm=%q", rewound, compacts, model, perm)
	}
	// Answering a prompt and setting the policy are different things and must stay different words
	// on the wire: one decides a call, the other decides every call.
	if got := eng.seen(); len(got) != 0 {
		t.Errorf("a control call was delivered as a write: %v", got)
	}
}

// An engine that cannot be controlled says so, rather than accepting and dropping it.
func TestADaemonWithoutAControllerRefusesTheseCalls(t *testing.T) {
	c := start(t, &fakeEngine{}) // the five writes only
	err := c.SetModel("s_1", "something-else")
	if err == nil {
		t.Fatal("a daemon with no control surface accepted a model change")
	}
	if !strings.Contains(err.Error(), "cannot be controlled") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// cronEngine is an engine that also holds scheduled work.
type cronEngine struct {
	Engine
	mu      sync.Mutex
	reloads int
}

func (c *cronEngine) ReloadCron() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reloads++
}

func (c *cronEngine) seenReloads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reloads
}

// serveOn runs a daemon the test can watch stop, which start() cannot: it owns the cancel and the
// assertions about how Serve ended, and that is exactly what these tests are about.
func serveOn(t *testing.T, eng Engine) (path string, served <-chan error) {
	t.Helper()
	path = filepath.Join(shortDir(t), "d.sock")
	d, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan error, 1)
	go func() { ch <- d.Serve(context.Background(), eng) }()
	return path, ch
}

func dialWhenUp(t *testing.T, path string) *Client {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := Dial(path); err == nil {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the daemon never came up")
	return nil
}

// Stopping a companion is stopping the daemon that IS the companion. The record, the socket and the
// schedule go together: a record removed while its daemon kept running would leave work happening
// that nothing on any screen could account for.
func TestADaemonAskedToStopStopsAndAnswersFirst(t *testing.T) {
	path, served := serveOn(t, &fakeEngine{})
	cl := dialWhenUp(t, path)

	// The reply has to arrive. Stopping before answering would close the listener with this write
	// still pending, and the client would see a dropped connection — which is also what a daemon
	// that crashed on being asked looks like.
	if err := cl.Shutdown(); err != nil {
		t.Fatalf("shutdown was not acknowledged: %v", err)
	}
	cl.Close()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v, want nil — an asked-for stop is not a failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept running after being asked to stop")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the socket is still at %s, advertising a daemon that is gone", path)
	}
}

func TestAnEditorInAnotherProcessCanSayTheScheduleChanged(t *testing.T) {
	eng := &cronEngine{Engine: &fakeEngine{}}
	path, served := serveOn(t, eng)
	cl := dialWhenUp(t, path)

	if err := cl.ReloadCron(); err != nil {
		t.Fatalf("reload-cron: %v", err)
	}
	if got := eng.seenReloads(); got != 1 {
		t.Errorf("the engine was told %d times, want 1", got)
	}
	_ = cl.Shutdown()
	cl.Close()
	<-served
}

// An engine holding no scheduled work refuses rather than answering OK to something it did not do.
func TestADaemonWithoutSchedulingSaysSo(t *testing.T) {
	path, served := serveOn(t, &fakeEngine{})
	cl := dialWhenUp(t, path)

	if err := cl.ReloadCron(); err == nil {
		t.Error("an engine holding no scheduled work answered OK to reload-cron")
	}
	_ = cl.Shutdown()
	cl.Close()
	<-served
}

// A client that asks to stop and then holds its connection open must not keep the daemon alive.
//
// It did. The stop was deferred to the end of the connection handler, so it waited for the peer to
// hang up — and the test that was meant to cover shutdown closed the client, so it passed. The
// mutation that should have broken it (stopping before answering) changed nothing, which is how the
// real fault surfaced: the ordering the code claimed to care about was not the thing holding it up.
func TestShutdownDoesNotWaitForTheClientToHangUp(t *testing.T) {
	path, served := serveOn(t, &fakeEngine{})
	cl := dialWhenUp(t, path)
	defer cl.Close() // deliberately AFTER the assertion below

	if err := cl.Shutdown(); err != nil {
		t.Fatalf("shutdown was not acknowledged: %v", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon is still running while the client that stopped it holds the connection")
	}
}

// A connection accepted in the instant before Stop ran still gets closed.
//
// The window is real and cannot be scheduled from outside: Accept returns, Stop closes the listener
// and walks the connections it knows about, and only then does the new one get added — with nothing
// left to close it. Serve would wait on that handler forever. So the interleaving is called
// directly rather than raced for, which is the only way to make it deterministic.
func TestAConnectionAcceptedJustAsItStopsIsClosedAnyway(t *testing.T) {
	d := &Daemon{stop: make(chan struct{})}
	d.Stop() // the walk happens here, over an empty set

	server, client := net.Pipe()
	defer client.Close()
	d.track(server) // the late arrival

	// Distinguished by WHICH error, not by whether there was one. A closed pipe end fails its write
	// at once; a live one blocks on the unread pipe and fails on the deadline — both non-nil, so an
	// "err != nil" assertion here passes either way and proves nothing. It did, until this was
	// deliberately broken and stayed green.
	_ = server.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	_, err := server.Write([]byte("x"))
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a connection accepted as the daemon stopped was left open (write gave %v); "+
			"Serve would wait on its handler forever", err)
	}
}

// tooledEngine is a daemon that can say what it is running with.
type tooledEngine struct {
	fakeEngine
	names []string
}

func (t *tooledEngine) ToolNames() []string { return t.names }

// The roster crosses, and an engine that cannot say leaves it empty rather than guessed at.
//
// A viewer cannot build this list: the registry is assembled at startup from the config, the
// plugins that loaded and the MCP servers that answered, so a second process listing the built-ins
// would be describing a companion that does not exist. The screen reading it has to be able to tell
// "nothing came back" from "no tools", which is why the two cases are one test.
func TestTheToolRosterCrossesAndSilenceIsNotAnEmptyRoster(t *testing.T) {
	c := start(t, &tooledEngine{names: []string{"bash", "sqlite_query"}})
	got, err := c.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if len(got) != 2 || got[0] != "bash" || got[1] != "sqlite_query" {
		t.Errorf("the roster arrived as %v", got)
	}

	quiet := start(t, &fakeEngine{})
	got, err = quiet.Tools()
	if err != nil {
		t.Fatalf("an engine that cannot list its tools answered with an error rather than nothing: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("an engine with no roster to give answered %v", got)
	}
}

// modelEngine is a daemon that can list what it could run on, or fail to.
type modelEngine struct {
	fakeEngine
	names []string
	err   error
}

func (m *modelEngine) ListModels(context.Context) ([]string, error) { return m.names, m.err }

// The model list crosses, and a backend that cannot answer says why.
//
// A viewer cannot build this list either: it comes from the backend THIS daemon is configured
// against, asked live, so a console listing from its own config would offer models this companion
// cannot reach. And the failure has to be distinguishable from an empty shelf — a screen that
// cannot tell them apart offers a menu of nothing with no explanation.
func TestTheModelListCrossesAndAFailureSaysWhy(t *testing.T) {
	c := start(t, &modelEngine{names: []string{"qwen3-coder-next", "gpt-oss:120b-cloud"}})
	got, err := c.Models()
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	if len(got) != 2 || got[0] != "qwen3-coder-next" {
		t.Errorf("the list arrived as %v", got)
	}

	down := start(t, &modelEngine{err: errors.New("connection refused")})
	if _, err := down.Models(); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("a backend that refused answered %v — the screen cannot tell that from an empty shelf", err)
	}

	// And an engine that does not implement the interface at all: empty, no error. A daemon too old
	// to be asked is not a daemon with no models.
	old := start(t, &fakeEngine{})
	names, err := old.Models()
	if err != nil || len(names) != 0 {
		t.Errorf("an engine that cannot list models answered %v, %v", names, err)
	}
}

// shortRoot is where a test puts a socket it means to connect to.
//
// "/tmp" on unix, because t.TempDir() on macOS is about ninety bytes before the file name and a
// sockaddr_un holds about a hundred — the tests would fail on the path length rather than on
// anything they mean to check. When "/tmp" itself is not writable (for example under a sandbox that
// provides a dedicated TMPDIR), fall back to os.TempDir(). On Windows there is no /tmp at all, and
// every test in this package that reached for one FAILED THERE for that reason alone: the package
// was effectively unrun on the platform whose socket handling turned out to be different (see
// listen_windows.go).
var shortRoot = sync.OnceValue(func() string {
	if runtime.GOOS == "windows" {
		return "" // os.TempDir(): C:\Users\<user>\AppData\Local\Temp — short enough
	}
	if probe, err := os.MkdirTemp("/tmp", "magiprobe"); err == nil {
		_ = os.Remove(probe)
		return "/tmp"
	}
	return "" // os.TempDir(): e.g. sandbox TMPDIR when /tmp is read-only
})

// A screen draws a bar from numbers, not from a sentence. The count behind a progress note (a
// compaction's summary parts, characters received, time elapsed) has to cross the socket beside
// the words, and be absent when the note is words only.
func TestStatusCarriesTheCountBehindAProgressNote(t *testing.T) {
	eng := &fakeEngine{doing: "waiting on the build"}
	c := start(t, eng)
	st, err := c.Status("s_1")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Progress != nil {
		t.Fatalf("a note with no count crossed with one: %+v", st.Progress)
	}
	eng.mu.Lock()
	eng.doing = "compacting the conversation — summary part 2/3"
	eng.progress = &event.Progress{Done: 1, Total: 3, Chars: 840, ElapsedMs: 12500}
	eng.mu.Unlock()
	st, err = c.Status("s_1")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Progress == nil || *st.Progress != (event.Progress{Done: 1, Total: 3, Chars: 840, ElapsedMs: 12500}) {
		t.Fatalf("the count did not survive the wire: %+v", st.Progress)
	}
	if st.Doing == "" {
		t.Fatal("the words were dropped for the count")
	}
}

// A running call's stages cross beside its note, so a viewer in another process can redraw it.
func TestStatusCarriesTheStagesBehindANote(t *testing.T) {
	eng := &fakeEngine{doing: "listing"}
	c := start(t, eng)
	st, err := c.Status("s_1")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st.Stages) != 0 {
		t.Fatalf("a note with no stages crossed with some: %+v", st.Stages)
	}
	eng.mu.Lock()
	eng.stages = []event.ProgressStage{{ID: "s0", Label: "listing", Kind: "tool", State: "running", Done: 1, Total: 3, Running: 2}}
	eng.mu.Unlock()
	if st, err = c.Status("s_1"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st.Stages) != 1 || st.Stages[0] != (event.ProgressStage{ID: "s0", Label: "listing", Kind: "tool", State: "running", Done: 1, Total: 3, Running: 2}) || st.Doing != "listing" {
		t.Fatalf("the stages did not survive the wire: %+v", st)
	}
}
