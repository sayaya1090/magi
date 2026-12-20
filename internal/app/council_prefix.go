package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// councilPrefixCap is the history cap when the main model's window is unknown.
const councilPrefixCap = 64 * 1024

const councilHistoryOmitted = "[Earlier history omitted to keep the cache prefix within its size limit.]\n"

// councilFixedReserve leaves room for what a council call carries besides the history
// (guidance, actions, diff, snapshot). Measured 2026-11-11 over 225 council calls: median
// 22,472 B, p90 61,107 B.
const councilFixedReserve = 64 * 1024

// councilPrefixFloor keeps some history even for a small window.
const councilPrefixFloor = 16 * 1024

// councilPrefixCapFor sizes the history to 80% of the main model's window minus the fixed
// reserve. Tokens are converted at 2 bytes each: Korean history measured ~0.49 tokens/byte,
// so the usual 4 bytes/token estimate would overrun the window by about half.
func councilPrefixCapFor(window int) int {
	if window <= 0 {
		return councilPrefixCap
	}
	c := window*8/10*2 - councilFixedReserve
	if c < councilPrefixFloor {
		return councilPrefixFloor
	}
	return c
}

// councilHistoryCap is the cap for session sid. Prefill and the council call must use the
// same value, or the prefix they build differs and the cached prefill is thrown away.
func (a *App) councilHistoryCap(ctx context.Context, sid session.SessionID) int {
	return councilPrefixCapFor(a.contextWindow(a.sessionInfo(ctx, sid).Model.Model))
}

// councilPrefix is chronological, not a rolling summary rewritten each round.
// Reports and previous verdicts keep their identities; neither is tool evidence.
// Overflow starts a new cache prefix. Current-state evidence is always supplied
// separately by councilAdvice, so this history never replaces fresh observations.
func councilPrefix(evs []event.Event, limit int) string {
	const header = "# Chronological turn history\nHistorical state may be superseded by later results and the current review snapshot.\n"
	const omitted = councilHistoryOmitted
	dropped := false
	var entries []string
	size := len(header) + len(omitted)
	walkCouncilHistory(evs, evidenceLine, func(seq int64, label, body string) {
		line := fmt.Sprintf("\n## %d %s\n%s\n", seq, label, text.HeadTail(body, councilActionCap))
		entries = append(entries, line)
		size += len(line)
		// Trim to half the cap at once, not one entry per append: the head then stays fixed
		// for many appends, so a prefill or council call extends the prefix it already cached
		// instead of rewriting all of it each time the oldest entry slides off.
		if size > limit {
			for size > limit/2 && len(entries) > 1 {
				dropped = true
				size -= len(entries[0])
				entries = entries[1:]
			}
		}
	})
	if dropped {
		return header + omitted + strings.Join(entries, "")
	}
	return header + strings.Join(entries, "")
}

type councilPreparer interface {
	Prepare(context.Context, port.DeliberationRequest) error
}

// Render from canonical events before applying either review's budget.
func walkCouncilHistory(evs []event.Event, render func(toolCallBrief, string, string) string, visit func(int64, string, string)) {
	start := 0
	for i, e := range evs {
		if e.Type == event.TypeTurnFinished {
			start = i + 1
		}
	}
	calls := map[string]toolCallBrief{}
	for _, e := range evs[start:] {
		label, body := "", ""
		switch e.Type {
		case event.TypePromptSubmitted:
			if e.Actor.Kind == event.ActorUser {
				label = "User request"
				body = string(e.Data)
			}
		case event.TypePartAppended:
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			switch d.Part.Kind {
			case session.PartToolCall:
				if c := d.Part.ToolCall; c != nil {
					calls[c.CallID] = toolCallBrief{name: c.Name, args: evidenceArgs(c.Name, c.Args)}
				}
			case session.PartToolResult:
				if r := d.Part.ToolResult; r != nil {
					b := calls[r.CallID]
					label = "Tool result"
					status := "ok"
					if r.IsError {
						status = "error"
					}
					if b.name == "council" {
						label = "Previous council response (judgment, not execution evidence)"
					}
					body = render(b, status, toolResultText(r.Content))
				}
			case session.PartText:
				if d.Role == session.RoleAssistant {
					label = "Assistant claim (not execution evidence)"
					body = d.Part.Text
				}
			}
		case event.TypeCouncilVerdict, event.TypeCouncilDecided:
			label = "Previous council judgment (not execution evidence)"
			body = string(e.Data)
		case event.TypeTodosChanged:
			label = "Plan update"
			body = string(e.Data)
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		visit(e.Seq, label, body)
	}
}

// A single worker per turn coalesces notifications and is cancelled with the turn.
// Native preparation does not ask for a judgment. Explicit batched review
// replaces it with one disposable generation per active window.
type councilPreparation struct {
	batch    *reviewBatch
	wake     chan struct{}
	stop     context.CancelFunc
	done     chan struct{}
	mu       sync.Mutex
	closed   bool
	prepared string // last successfully prepared history, guarded by mu
	pending  string
	ready    chan struct{}
}

func (a *App) startCouncilPreparation(ctx context.Context, s session.Session) *councilPreparation {
	c := a.councilFor(s.ID)
	prep, native := c.(councilPreparer)
	_, reviews := c.(progressReviewer)
	if (a.cfg.CouncilReviewPrefill && !reviews) || (!a.cfg.CouncilReviewPrefill && !native) {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &councilPreparation{wake: make(chan struct{}, 1), stop: cancel, done: make(chan struct{})}
	if a.cfg.CouncilReviewPrefill {
		w.batch = &reviewBatch{results: make(chan time.Time, 1)}
	}
	a.mu.Lock()
	a.stateLocked(s.ID).councilPreparation = w
	a.mu.Unlock()
	go func() {
		defer close(w.done)
		if w.batch != nil {
			w.batch.run(ctx, a, s, 210*time.Second)
			return
		}
		var last string
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			}
			timer := time.NewTimer(1500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			evs, err := a.store.Read(ctx, s.ID, 0)
			if err != nil {
				continue
			}
			prefix := councilPrefix(filterDeferredEvents(a.taskEvents(s.ID, evs), abandonedPromptIDs(evs)), a.councilHistoryCap(ctx, s.ID))
			if prefix == last {
				continue
			}
			members, rule := a.councilParams()
			bounded, stop := context.WithTimeout(ctx, 30*time.Second)
			started := time.Now()
			w.mu.Lock()
			w.pending, w.ready = prefix, make(chan struct{})
			w.mu.Unlock()
			err = prep.Prepare(bounded, port.DeliberationRequest{EvidencePrefix: prefix, Members: members, Rule: rule, DefaultModel: a.sessionInfo(ctx, s.ID).Model.Model})
			stop()
			w.mu.Lock()
			if err == nil {
				w.prepared = prefix
			}
			close(w.ready)
			w.pending, w.ready = "", nil
			w.mu.Unlock()
			switch {
			case errors.Is(err, port.ErrCapabilityAbsent):
				last = prefix // examined but unsupported; no generated fallback
			case errors.Is(err, port.ErrPrefillBusy), errors.Is(err, context.Canceled) && ctx.Err() == nil:
				timer := time.NewTimer(250 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					w.notify()
				}
			case err != nil && ctx.Err() == nil:
				log.Printf("magi: council prefix preparation failed after %s: %v", time.Since(started).Round(time.Millisecond), err)
			case err == nil:
				last = prefix
			}
		}
	}()
	return w
}
func (w *councilPreparation) notify() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}
func (w *councilPreparation) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.closed = true
	w.stop()
	w.mu.Unlock()
	<-w.done
}

func (a *App) notifyCouncilPreparation(sid session.SessionID, ev event.Event) {
	w := a.turnPreparation(sid)
	if w != nil && w.batch != nil {
		if ev.Type == event.TypePartAppended {
			var d event.PartAppendedData
			if json.Unmarshal(ev.Data, &d) == nil && d.Role == session.RoleTool && d.Part.ToolResult != nil && !d.Part.ToolResult.Background {
				select {
				case w.batch.results <- time.Now():
				default:
				}
			}
		}
		return
	}
	w.notify()
}

func (a *App) turnPreparation(sid session.SessionID) *councilPreparation {
	a.mu.Lock()
	st, ok := a.stateIf(sid)
	var w *councilPreparation
	if ok {
		w = st.councilPreparation
	}
	a.mu.Unlock()
	return w
}

// Join only a request already preparing this exact history or an earlier
// prefix. Never wait for a scheduled wake, unrelated work or a busy retry.
// Bound the wait to a tenth of the interim deadline and honor preemption.
func (w *councilPreparation) awaitPrefix(ctx context.Context, full string, maxGrowth int) {
	if w == nil || os.Getenv("MAGI_COUNCIL_PREFILL_PREEMPT") == "1" {
		return
	}
	w.mu.Lock()
	pending, ready := w.pending, w.ready
	w.mu.Unlock()
	if ready == nil || pending == "" || len(full)-len(pending) > maxGrowth || !strings.HasPrefix(full, pending) {
		return
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case <-ready:
	case <-ctx.Done():
	case <-timer.C:
	}
}
