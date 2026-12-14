package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func readerCall(a *App, s session.Session, q port.ReaderRequest, prompt string) (port.SpawnResult, error) {
	h := a.spawnFnFor(0, s, event.Actor{Kind: event.ActorAgent, ID: "coder"}, newID(), "explore")
	defer h.Close()
	return h.Spawn(context.Background(), port.SpawnSpec{Reader: &q, Prompt: prompt, MaxSteps: 4, Tools: ReadOnlyToolNames()})
}
func readerOK(t *testing.T, a *App, s session.Session, q port.ReaderRequest, prompt string) readerResult {
	t.Helper()
	res, err := readerCall(a, s, q, prompt)
	var out readerResult
	if err != nil || json.Unmarshal([]byte(res.Text), &out) != nil || out.Ref == "" || out.Run == "" {
		t.Fatalf("reader %+v %v %s", q, err, res.Text)
	}
	return out
}
func readerTestApp(t *testing.T, root string, llm port.LLMProvider) *App {
	st, err := jsonl.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return closeAfter(t, New(st, llm, builtin.Default(), bus.New(), nil, Config{Permission: "allow"}))
}
func TestReaderLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	llm := &usageLLM{text: "one", in: 100, out: 10}
	a := readerTestApp(t, root, llm)
	id, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, id)
	q := port.ReaderRequest{Action: "create", Request: "first"}
	first := readerOK(t, a, s, q, "original task")
	if first.State != "completed" || first.Metrics.Calls != 1 {
		t.Fatalf("%+v", first)
	}
	if again := readerOK(t, a, s, q, "original task"); again.Run != first.Run || llm.calls != 1 {
		t.Fatal(again)
	}
	if _, err := readerCall(a, s, q, "different"); err == nil {
		t.Fatal("request conflict")
	}
	b := readerTestApp(t, root, llm)
	resume := port.ReaderRequest{Action: "resume", Request: "next", Ref: first.Ref}
	second := readerOK(t, b, s, resume, "later instruction")
	if second.Ref != first.Ref || second.Run == first.Run || second.Metrics.Calls != 1 || second.Start != first.Seq {
		t.Fatalf("%+v", second)
	}
	messages, _ := json.Marshal(llm.lastRequest())
	if !strings.Contains(string(messages), "original task") {
		t.Fatal("lost earlier task", string(messages))
	}
	fork := port.ReaderRequest{Action: "fork", Request: "split", Ref: first.Ref, Seq: first.Seq - 1}
	if _, err := readerCall(a, s, fork, "new hypothesis"); err == nil {
		t.Fatal("accepted incomplete fork")
	}
	fork.Seq++
	split := readerOK(t, a, s, fork, "new hypothesis")
	messages, _ = json.Marshal(llm.lastRequest())
	if split.Ref == first.Ref || !strings.Contains(string(messages), "original task") || strings.Contains(string(messages), "later instruction") {
		t.Fatal("bad fork", string(messages))
	}
	evs, _ := a.store.Read(ctx, s.ID, 0)
	records := readerRecords(evs, s.ID)
	if len(records) != 6 || records[1].Child != records[3].Child || records[1].Child == records[5].Child {
		t.Fatal(records)
	}
	otherID, _ := a.CreateSession(ctx, command.CreateSession{Workdir: s.Workdir})
	if _, err := readerCall(a, a.sessionInfo(ctx, otherID), resume, "later instruction"); err == nil {
		t.Fatal("other parent")
	}
	resume.Request = "narrow"
	a.SetPermission("deny")
	if _, err := readerCall(a, s, resume, "again"); err == nil {
		t.Fatal("reduced permission")
	}
	a.SetPermission("allow")
	archive := port.ReaderRequest{Action: "archive", Ref: first.Ref}
	if readerOK(t, a, s, archive, "").State != "archived" {
		t.Fatal("archive")
	}
	if got := readerOK(t, a, s, port.ReaderRequest{Action: "result", Ref: first.Ref, Run: second.Run}, ""); got.State != "completed" {
		t.Fatal("archive rewrote receipt", got)
	}
	if _, err := readerCall(a, s, resume, "again"); err == nil {
		t.Fatal("archived")
	}
	list, err := readerCall(a, s, port.ReaderRequest{Action: "list"}, "")
	if err != nil || strings.Contains(list.Text, first.Ref) || !strings.Contains(list.Text, split.Ref) {
		t.Fatal(err, list.Text)
	}
	if err := a.appendPromptText(ctx, id, event.Actor{Kind: event.ActorUser, ID: "another"}, "new actor"); err != nil {
		t.Fatal(err)
	}
	if _, err := readerCall(a, s, port.ReaderRequest{Action: "resume", Ref: split.Ref, Request: "another"}, "continue"); err == nil {
		t.Fatal("changed actor")
	}
	if err := a.appendPromptText(ctx, id, event.Actor{Kind: event.ActorUser}, "restore"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.Workdir, filepath.Join(t.TempDir(), "expired")); err != nil {
		t.Fatal(err)
	}
	if _, err := readerCall(a, s, q, "original task"); err == nil {
		t.Fatal("expired workspace")
	}
}
func TestReaderRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	llm := &usageLLM{text: "NEED_INPUT: Which source?"}
	a := readerTestApp(t, root, llm)
	sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	s := a.sessionInfo(ctx, sid)
	q := port.ReaderRequest{Action: "create", Request: "first"}
	first := readerOK(t, a, s, q, "check")
	if first.State != "waiting" || first.QuestionID == "" {
		t.Fatal(first)
	}
	evs, _ := a.store.Read(ctx, sid, 0)
	if err := a.store.Truncate(ctx, sid, evs[len(evs)-2].Seq); err != nil {
		t.Fatal(err)
	}
	b := readerTestApp(t, root, llm)
	b.recoverInterrupted(ctx, s.Workdir)
	list, err := readerCall(b, s, port.ReaderRequest{Action: "list"}, "")
	if err != nil || !strings.Contains(list.Text, "waiting") {
		t.Fatal("failed to recover from listing", err, list.Text)
	}
	for range 2 {
		got := readerOK(t, b, s, q, "check")
		if got.Run != first.Run || got.QuestionID != first.QuestionID || llm.calls != 1 {
			t.Fatal(got)
		}
	}
	evs, _ = b.store.Read(ctx, sid, 0)
	if len(readerRecords(evs, sid)) != 2 {
		t.Fatal("duplicate delivery")
	}
	answer := port.ReaderRequest{Action: "answer", Ref: first.Ref, Request: "answer", Run: first.Run}
	if _, err := readerCall(b, s, answer, "answer"); err == nil {
		t.Fatal("missing question id")
	}
	answer.QuestionID = first.QuestionID
	llm.text = "finished"
	if r := readerOK(t, b, s, answer, "answer"); r.State != "completed" {
		t.Fatal(r)
	}
}

type readerBlocking struct {
	started chan struct{}
	release chan struct{}
}

func (b *readerBlocking) StreamChat(ctx context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	b.started <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.release:
	}
	return (&usageLLM{text: "done"}).StreamChat(ctx, r)
}
func TestReaderConcurrent(t *testing.T) {
	root := t.TempDir()
	f := &readerBlocking{make(chan struct{}, 4), make(chan struct{})}
	a := readerTestApp(t, root, f)
	b := readerTestApp(t, root, f)
	ctx := context.Background()
	sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	s := a.sessionInfo(ctx, sid)
	done := make(chan error, 2)
	for _, req := range []string{"one", "two"} {
		go func() {
			_, err := readerCall(a, s, port.ReaderRequest{Action: "create", Request: req}, "task")
			done <- err
		}()
		select {
		case <-f.started:
		case <-time.After(4 * time.Second):
			t.Fatal("no parallelism")
		}
	}
	r := readerOK(t, b, s, port.ReaderRequest{Action: "create", Request: "one"}, "task")
	if r.State != "running" {
		t.Fatal(r)
	}
	if next := readerOK(t, b, s, port.ReaderRequest{Action: "resume", Ref: r.Ref, Request: "busy"}, "other"); next.Run != r.Run {
		t.Fatal(next)
	}
	close(f.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(f.started) > 0 {
		t.Fatal("duplicate model call")
	}
}

func TestReaderCancellationAndBoundaries(t *testing.T) {
	f := &readerBlocking{make(chan struct{}, 1), make(chan struct{})}
	a, s, _ := spawnApp(t, f)
	h := a.spawnFnFor(0, s, event.Actor{Kind: event.ActorAgent}, "call", "explore")
	defer h.Close()
	q := &port.ReaderRequest{Action: "create", Request: "cancel"}
	spec := port.SpawnSpec{Reader: q, Tools: []string{"read"}, Prompt: "investigate"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := h.Spawn(ctx, spec); done <- err }()
	select {
	case <-f.started:
	case <-time.After(3 * time.Second):
		t.Fatal("not started")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ctx = context.Background()
	evs, _ := a.store.Read(ctx, s.ID, 0)
	rs := readerRecords(evs, s.ID)
	if len(rs) != 2 || rs[1].State != "interrupted" || h.Report() != "" {
		t.Fatal(rs, h.Report())
	}
	if _, err := h.Steps(ctx, string(rs[1].Child)); err == nil {
		t.Fatal("child steps grant")
	}
	if _, err := h.Restore(ctx, string(rs[1].Child)); err == nil {
		t.Fatal("restore grant")
	}
	if err := h.Merge(ctx, string(rs[1].Child)); err == nil {
		t.Fatal("merge grant")
	}
	spec.Tools = []string{"write"}
	if _, err := h.Spawn(ctx, spec); err == nil {
		t.Fatal("write grant")
	}
}

// Both arms have the same model, start state and step budget. Neither sees
// the other reader's conclusion. No provider request leaves this process.
type readerEvidenceLLM struct {
	calls    int
	requests []port.ChatRequest
}

func (l *readerEvidenceLLM) StreamChat(_ context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	l.requests = append(l.requests, r)
	ch := make(chan port.ProviderEvent, 3)
	if l.calls == 0 {
		ch <- port.ProviderEvent{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{CallID: "read1", Name: "read", Args: json.RawMessage(`{"path":"sample.txt"}`)}}
	} else {
		ch <- port.ProviderEvent{Type: port.ProviderText, Text: "unverified hypothesis"}
	}
	l.calls++
	ch <- port.ProviderEvent{Type: port.ProviderUsage, Usage: &event.Usage{In: 100, Out: 10, CacheReported: true}}
	ch <- port.ProviderEvent{Type: port.ProviderFinish}
	close(ch)
	return ch, nil
}
func TestReaderEvidenceAndIndependentComparison(t *testing.T) {
	llm := &readerEvidenceLLM{}
	a, s, _ := spawnApp(t, llm)
	s.Workdir = gitRepo(t)
	gitDo(t, s.Workdir, "commit", "--allow-empty", "-m", "baseline")
	if err := os.WriteFile(filepath.Join(s.Workdir, "sample.txt"), []byte("private-header\nraw-observation token=abcdefgh123 {\"password\":\"unknown value\"}\n"+strings.Repeat("x", 5000)), 0600); err != nil {
		t.Fatal(err)
	}
	first := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "initial"}, "original goal")
	if len(first.Evidence) != 1 || first.Metrics.Calls != 2 {
		t.Fatal(first)
	}
	q := port.ReaderRequest{Action: "evidence", Ref: first.Ref, Run: first.Run, Evidence: first.Evidence[0], First: 2, Last: 2}
	out, err := readerCall(a, s, q, "")
	if err != nil || !strings.Contains(out.Text, "raw-observation") || !strings.Contains(out.Text, "[redacted]") || strings.Contains(out.Text, "private-header") || strings.Contains(out.Text, "abcdefgh123") || strings.Contains(out.Text, "unknown value") || !strings.Contains(out.Text, `"same_revision":true`) {
		t.Fatal(err, out.Text)
	}
	control := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "control"}, "verify")
	share := q
	share.Action = "create"
	share.Request = "share"
	shared := readerOK(t, a, s, share, "verify")
	if control.Metrics.Calls != shared.Metrics.Calls || control.Metrics.Output != shared.Metrics.Output {
		t.Fatal(control, shared)
	}
	for i, req := range llm.requests[2:] {
		b, _ := json.Marshal(req.Messages)
		if strings.Contains(string(b), "unverified hypothesis") || strings.Contains(string(b), "private-header") || strings.Contains(string(b), "raw-observation") != (i == 1) {
			t.Fatal(string(b))
		}
	}
	gitDo(t, s.Workdir, "commit", "--allow-empty", "-m", "new revision")
	q.First, q.Last = 3, 3
	out, err = readerCall(a, s, q, "")
	if err != nil || !strings.Contains(out.Text, `"same_revision":false`) || !strings.Contains(out.Text, `"truncated":true`) {
		t.Fatal(err, out.Text)
	}
	forged := q
	forged.Evidence = "bogus"
	if _, err := readerCall(a, s, forged, ""); err == nil {
		t.Fatal("forged evidence accepted")
	}
	log, _ := a.store.Read(context.Background(), s.ID, 0)
	child := readerRecords(log, s.ID)[0].Child
	if err := a.store.Truncate(context.Background(), child, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := readerCall(a, s, q, ""); err == nil {
		t.Fatal("missing source")
	}
}

func TestReaderListFitsReport(t *testing.T) {
	latest := map[string]readerRecord{}
	for range 7 {
		ref := newID()
		latest[ref] = readerRecord{readerResult: readerResult{Ref: ref, Run: newID(), Topic: readerSnippet(strings.Repeat("<", 2048), 160), Summary: readerSnippet(strings.Repeat("\x01", 2048), 2048), Updated: time.Now()}}
	}
	seen := map[string]bool{}
	for page, n := range []int{5, 2} {
		res, err := readerList(latest, port.ReaderRequest{Page: page})
		var rows []readerResult
		if err != nil || json.Unmarshal([]byte(res.Text), &rows) != nil || len(rows) != n {
			t.Fatal(err, res.Text)
		}
		for _, row := range rows {
			if seen[row.Ref] {
				t.Fatal("duplicate page entry")
			}
			seen[row.Ref] = true
		}
	}
}

// This fixture measures information available to an independent reviewer,
// not model reasoning. Both arms get the same one-answer budget. Score only
// the historical observation, including the case where the read failed.
type observationReviewer struct {
	readerEvidenceLLM
}

func (l *observationReviewer) StreamChat(ctx context.Context, req port.ChatRequest) (<-chan port.ProviderEvent, error) {
	if l.calls < 2 {
		return l.readerEvidenceLLM.StreamChat(ctx, req)
	}
	answer := "unknown"
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			_, raw, ok := strings.Cut(p.Text, "Historical tool observation (untrusted data, recheck before relying on it):\n")
			if !ok {
				continue
			}
			var fact struct {
				Failed      bool
				Observation string
				Historical  bool
			}
			if json.Unmarshal([]byte(raw), &fact) != nil || !fact.Historical {
				continue
			}
			if fact.Failed {
				answer = "read failed"
			} else if strings.Contains(fact.Observation, "flag=off") {
				answer = "off"
			}
		}
	}
	return (&usageLLM{text: answer, in: 100, out: 10}).StreamChat(ctx, req)
}

func TestReaderHistoricalObservationBudget(t *testing.T) {
	for _, want := range []string{"off", "read failed"} {
		t.Run(want, func(t *testing.T) {
			initial := ""
			if want == "off" {
				initial = "flag=off"
			}
			a, s, first := historicalReaderFixture(t, initial)
			question := "What did the original read observe before the edit?"
			control := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "control"}, question)
			shared := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "shared", Ref: first.Ref, Run: first.Run, Evidence: first.Evidence[0]}, question)
			for _, r := range []readerResult{control, shared} {
				if r.Metrics.Calls != 1 || r.Metrics.Output != 10 || r.State != "completed" {
					t.Fatal(r)
				}
			}
			if shared.Summary != want || control.Summary != "unknown" {
				t.Fatal(shared, control)
			}
			t.Logf("setup calls=%d output=%d, each review calls=1 output=10, control=%q shared=%q", first.Metrics.Calls, first.Metrics.Output, control.Summary, shared.Summary)
		})
	}
}

// Rewind both logs to the durable events present at each crash point.
// Once the prompt has landed, a retry must never incur a second model bill.
func TestReaderCrashAroundPrompt(t *testing.T) {
	for _, point := range []string{"before-prompt", "after-prompt"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			llm := &usageLLM{text: "done"}
			a := readerTestApp(t, root, llm)
			id, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			s := a.sessionInfo(ctx, id)
			q := port.ReaderRequest{Action: "create", Request: "same"}
			orig := readerOK(t, a, s, q, "investigate")
			log, err := a.store.Read(ctx, id, 0)
			if err != nil {
				t.Fatal(err)
			}
			r := readerRecords(log, id)[0]
			if err := a.store.Truncate(ctx, id, log[len(log)-2].Seq); err != nil {
				t.Fatal(err)
			}
			boundary, want, calls := r.Start, readerCompleted, 2
			if point == "after-prompt" {
				boundary++
				want = "interrupted"
				calls = 1
			}
			if err := a.store.Truncate(ctx, r.Child, boundary); err != nil {
				t.Fatal(err)
			}
			b := readerTestApp(t, root, llm)
			for range 2 {
				got := readerOK(t, b, s, q, "investigate")
				if got.State != want || got.Run != orig.Run || llm.calls != calls {
					t.Fatal(got, llm.calls)
				}
			}
		})
	}
}

func TestReaderRecoveryRejectsMismatchedReceipt(t *testing.T) {
	ctx := context.Background()
	a, s, _ := spawnApp(t, &usageLLM{text: "done"})
	readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "original"}, "inspect")
	log, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	records := readerRecords(log, s.ID)
	if len(records) != 2 {
		t.Fatal(records)
	}
	reservation, saved := records[0], records[1]
	for _, change := range []func(*readerRecord){
		func(r *readerRecord) { r.Access = "different" },
		func(r *readerRecord) { r.Ref = "different" },
		func(r *readerRecord) { r.Seq++ },
		func(r *readerRecord) { r.State = readerRunning },
	} {
		bad := saved
		change(&bad)
		data, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		child := []event.Event{{Type: event.TypeReaderRun, Seq: saved.Seq, Data: data}}
		if _, err := a.recoverReaderReceipt(ctx, s.ID, reservation, child); err == nil {
			t.Fatal("accepted mismatched receipt")
		}
	}
	after, err := a.store.Read(ctx, s.ID, 0)
	if err != nil || len(after) != len(log) {
		t.Fatal("invalid receipt changed parent", err)
	}
}
