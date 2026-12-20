package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestCountReviewExtendsFinalJournalWithoutPreparation(t *testing.T) {
	t.Setenv("MAGI_COUNCIL_PROGRESS", "1")
	c := &batchCouncil{reviews: make(chan port.DeliberationRequest, 2)}
	a, wd := newApp(t, &fakeLLM{}, Config{Council: c})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	var evs []event.Event
	var review progressReview
	var prev string
	for i := 1; i <= 36; i++ {
		p := resultPart(fmt.Sprint(i), fmt.Sprintf("result-%d %s", i, strings.Repeat("한", 400)))
		b, _ := json.Marshal(event.PartAppendedData{Role: session.RoleTool, Part: p})
		evs = append(evs, event.Event{Seq: int64(i), Type: event.TypePartAppended, Data: b})
		if i != 12 && i != 36 {
			continue
		}
		review.check(ctx, a, s, evs, "goal", nil)
		select {
		case req := <-c.reviews:
			got := req.EvidencePrefix
			if got != councilPrefix(evs, a.councilHistoryCap(ctx, sid)) || len(got) <= 8192 || !utf8.ValidString(got) || !strings.HasPrefix(got, prev) || len(got) <= len(prev) || !strings.Contains(got, "result-1 ") {
				t.Fatalf("invalid journal at %d: %d bytes", i, len(got))
			}
			prev = got
		default:
			t.Fatalf("no review at %d", i)
		}
	}
}

func TestProgressExecutionRecordParallelReplies(t *testing.T) {
	var evs []event.Event
	part := func(id string, role session.Role, p session.Part) {
		b, _ := json.Marshal(event.PartAppendedData{MessageID: id, Role: role, Part: p})
		evs = append(evs, event.Event{Seq: int64(len(evs) + 1), Type: event.TypePartAppended, Data: b})
	}
	part("a", session.RoleAssistant, callPart("x", "read", "one.txt"))
	part("a", session.RoleAssistant, callPart("y", "read", "two.txt"))
	part("b", session.RoleTool, resultPart("y", "two"))
	part("c", session.RoleTool, resultPart("x", "one"))
	got := executionRecord(evs, 2048)
	if !strings.Contains(got, "1 read \"one.txt\" ok@4\n1 read \"two.txt\" ok@3") {
		t.Fatal(got)
	}
	evs = append(evs, event.Event{Seq: 6, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser}})
	if executionRecord(evs, 2048) != "" {
		t.Fatal("cross-turn leakage")
	}
}
