package a2a

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/daemon"
)

var (
	ref = Ref{TaskID: "r-1", ContextID: "ctx-1"}
	at  = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	zero    = Progress{}
	queued  = Progress{Handover: daemon.Handover{News: "not started yet — it is 2 of 3 waiting, and this companion does one at a time"}, Queued: true}
	blocked = Progress{Handover: daemon.Handover{News: "waiting for a person to approve a command"}}
	done    = Progress{Handover: daemon.Handover{Done: true, Answer: "the build is green"}}
	over    = Progress{Handover: daemon.Handover{Over: true, News: "this companion was stopped before it finished"}}
	cancel  = Progress{Canceled: true}
)

func TestStateOf(t *testing.T) {
	for _, c := range []struct {
		name string
		p    Progress
		want TaskState
	}{
		// The zero state is the one Watch never sends; it is WORKING, not "unknown".
		{"zero is working", zero, StateWorking},
		{"news alone is working", blocked, StateWorking},
		{"queued is submitted", queued, StateSubmitted},
		{"done is completed", done, StateCompleted},
		{"over is failed", over, StateFailed},
		{"canceled", cancel, StateCanceled},
		// An ending wins over everything else the Progress says.
		{"done while still marked queued", Progress{Handover: daemon.Handover{Done: true}, Queued: true}, StateCompleted},
		{"over while still marked queued", Progress{Handover: daemon.Handover{Over: true}, Queued: true}, StateFailed},
		{"canceled beats done", Progress{Handover: daemon.Handover{Done: true}, Canceled: true}, StateCanceled},
	} {
		if got := StateOf(c.p); got != c.want {
			t.Errorf("%s: StateOf = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestTerminalIsTheSpecificationsFour(t *testing.T) {
	want := map[TaskState]bool{StateCompleted: true, StateFailed: true, StateCanceled: true, StateRejected: true}
	for _, s := range []TaskState{StateUnspecified, StateSubmitted, StateWorking, StateCompleted, StateFailed,
		StateCanceled, StateInputRequired, StateRejected, StateAuthRequired} {
		if Terminal(s) != want[s] {
			t.Errorf("Terminal(%s) = %v, want %v", s, Terminal(s), want[s])
		}
	}
}

func TestTaskOf(t *testing.T) {
	t.Run("the answer is an artifact, not a status message", func(t *testing.T) {
		tk := TaskOf(ref, done, at)
		if tk.Status.Message != nil {
			t.Errorf("a completed task carries the answer twice: status message %+v", tk.Status.Message)
		}
		if len(tk.Artifacts) != 1 || *tk.Artifacts[0].Parts[0].Text != done.Answer {
			t.Fatalf("artifacts = %+v, want one holding the answer", tk.Artifacts)
		}
	})
	t.Run("an empty answer is still a text part", func(t *testing.T) {
		tk := TaskOf(ref, Progress{Handover: daemon.Handover{Done: true}}, at)
		b, _ := json.Marshal(tk.Artifacts[0].Parts[0])
		if string(b) != `{"text":""}` {
			t.Errorf("empty answer part = %s, want {\"text\":\"\"}", b)
		}
	})
	t.Run("news is the agent's status message, tied to the task and context", func(t *testing.T) {
		m := TaskOf(ref, blocked, at).Status.Message
		if m == nil || m.Role != RoleAgent || m.TaskID != ref.TaskID || m.ContextID != ref.ContextID ||
			m.MessageID == "" || *m.Parts[0].Text != blocked.News {
			t.Fatalf("status message = %+v", m)
		}
	})
	t.Run("the zero state has no message", func(t *testing.T) {
		if m := TaskOf(ref, zero, at).Status.Message; m != nil {
			t.Errorf("zero state message = %+v, want none", m)
		}
	})
	t.Run("timestamps are UTC milliseconds with a Z, and absent for the zero time", func(t *testing.T) {
		kst := time.FixedZone("KST", 9*3600)
		if got := TaskOf(ref, zero, time.Date(2026, 12, 8, 18, 0, 0, 5e6, kst)).Status.Timestamp; got != "2026-12-08T09:00:00.005Z" {
			t.Errorf("timestamp = %q", got)
		}
		if got := TaskOf(ref, zero, time.Time{}).Status.Timestamp; got != "" {
			t.Errorf("zero time timestamp = %q, want empty", got)
		}
	})
	t.Run("message ids differ when the words differ and repeat when they do not", func(t *testing.T) {
		a := TaskOf(ref, blocked, at).Status.Message.MessageID
		b := TaskOf(ref, Progress{Handover: daemon.Handover{News: "something else"}}, at).Status.Message.MessageID
		if a == b {
			t.Errorf("two different status messages share id %s", a)
		}
		if a != TaskOf(ref, blocked, at.Add(time.Hour)).Status.Message.MessageID {
			t.Error("the same words gave a different id — the translation is not a function of its input")
		}
	})
}

// watchSays is what cmd/magi/hand.go's Watch sends for a sequence of states: a frame on each
// change, except that it never sends the zero Handover (hand.go: `if now != (daemon.Handover{})`).
// Reproduced here so the stream is tested against what a companion actually says.
func watchSays(states ...daemon.Handover) []daemon.Handover {
	var said daemon.Handover
	var out []daemon.Handover
	for _, now := range states {
		if now != said {
			said = now
			if now != (daemon.Handover{}) {
				out = append(out, now)
			}
		}
		if now.Done || now.Over {
			break
		}
	}
	return out
}

func kindOf(ev StreamResponse) string {
	switch {
	case ev.Task != nil:
		return "task:" + string(ev.Task.Status.State)
	case ev.StatusUpdate != nil:
		return "status:" + string(ev.StatusUpdate.Status.State)
	case ev.ArtifactUpdate != nil:
		return "artifact"
	case ev.Message != nil:
		return "message"
	}
	return "empty"
}

func TestFollowOpensWithTheZeroStateWatchNeverSends(t *testing.T) {
	// A companion working quietly and then answering: Watch's first frame is the answer, because
	// the working state before it is the zero state.
	frames := watchSays(daemon.Handover{}, daemon.Handover{}, done.Handover)
	if len(frames) != 1 || !frames[0].Done {
		t.Fatalf("the Watch stand-in is wrong: %+v", frames)
	}

	f := NewFollow(ref)
	// The door looks before it streams (Handed), and opens with what it saw.
	events := []StreamResponse{f.Open(zero, at)}
	for _, h := range frames {
		events = append(events, f.Next(Progress{Handover: h}, at)...)
	}
	var got []string
	for _, ev := range events {
		got = append(got, kindOf(ev))
	}
	want := []string{"task:TASK_STATE_WORKING", "artifact", "status:TASK_STATE_COMPLETED"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("stream = %v, want %v", got, want)
	}
	if !f.Ended() {
		t.Error("the stream did not end on COMPLETED")
	}
	if more := f.Next(over, at); more != nil {
		t.Errorf("events after the end: %v", more)
	}
}

func TestFollowSaysEachChangeOnce(t *testing.T) {
	f := NewFollow(ref)
	var got []string
	for _, p := range []Progress{queued, queued, zero, blocked, blocked, zero, over, done} {
		for _, ev := range f.Next(p, at) {
			got = append(got, kindOf(ev))
		}
	}
	want := []string{
		"task:TASK_STATE_SUBMITTED", // Next before Open opens
		"status:TASK_STATE_WORKING", // started
		"status:TASK_STATE_WORKING", // blocked, with news
		"status:TASK_STATE_WORKING", // unblocked: same state, the message is gone, and that is news
		"status:TASK_STATE_FAILED",  // over — and nothing after it
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("stream =\n  %v\nwant\n  %v", got, want)
	}
}

func TestFollowOpenedOnAnEndingIsOver(t *testing.T) {
	f := NewFollow(ref)
	ev := f.Open(done, at)
	if ev.Task == nil || ev.Task.Status.State != StateCompleted || len(ev.Task.Artifacts) != 1 {
		t.Fatalf("open on done = %+v", ev)
	}
	if !f.Ended() {
		t.Error("a stream opened on a finished task is not over")
	}
}

func TestCanSubscribe(t *testing.T) {
	for _, p := range []Progress{zero, queued, blocked} {
		if err := CanSubscribe(p); err != nil {
			t.Errorf("CanSubscribe(%s) = %v, want nil", StateOf(p), err)
		}
	}
	for _, p := range []Progress{done, over, cancel} {
		err := CanSubscribe(p)
		if err == nil || err.Code != -32004 || err.Reason() != "UNSUPPORTED_OPERATION" {
			t.Errorf("CanSubscribe(%s) = %v, want UnsupportedOperationError", StateOf(p), err)
		}
	}
}

func TestCanCancelOnlyWhatHasNotStarted(t *testing.T) {
	if err := CanCancel(queued); err != nil {
		t.Errorf("queued work could not be canceled: %v", err)
	}
	for _, p := range []Progress{zero, blocked, done, over, cancel} {
		err := CanCancel(p)
		if err == nil || err.Code != -32002 || err.Reason() != "TASK_NOT_CANCELABLE" {
			t.Errorf("CanCancel(%s) = %v, want TaskNotCancelableError", StateOf(p), err)
		}
	}
}

func TestSendMessageRoundTrip(t *testing.T) {
	for _, h := range []Hand{
		{Label: "alice@laptop", Text: "is the build green?", Looking: true, ReturnImmediately: true},
		{Label: "", Text: "fix the flaky test"},
		{Label: "bob", Text: ""},
	} {
		params, _ := json.Marshal(SendMessageOf(h, "m-1"))
		got, err := ReadSendMessage(params, Activated(ExtensionsHeader()))
		if err != nil {
			t.Fatalf("%+v: %v", h, err)
		}
		if got != h {
			t.Errorf("round trip: sent %+v, read %+v", h, got)
		}
	}
}

func TestReadSendMessageRefuses(t *testing.T) {
	good := func() SendMessageRequest { return SendMessageOf(Hand{Text: "x"}, "m-1") }
	on := Activated(LookingExtension)
	for _, c := range []struct {
		name      string
		req       func() SendMessageRequest
		activated map[string]bool
		wantCode  int
	}{
		{"looking not activated (D6)", good, Activated("https://example.com/other/v1"), -32008},
		{"no extensions header at all", good, nil, -32008},
		{"no message id", func() SendMessageRequest { r := good(); r.Message.MessageID = ""; return r }, on, -32602},
		{"agent role", func() SendMessageRequest { r := good(); r.Message.Role = RoleAgent; return r }, on, -32602},
		{"no parts", func() SendMessageRequest { r := good(); r.Message.Parts = nil; return r }, on, -32602},
		{"a data part", func() SendMessageRequest {
			r := good()
			r.Message.Parts = []Part{{Data: json.RawMessage(`{"a":1}`)}}
			return r
		}, on, -32005},
		{"continuing a task", func() SendMessageRequest { r := good(); r.Message.TaskID = "r-9"; return r }, on, -32004},
	} {
		params, _ := json.Marshal(c.req())
		_, err := ReadSendMessage(params, c.activated)
		if err == nil || err.Code != c.wantCode {
			t.Errorf("%s: err = %v, want code %d", c.name, err, c.wantCode)
		}
	}
	if _, err := ReadSendMessage(json.RawMessage(`[1,2]`), on); err == nil || err.Code != -32602 {
		t.Errorf("params that are not an object: err = %v, want -32602", err)
	}
}

func TestCheckVersion(t *testing.T) {
	for v, ok := range map[string]bool{
		"1.0": true, " 1.0 ": true, "1.0.4": true, // a patch number is not considered
		"": false, "0.3": false, "1.1": false, "2.0": false, "1": false,
	} {
		err := CheckVersion(v)
		if (err == nil) != ok {
			t.Errorf("CheckVersion(%q) = %v, want accepted=%v", v, err, ok)
		}
		if err != nil && (err.Code != -32009 || err.Reason() != "VERSION_NOT_SUPPORTED") {
			t.Errorf("CheckVersion(%q) = %+v, want VersionNotSupportedError", v, err)
		}
	}
	if err := CheckVersion(""); !strings.Contains(err.Message, "0.3") {
		t.Errorf("an empty version is refused without saying it was read as 0.3: %q", err.Message)
	}
}

func TestUnknownMethodTellsAnOldMagiToUpgrade(t *testing.T) {
	for _, m := range []string{"hand", "hand-state", "watch", "about", "capabilities", "capability", "capability-call"} {
		err := UnknownMethod(m)
		if err.Code != -32601 || err.Reason() != "MAGI_UPGRADE_REQUIRED" || !strings.Contains(err.Message, "upgrade magi") {
			t.Errorf("UnknownMethod(%q) = %+v, want the D4 upgrade guidance", m, err)
		}
	}
	if err := UnknownMethod("tasks/search"); err.Code != -32601 || err.Data != nil {
		t.Errorf("UnknownMethod(other) = %+v, want plain MethodNotFound", err)
	}
}

func TestErrorKindsAreDistinct(t *testing.T) {
	seen := map[[2]any]Kind{}
	for _, k := range Kinds() {
		key := [2]any{k.Code(), k.Reason()}
		if prev, dup := seen[key]; dup {
			t.Errorf("%s and %s are the same on the wire (%v)", prev.Name(), k.Name(), key)
		}
		seen[key] = k
		if k.Name() == "" {
			t.Errorf("kind %d has no name", k)
		}
	}
	if len(Kinds()) != 17 {
		t.Errorf("%d kinds, want 5 JSON-RPC + 9 A2A + 3 magi", len(Kinds()))
	}
}

func TestSSEFraming(t *testing.T) {
	var buf bytes.Buffer
	f := NewFollow(ref)
	// News with a line break: inside a JSON string it is escaped, so the event is still one line.
	ev := f.Open(Progress{Handover: daemon.Handover{News: "line one\nline two"}}, at)
	if err := WriteEvent(&buf, json.RawMessage(`7`), ev); err != nil {
		t.Fatal(err)
	}
	s := buf.String()
	if !strings.HasPrefix(s, "data: {") || !strings.HasSuffix(s, "}\n\n") || strings.Count(s, "\n") != 2 {
		t.Fatalf("one event is not one data line and a blank line: %q", s)
	}
	got, err := ReadEvents(strings.NewReader(": comment\n" + s + "event: x\ndata: {\"a\":\ndata: 1}\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || string(got[1]) != "{\"a\":\n1}" {
		t.Fatalf("ReadEvents = %q", got)
	}
	var r struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  StreamResponse  `json:"result"`
	}
	if err := json.Unmarshal(got[0], &r); err != nil {
		t.Fatal(err)
	}
	if r.JSONRPC != "2.0" || string(r.ID) != "7" || r.Result.Task == nil ||
		*r.Result.Task.Status.Message.Parts[0].Text != "line one\nline two" {
		t.Errorf("the event did not come back as it went: %+v", r)
	}
}
