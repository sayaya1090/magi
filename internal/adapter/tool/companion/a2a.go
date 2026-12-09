package companion

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/fleet"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Handing work over through a companion's A2A endpoint (stage 3 of
// docs/proposals/a2a-companion-delegation-2026-12-08.md, behind MAGI_A2A until the cutover).
//
// The same handoff as across.go, spoken as A2A: SendStreamingMessage takes the work and follows it in
// one call, so the receipt is the task id and the first event; a stream that drops is picked back up
// with SubscribeToTask, whose first event is the task as it stands; and work that ended while nobody
// was subscribed is read with GetTask, the one thing a subscription refuses. What it hears is folded
// back into the Handover the wait already reads, so nothing past this file knows which wire it was.

// ReachA2A finds a companion's A2A endpoint, here or on another machine.
//
// (nil, nil) is "no endpoint": the flag is off, or nothing advertises one. The caller then takes
// the older way, and only the older way — a handoff is carried by one wire from start to finish, so a
// receipt from one is never followed on the other.
type ReachA2A func(ctx context.Context, host, socket string) (*a2a.Client, error)

// handA2A sends the request through cl and arranges for the answer to come back down the stream.
func (h Hand) handA2A(ctx context.Context, cl *a2a.Client, target fleet.Agent, a asked, env port.ToolEnv) session.ToolResult {
	name := h.naming(target)

	// The stream outlives this call — it is how the answer comes back — so it runs on a context of
	// its own, which the wait's Done ends. Until the work has been taken it is also bound by the
	// call's context and by crossTimeout, as every crossing is.
	wctx, stop := context.WithCancel(context.Background())
	callGone := context.AfterFunc(ctx, stop)
	timer := time.AfterFunc(crossTimeout, stop)
	taken := false
	defer func() {
		callGone()
		timer.Stop()
		if !taken {
			stop()
			cl.Close()
		}
	}()

	st, err := cl.Send(wctx, a2a.Hand{Label: h.label(target), Text: a.text(), Looking: a.Looking}, a2aMessageID())
	if err != nil {
		return errText(h.a2aFailed(target, err))
	}
	first, err := st.Next()
	if err != nil {
		st.Close()
		return errText(h.a2aFailed(target, err))
	}
	var seen a2a.Seen
	seen.Event(first)
	if seen.TaskID == "" {
		st.Close()
		return errText(target.Host + " took the work but named no task for it, so there would be no way " +
			"to bring an answer back. Treat it as not sent")
	}
	taken = true
	timer.Stop()
	callGone()

	l := &listening{ready: make(chan struct{}, 1), stop: stop}
	l.heard(rename(seen.Handover(), target.Name, name))
	go l.followA2A(wctx, cl, st, &seen, target, name)

	if xerr := env.Expect(port.Elsewhere{
		Who: name, Session: seen.TaskID, Request: a.Request, AnswerAs: a.Form,
		Answer: l.answer(), Probe: l.probe(), Ready: l.ready, Done: l.stop,
	}); xerr != nil {
		l.stop()
		return errText(fmt.Sprintf("%s has the work, but the answer cannot be waited for here "+
			"(%v) — read their transcript on %s", target.Name, xerr, target.Host))
	}
	where := target.Workdir
	if where == "" {
		where = "their workspace"
	}
	return okText(fmt.Sprintf("Handed to %s, working in %s. Its receipt is %s, which is how their "+
		"answer will be named when it arrives. Carry on with the rest of your task — it comes back "+
		"here on its own, quoting what you asked. Do not wait for it and do not send it again.",
		name, where, seen.TaskID))
}

// a2aFailed is the sentence for work that was not taken.
//
// A refusal is the companion's own words, as on the older path. A door too old for A2A, and a
// companion too old for the door in front of it, say which side is behind and what to do — and are
// not retried, by this call or by falling back to the older wire (D4, §5.2).
func (h Hand) a2aFailed(target fleet.Agent, err error) string {
	if s := a2a.Explain(err, h.naming(target), target.Host); s != "" {
		return s
	}
	return fmt.Sprintf("could not hand it to %s on %s: %v", target.Name, target.Host, err)
}

var a2aMessages atomic.Int64

// a2aMessageID names one message. Unique per process and per moment, which is what spec 4.1.4 asks.
func a2aMessageID() string {
	return fmt.Sprintf("hand-%d-%d", time.Now().UnixNano(), a2aMessages.Add(1))
}

// a2aResubscribe is how soon a dropped stream is first picked back up. Once at once — a stream drops
// for a door that restarted more often than for a machine that went away — and then on the same
// backoff as the older path.
var a2aResubscribe = time.Duration(0)

// followA2A reads the stream until the work ends, and picks it back up when it drops.
func (l *listening) followA2A(ctx context.Context, cl *a2a.Client, st *a2a.Stream, seen *a2a.Seen, target fleet.Agent, name string) {
	defer cl.Close()
	wait := a2aResubscribe
	for {
		for {
			ev, err := st.Next()
			if err != nil {
				break
			}
			seen.Event(ev)
			l.heard(rename(seen.Handover(), target.Name, name))
			if seen.Ended() {
				st.Close()
				return
			}
			wait = a2aResubscribe // it was heard from, so the next drop is chased at once again
		}
		st.Close()
		// A stream that closed before a terminal state is a link that dropped, not work that finished —
		// the same distinction the older path learned by killing a companion mid-work.
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if wait = max(wait*2, firstRetry); wait > slowestRetry {
				wait = slowestRetry
			}
			next, err := cl.Subscribe(ctx, seen.TaskID)
			if err == nil {
				st = next
				break
			}
			if ctx.Err() != nil {
				return
			}
			if ended := l.a2aGone(ctx, cl, seen, err, target, name); ended {
				return
			}
		}
	}
}

// a2aGone reads a refused SubscribeToTask, and reports whether the wait is over.
func (l *listening) a2aGone(ctx context.Context, cl *a2a.Client, seen *a2a.Seen, err error, target fleet.Agent, name string) bool {
	switch {
	case a2a.Is(err, a2a.UnsupportedOperation):
		// The work ended while nobody was subscribed, and an ended task is not subscribed to (spec
		// 3.1.6). How it ended is GetTask's to say.
		t, gerr := cl.Get(ctx, seen.TaskID)
		if gerr != nil {
			return false
		}
		seen.Task(t)
		l.heard(rename(seen.Handover(), target.Name, name))
		return seen.Ended()
	case a2a.Is(err, a2a.TaskNotFound):
		// It does not know the task it gave out: it restarted, and a restart did not finish the turn
		// it was in. The ending a running companion cannot report about itself.
		l.heard(daemon.Handover{Over: true, News: name + " restarted without finishing what you " +
			"handed over. Nothing will come back. What it had done is in its transcript; the rest " +
			"was not done."})
		return true
	}
	if s := a2a.Explain(err, name, target.Host); s != "" {
		// A door or a companion that is now too old to follow the work on. Said once, not retried.
		l.heard(daemon.Handover{Over: true, News: s})
		return true
	}
	return false // a link that is down, or a door with nobody behind it yet: tried again later
}
