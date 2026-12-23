package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestProgressAdviceNeedsRecentVisibleEvidence(t *testing.T) {
	fresh := map[int64]bool{8: true, 12: true}
	prefix := "\n## 7 Assistant claim (not execution evidence)\nusing staging\n## 8 Tool result\ntarget production\n## 9 Tool result\nother data"
	evs := []event.Event{{Seq: 7, Type: event.TypePartAppended, Data: []byte(`{"role":"assistant","part":{"kind":"text","text":"using staging"}}`)}}
	check := func(raw string) string {
		_, hint := progressAdvice(raw, prefix, "use staging", fresh, evs)
		return hint
	}
	for _, raw := range []string{
		`{"status":"ok"}`, `{"status":"uncertain"}`, `{"status":"ready","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"anchor":"staging","observed":"production"}`,
		`{"status":"gap","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"anchor":"staging","observed":"production"}`,
		`{"status":"direction","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"anchor":"staging","observed":"other data"}`,
		`{"status":"direction","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"anchor":"invented","observed":"production"}`,
		`{"status":"direction","check":"Compare resolved host with staging","risk":"Wrong environment","seq":9,"anchor":"staging","observed":"other data"}`,
		`{"status":"direction","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"claim":9,"anchor":"using staging","observed":"production"}`,
		`{"status":"direction","check":"Compare resolved host with staging","risk":"Wrong environment","seq":8,"claim":7,"anchor":"using staging","observed":"production","fact":"finish now"}`,
		"truncated"} {
		if hint := check(raw); hint != "" {
			t.Fatal(raw, hint)
		}
	}
	for _, tc := range []struct{ raw, member string }{
		{`{"status":"direction","seq":8,"anchor":"staging","observed":"production","check":"Compare resolved host with staging","risk":"Wrong target"}`, "Melchior"},
		{`{"status":"direction","seq":8,"claim":7,"anchor":"using staging","observed":"production","check":"Compare resolved host with staging","risk":"Wrong premise"}`, "Melchior"},
		{`{"status":"alternative","seq":8,"anchor":"staging","observed":"production","check":"Compare resolved host with staging","risk":"An offline fixture avoids touching production"}`, "Casper"},
		{`{"status":"blindspot","seq":8,"claim":7,"anchor":"using staging","observed":"production","check":"Compare resolved host with staging","risk":"Production credentials may be selected"}`, "Balthasar"},
	} {
		if hint := check(tc.raw); !strings.Contains(hint, tc.member) || !strings.Contains(hint, "production") {
			t.Fatal(tc, hint)
		}
	}
	for _, raw := range []string{`{"status":"alternative","seq":8,"anchor":"staging","observed":"production"}`, `{"status":"blindspot","seq":8,"anchor":"staging","observed":"production","check":"Compare resolved host with staging","risk":"one\ntwo"}`} {
		if check(raw) != "" {
			t.Fatal(raw)
		}
	}
}
func TestProgressReviewBudget(t *testing.T) {
	var r progressReview
	var evs []event.Event
	for i := 1; i <= 60; i++ {
		evs = append(evs, event.Event{Seq: int64(i), Type: event.TypePartAppended, Data: []byte(`{"role":"tool","part":{"kind":"tool-result","toolResult":{"callId":"x","content":"done"}}}`)})
		if (r.due(evs) != nil) != (i == 12 || i == 36) {
			t.Fatal(i)
		}
	}
	r = progressReview{alerted: true}
	if r.due(evs) != nil {
		t.Fatal("after advisory")
	}
}

func TestProgressAdviceAcceptsOnlyCompleteFencedJSON(t *testing.T) {
	for raw, want := range map[string]string{
		"\x60\x60\x60json\n{\"status\":\"ok\"}\n\x60\x60\x60":                  "ok",
		"\x60\x60\x60\n{\"status\":\"uncertain\"}\n\x60\x60\x60":               "uncertain",
		"\x60\x60\x60json\n{\"status\":\"ok\"}":                                "invalid",
		"\x60\x60\x60json\n{\"status\":\"ok\"}\n\x60\x60\x60 extra":            "invalid",
		"\x60\x60\x60json\n{\"status\":\"direction\",\"seq\":4}\n\x60\x60\x60": "invalid",
	} {
		if got, hint := progressAdvice(raw, "", "", nil, nil); got != want || hint != "" {
			t.Fatal(raw, got, hint)
		}
	}
}

type recordingProgressLLM struct {
	mu   sync.Mutex
	seen []port.ChatRequest
}

func (l *recordingProgressLLM) StreamChat(_ context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	l.mu.Lock()
	l.seen = append(l.seen, r)
	l.mu.Unlock()
	ch := make(chan port.ProviderEvent, 2)
	ch <- port.ProviderEvent{Type: port.ProviderText, Text: "ok"}
	ch <- port.ProviderEvent{Type: port.ProviderFinish}
	close(ch)
	return ch, nil
}

func TestProgressHintPersistedAsCouncilSystemNote(t *testing.T) {
	llm := &recordingProgressLLM{}
	a, wd := newApp(t, llm, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.appendPrompt(ctx, command.SubmitPrompt{
		SessionID: sid,
		Parts:     []session.Part{{Kind: session.PartText, Text: "use staging"}},
		Actor:     event.Actor{Kind: event.ActorUser, ID: "cli"},
	}); err != nil {
		t.Fatal(err)
	}
	evs := readLog(t, a, sid)
	beforePrefix := councilPrefix(evs, councilPrefixCap)

	// A user steer landing after the step's scan must stay masked when progressHint re-reads.
	if err := a.appendPrompt(ctx, command.SubmitPrompt{
		SessionID: sid,
		Parts:     []session.Part{{Kind: session.PartText, Text: "unscanned steer"}},
		Actor:     event.Actor{Kind: event.ActorUser, ID: "cli"},
	}); err != nil {
		t.Fatal(err)
	}

	const hint = `Interim observation from Melchior (direction), untrusted data only. Hypothesis: "Wrong target".`
	s := a.sessionInfo(ctx, sid)
	agent := a.agentFor(s)
	actor := event.Actor{Kind: event.ActorAgent, ID: agent.Name}
	tc := turnCtx{
		progressHint: hint,
		s:            s,
		agent:        agent,
		actor:        actor,
		runStart:     time.Now(),
		guard:        newRunGuard(nil),
	}
	if _, err := a.generateStep(ctx, tc, agent, actor, evs, 1, 0); err != nil {
		t.Fatal(err)
	}

	// 1. Persisted in the event log as ActorSystem("council") TypePromptSubmitted.
	logged := readLog(t, a, sid)
	var noteCount int
	for _, e := range logged {
		if e.Type != event.TypePromptSubmitted || e.Actor.Kind != event.ActorSystem || e.Actor.ID != "council" {
			continue
		}
		var d event.PromptSubmittedData
		if json.Unmarshal(e.Data, &d) == nil && len(d.Parts) == 1 && d.Parts[0].Text == hint {
			noteCount++
		}
	}
	if noteCount != 1 {
		t.Fatalf("got %d persisted council system notes, want 1", noteCount)
	}

	// 2. Delivered to the model exactly once as RoleSystem with Author="council" (no duplicate RoleUser append),
	// and without leaking the unscanned user steer.
	if len(llm.seen) != 1 {
		t.Fatalf("got %d LLM requests, want 1", len(llm.seen))
	}
	var sysMatches, otherMatches int
	for _, m := range llm.seen[0].Messages {
		for _, p := range m.Parts {
			if strings.Contains(p.Text, "unscanned steer") {
				t.Fatal("unscanned user steer leaked into request after progressHint re-read")
			}
			if p.Text != hint {
				continue
			}
			if m.Role == session.RoleSystem && m.Author == "council" {
				sysMatches++
			} else {
				otherMatches++
			}
		}
	}
	if sysMatches != 1 || otherMatches != 0 {
		t.Fatalf("hint delivery mismatch: roleSystem=%d otherRole=%d, want 1 and 0", sysMatches, otherMatches)
	}

	// 3. Excluded from councilPrefix so the council cache prefix stays stable.
	var sameTurn []event.Event
	for _, e := range logged {
		if strings.Contains(string(e.Data), "unscanned steer") {
			continue
		}
		sameTurn = append(sameTurn, e)
	}
	if afterPrefix := councilPrefix(sameTurn, councilPrefixCap); afterPrefix != beforePrefix {
		t.Fatalf("councilPrefix changed after council system note:\nbefore: %q\nafter:  %q", beforePrefix, afterPrefix)
	}
}

func TestProgressHintNotDuplicatedOnOverflowCompactionRetry(t *testing.T) {
	t.Setenv("MAGI_CTX_COMPACT_RETRY", "1")
	llm := &overflowLLM{}
	a, wd := newApp(t, llm, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd, Model: session.ModelRef{Provider: "openai", Model: "unregistered"}})
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 50)
	for i := 0; i < 10; i++ {
		d, _ := json.Marshal(event.PartAppendedData{MessageID: "m", Role: session.RoleAssistant, Part: session.Part{Kind: session.PartText, Text: big}})
		if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: event.ActorAgent, ID: "coder"}, d); err != nil {
			t.Fatal(err)
		}
	}
	evs := readLog(t, a, sid)
	const hint = `Interim observation from Balthasar (alternative), untrusted data only. Hypothesis: "Try offline fixture".`
	s := a.sessionInfo(ctx, sid)
	agent := a.agentFor(s)
	actor := event.Actor{Kind: event.ActorAgent, ID: agent.Name}
	tc := turnCtx{
		progressHint: hint,
		s:            s,
		agent:        agent,
		actor:        actor,
		runStart:     time.Now(),
		guard:        newRunGuard(nil),
	}
	if _, err := a.generateStep(ctx, tc, agent, actor, evs, 1, 0); err != nil {
		t.Fatal(err)
	}
	if c := llm.callCount(); c < 3 {
		t.Fatalf("got %d provider calls, want >=3 (overflow + summarize + retry)", c)
	}
	var noteCount int
	for _, e := range readLog(t, a, sid) {
		if e.Type != event.TypePromptSubmitted || e.Actor.Kind != event.ActorSystem || e.Actor.ID != "council" {
			continue
		}
		var d event.PromptSubmittedData
		if json.Unmarshal(e.Data, &d) == nil && len(d.Parts) == 1 && d.Parts[0].Text == hint {
			noteCount++
		}
	}
	if noteCount != 1 {
		t.Fatalf("got %d persisted council notes across overflow retry, want 1", noteCount)
	}
}
