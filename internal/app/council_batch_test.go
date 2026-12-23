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
	t.Setenv("MAGI_COUNCIL_PROGRESS", "batched")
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
		if !strings.Contains(first.EvidencePrefix, "first") || !strings.Contains(first.EvidencePrefix, "second") {
			t.Fatal(first)
		}
		wait(5 * time.Minute)
		if len(c.reviews) != 0 {
			t.Fatal("idle review")
		}
		// The main model is still generating when the next review returns ok.
		w.batch.mu.Lock()
		w.batch.task, w.batch.seq, w.batch.hint = "goal", 102, "pending blindspot"
		w.batch.mu.Unlock()
		add("third", false)
		wait(210 * time.Second)
		if len(c.reviews) != 1 {
			t.Fatal("missing second batch")
		}
		second := <-c.reviews
		if !strings.HasPrefix(second.EvidencePrefix, first.EvidencePrefix) || !strings.Contains(second.EvidencePrefix, "third") || strings.Contains(second.EvidencePrefix, `"status":"ok"`) {
			t.Fatal(second)
		}
		if hint, seq := w.batch.take("goal", nil); hint != "pending blindspot" || seq != 102 {
			t.Fatalf("unread advice lost or relabeled: %q at %d", hint, seq)
		}
		if hint, _ := w.batch.take("goal", nil); hint != "" {
			t.Fatal("duplicate delivery")
		}
		add("fourth", false)
		cancel()
		wait(4 * time.Minute)
		if len(c.reviews) != 0 || len(c.requests) != 0 {
			t.Fatal("review after cancellation")
		}
	})
}

func TestBatchedReviewHintStaleOnlyOnUserPrompt(t *testing.T) {
	b := reviewBatch{task: "goal", hint: "hint", seq: 3}
	hint, seq := b.take("goal", nil)
	if next, _ := b.take("goal", nil); hint != "hint" || seq != 3 || next != "" {
		t.Fatal("hint must be consumed once")
	}
	// System notes (including a prior council progress note or arrival note) must not
	// invalidate a queued observation.
	b.hint = "still-fresh"
	if got, _ := b.take("goal", []event.Event{
		{Seq: 4, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorSystem, ID: "council"}},
		{Seq: 5, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorSystem, ID: "arrivals"}},
	}); got != "still-fresh" {
		t.Fatalf("system note invalidated hint: got %q, want %q", got, "still-fresh")
	}
	// A new user prompt after b.seq invalidates the observation.
	b.hint = "obsolete"
	if next, _ := b.take("goal", []event.Event{{Seq: 4, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser, ID: "cli"}}}); next != "" {
		t.Fatal("stale hint after user prompt")
	}
}

type heldReview struct {
	batchCouncil
	release chan struct{}
}

func (c *heldReview) ReviewProgress(ctx context.Context, r port.DeliberationRequest) (string, error) {
	c.reviews <- r
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.release:
		return `{"status":"ok"}`, nil
	}
}

func TestHybridReviewCountDeadlineAndCoalescing(t *testing.T) {
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")
	synctest.Test(t, func(t *testing.T) {
		c := &heldReview{release: make(chan struct{}, 4)}
		c.reviews = make(chan port.DeliberationRequest, 5)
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
		add := func(n int, bg bool) {
			for range n {
				p := resultPart("id", "evidence")
				p.ToolResult.Background = bg
				data, _ := json.Marshal(event.PartAppendedData{Role: session.RoleTool, Part: p})
				if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: event.ActorAgent}, data); err != nil {
					t.Fatal(err)
				}
			}
		}
		check := func(d time.Duration, n int) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			if len(c.reviews) != n {
				t.Fatalf("got %d calls, want %d", len(c.reviews), n)
			}
		}
		add(1, true)
		add(11, false)
		check(time.Minute, 0)
		add(1, false)
		check(0, 1)
		add(15, false)
		check(30*time.Second, 1)
		c.release <- struct{}{}
		check(0, 2)
		check(time.Minute, 2)
		c.release <- struct{}{}
		check(0, 2)
		add(1, false)
		check(179*time.Second, 2)
		check(time.Second, 3)
		c.release <- struct{}{}
		check(0, 3)
		check(5*time.Minute, 3)
		add(1, false)
		check(0, 4)
		cancel()
		check(5*time.Minute, 4)
	})
}
