package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

const hybridResults = 12
const hybridInterval = 4 * time.Minute

// Coalesce notifications while the worker is busy. The event journal is
// authoritative for both the count and the contents of each review.
type reviewBatch struct {
	hybrid     bool
	started    time.Time
	pending    int
	results    chan time.Time
	mu         sync.Mutex
	task, hint string
	seq        int64
}

func (b *reviewBatch) take(task string, evs []event.Event) (string, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	hint := b.hint
	b.hint = ""
	if hint == "" {
		return "", 0
	}
	if b.task != task {
		return "", b.seq
	}
	for i := len(evs) - 1; i >= 0 && evs[i].Seq > b.seq; i-- {
		switch evs[i].Type {
		case event.TypePromptSubmitted:
			if evs[i].Actor.Kind == event.ActorUser {
				return "", b.seq
			}
		case event.TypeTurnFinished, event.TypeCouncilConvened, event.TypeCouncilDecided:
			return "", b.seq
		}
	}
	return hint, b.seq
}

func (b *reviewBatch) notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending++
	if b.pending == 1 || (b.hybrid && b.pending == hybridResults) {
		select {
		case b.results <- time.Now():
		default:
		}
	}
}

// Hybrid deadlines run from turn start or the last dispatch, even while
// a review is generating. No timer is needed until some evidence arrives.
func (b *reviewBatch) wait(ctx context.Context, anchor time.Time) (string, bool) {
	var first time.Time
	select {
	case <-ctx.Done():
		return "", false
	case first = <-b.results:
	}
	deadline := first.Add(210 * time.Second)
	if b.hybrid {
		deadline = anchor.Add(hybridInterval)
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		b.mu.Lock()
		due := b.hybrid && b.pending >= hybridResults
		if due || !time.Now().Before(deadline) {
			b.pending = 0
			select {
			case <-b.results:
			default:
			}
			b.mu.Unlock()
			if due {
				return "count", true
			}
			return "timer", true
		}
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", false
		case <-timer.C:
		case <-b.results:
		}
	}
}

func (b *reviewBatch) run(ctx context.Context, a *App, s session.Session) {
	discard := func(seq int64, reason string) {
		a.auditReview(s.ID, reviewRecord{Phase: "discard", Seq: seq, Status: reason})
	}
	defer func() {
		b.mu.Lock()
		hint, seq := b.hint, b.seq
		b.hint = ""
		b.mu.Unlock()
		if hint != "" {
			discard(seq, "closed")
		}
	}()
	var last int64
	anchor := b.started
	mode := "batched"
	if b.hybrid {
		mode = "hybrid"
	}
	for {
		trigger, ok := b.wait(ctx, anchor)
		if !ok || ctx.Err() != nil {
			return
		}
		reviewer, ok := a.councilFor(s.ID).(progressReviewer)
		if !ok {
			return
		}
		evs, err := a.store.Read(ctx, s.ID, 0)
		if err != nil {
			continue
		}
		task := a.turnTaskNow(s.ID)
		evs = filterDeferredEvents(a.taskEvents(s.ID, evs), abandonedPromptIDs(evs))
		fresh := freshResults(evs, last)
		if len(fresh) == 0 || task == "" {
			continue
		}
		// A result can be visible in the previous snapshot before its
		// notification is processed. Never count that result twice.
		if trigger == "count" && len(fresh) < hybridResults && time.Since(anchor) < hybridInterval {
			b.mu.Lock()
			b.pending += len(fresh)
			select {
			case b.results <- time.Now():
			default:
			}
			b.mu.Unlock()
			continue
		}
		last = evs[len(evs)-1].Seq
		started := time.Now()
		anchor = started
		status, hint, size := a.reviewJournal(ctx, s, reviewer, nil, task, evs, fresh)
		if ctx.Err() != nil {
			if hint != "" {
				discard(last, "cancelled")
			}
			return
		}
		// Reviews cover different fresh results. Silence on the next batch
		// cannot retract an unread finding or advance its freshness boundary.
		if hint != "" {
			b.mu.Lock()
			old, seq := b.hint, b.seq
			b.task, b.seq, b.hint = task, last, hint
			b.mu.Unlock()
			if old != "" {
				discard(seq, "superseded")
			}
		}
		data, _ := json.Marshal(event.ToolProgressData{Name: "council_progress", Text: fmt.Sprintf("status=%s queued=%t ms=%d history=%s bytes=%d results=%d trigger=%s", status, hint != "", time.Since(started).Milliseconds(), mode, size, len(fresh), trigger)})
		a.publishTransient(s.ID, event.TypeToolProgress, event.Actor{Kind: event.ActorSystem, ID: "council_progress"}, data)
	}
}
