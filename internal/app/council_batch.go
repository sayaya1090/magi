package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Only the first result starts a window. During generation the channel
// retains the first arrival for the next window, never a queue of prompts.
type reviewBatch struct {
	results    chan time.Time
	mu         sync.Mutex
	task, hint string
	seq        int64
}

func (b *reviewBatch) take(task string, evs []event.Event) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	hint := b.hint
	b.hint = ""
	if hint == "" || b.task != task {
		return ""
	}
	for i := len(evs) - 1; i >= 0 && evs[i].Seq > b.seq; i-- {
		switch evs[i].Type {
		case event.TypePromptSubmitted, event.TypeTurnFinished, event.TypeCouncilConvened, event.TypeCouncilDecided:
			return ""
		}
	}
	return hint
}

func (b *reviewBatch) run(ctx context.Context, a *App, s session.Session, interval time.Duration) {
	var last int64
	for {
		var first time.Time
		select {
		case <-ctx.Done():
			return
		case first = <-b.results:
		}
		timer := time.NewTimer(time.Until(first.Add(interval)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		// All arrivals before this read belong to this batch.
		select {
		case <-b.results:
		default:
		}
		if ctx.Err() != nil {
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
		last = evs[len(evs)-1].Seq
		members, _ := a.councilParams()
		prefix := councilPrefix(evs, a.councilHistoryCap(ctx, s.ID))
		req := port.DeliberationRequest{BatchedReview: true, Task: task, Members: members, DefaultModel: s.Model.Model, EvidencePrefix: prefix}
		started := time.Now()
		bounded, cancel := context.WithTimeout(ctx, 150*time.Second)
		raw, err := reviewer.ReviewProgress(bounded, req)
		status, hint := "unavailable", ""
		switch {
		case errors.Is(bounded.Err(), context.DeadlineExceeded):
			status = "timeout"
		case errors.Is(err, port.ErrReviewTruncated):
			status = "truncated"
		case err == nil && bounded.Err() == nil:
			status, hint = progressAdvice(raw, prefix, task, fresh, evs)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		// A newer assessment supersedes any unread observation.
		b.mu.Lock()
		b.task, b.seq, b.hint = task, last, hint
		b.mu.Unlock()
		data, _ := json.Marshal(event.ToolProgressData{Name: "council_progress", Text: fmt.Sprintf("status=%s queued=%t ms=%d history=batched bytes=%d results=%d", status, hint != "", time.Since(started).Milliseconds(), len(prefix), len(fresh))})
		a.publishTransient(s.ID, event.TypeToolProgress, event.Actor{Kind: event.ActorSystem, ID: "council_progress"}, data)
	}
}
