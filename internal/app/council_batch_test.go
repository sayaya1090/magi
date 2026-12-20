package app

import (
	"context"
	"encoding/json"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type batchCouncil struct {
	preparationCouncil
	reviews chan port.DeliberationRequest
}

func (c *batchCouncil) ReviewProgress(ctx context.Context, r port.DeliberationRequest) (string, error) {
	c.reviews <- r
	return `{"status":"ok"}`, nil
}

func TestBatchedReviewWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &batchCouncil{reviews: make(chan port.DeliberationRequest, 4)}
		c.requests = make(chan port.DeliberationRequest, 4)
		a, wd := newApp(t, &fakeLLM{}, Config{Council: c, CouncilReviewPrefill: true})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
		if err != nil {
			t.Fatal(err)
		}
		a.setLiveTurnTask(sid, "goal")
		w := a.startCouncilPreparation(ctx, a.sessionInfo(ctx, sid))
		defer w.close()
		add := func(text string, bg bool) {
			p := resultPart(text, text)
			p.ToolResult.Background = bg
			data, _ := json.Marshal(event.PartAppendedData{Role: session.RoleTool, Part: p})
			if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: event.ActorAgent}, data); err != nil {
				t.Fatal(err)
			}
		}
		wait := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		add("background", true)
		wait(time.Minute)
		add("first", false)
		wait(200 * time.Second)
		add("second", false)
		wait(9 * time.Second)
		if len(c.reviews) != 0 || len(c.requests) != 0 {
			t.Fatal("early or duplicate prefill")
		}
		wait(time.Second)
		if len(c.reviews) != 1 {
			t.Fatal("expected one batch", len(c.reviews))
		}
		first := <-c.reviews
		if !first.BatchedReview || first.RecentOnly || !strings.Contains(first.EvidencePrefix, "first") || !strings.Contains(first.EvidencePrefix, "second") {
			t.Fatal(first)
		}
		wait(5 * time.Minute)
		if len(c.reviews) != 0 {
			t.Fatal("idle review")
		}
		add("third", false)
		wait(210 * time.Second)
		if len(c.reviews) != 1 {
			t.Fatal("missing second batch")
		}
		second := <-c.reviews
		if !strings.HasPrefix(second.EvidencePrefix, first.EvidencePrefix) || !strings.Contains(second.EvidencePrefix, "third") || strings.Contains(second.EvidencePrefix, `"status":"ok"`) {
			t.Fatal(second)
		}
		add("fourth", false)
		cancel()
		wait(4 * time.Minute)
		if len(c.reviews) != 0 || len(c.requests) != 0 {
			t.Fatal("review after cancellation")
		}
	})
}

func TestBatchedReviewHintIsTransient(t *testing.T) {
	b := reviewBatch{task: "goal", hint: "hint", seq: 3}
	if b.take("goal", nil) != "hint" || b.take("goal", nil) != "" {
		t.Fatal("hint must be consumed once")
	}
	b.hint = "obsolete"
	if b.take("goal", []event.Event{{Seq: 4, Type: event.TypePromptSubmitted}}) != "" {
		t.Fatal("stale hint")
	}
}
