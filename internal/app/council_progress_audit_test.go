package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

type progressReply string

func (r progressReply) ReviewProgress(context.Context, port.DeliberationRequest) (string, error) {
	return string(r), nil
}

type observeProgress struct {
	fakeLLM
	last port.ChatRequest
}

func (p *observeProgress) StreamChat(ctx context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	p.last = r
	return p.fakeLLM.StreamChat(ctx, r)
}

func TestProgressAuditSeparatedFromJournal(t *testing.T) {
	t.Setenv("MAGI_COUNCIL_AUDIT", "1")
	dir := t.TempDir()
	provider := &observeProgress{}
	a, wd := newApp(t, provider, Config{StoreDir: dir})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	data, _ := json.Marshal(event.PartAppendedData{Role: session.RoleTool, Part: resultPart("x", "production")})
	if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: event.ActorAgent}, data); err != nil {
		t.Fatal(err)
	}
	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	seq := evs[len(evs)-1].Seq
	raw, _ := json.Marshal(map[string]any{"status": "direction", "seq": seq, "anchor": "staging", "observed": "production", "risk": "wrong destination", "check": "compare resolved hosts"})
	status, hint, _ := a.reviewJournal(ctx, s, progressReply(raw), nil, "use staging", evs, freshResults(evs, 0))
	if status != "direction" || !strings.Contains(hint, "compare resolved hosts") {
		t.Fatal(status, hint)
	}
	agent := a.agentFor(s)
	tc := turnCtx{s: s, agent: agent, progressHint: hint, progressSeq: seq}
	if err := a.appendFact(ctx, sid, event.TypeToolStarted, event.Actor{Kind: event.ActorAgent}, json.RawMessage(`{"callId":"extra","tool":"read"}`)); err != nil {
		t.Fatal(err)
	}
	evs = readLog(t, a, sid)
	sr, err := a.generateStep(ctx, tc, agent, event.Actor{Kind: event.ActorAgent}, evs, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs := provider.last.Messages
	matches := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			if strings.HasPrefix(p.Text, hint) {
				if m.Role != session.RoleSystem || m.Author != "council" || !strings.Contains(p.Text, "Subsequent tool starts: 1.") {
					t.Fatal(m)
				}
				matches++
			}
		}
	}
	if matches != 1 {
		t.Fatalf("advice count %d: %+v", matches, msgs)
	}
	path := filepath.Join(dir, "council-audit", string(sid)+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for _, phase := range []string{"review", "request", "response"} {
		var r reviewRecord
		if err := dec.Decode(&r); err != nil || r.Phase != phase || r.Seq != seq || r.Session != sid {
			t.Fatal(err, r)
		}
		if phase == "request" && (r.AdditionalStarts == nil || *r.AdditionalStarts != 1) {
			t.Fatal(r)
		}
		if phase == "review" && (r.Raw != string(raw) || r.Advice != hint) {
			t.Fatal(r)
		}
		if phase == "response" && (r.Message == "" || r.Message != sr.msgID) {
			t.Fatal(r)
		}
	}
	history, err := a.store.Read(ctx, sid, 0)
	if err != nil || strings.Contains(councilPrefix(history, councilPrefixCap), "compare resolved hosts") {
		t.Fatal("journal polluted", err)
	}
	t.Setenv("MAGI_COUNCIL_AUDIT", "off")
	a.auditReview("other", reviewRecord{Phase: "review"})
	if _, err := os.Stat(filepath.Join(dir, "council-audit", "other.jsonl")); !os.IsNotExist(err) {
		t.Fatal("opt out ignored")
	}
}

func TestProgressTrimmedPlan(t *testing.T) {
	evs := []event.Event{prefixPart(1, session.Part{Kind: session.PartText, Text: "earlier turn"}), {Seq: 2, Type: event.TypeTurnFinished},
		{Seq: 3, Type: event.TypeTodosChanged, Data: json.RawMessage(`{"todos":[{"status":"pending","content":"verify boundary"}]}`)},
		prefixPart(4, session.Part{Kind: session.PartText, Text: "check assumptions"}),
		{Seq: 5, Type: event.TypeCouncilVerdict, Data: json.RawMessage(`{"decision":"forbidden verdict"}`)}}
	got := progressContext(evs, map[int64]bool{4: true}, true)
	if !strings.Contains(got, "verify boundary") || !strings.Contains(got, "check assumptions") || strings.Contains(got, "earlier turn") || strings.Contains(got, "forbidden verdict") {
		t.Fatal(got)
	}
}
