package app

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// appendFact persists a fact event (assigning seq) and publishes it on the bus.
func (a *App) appendFact(ctx context.Context, sid session.SessionID, typ event.Type, actor event.Actor, data json.RawMessage) error {
	ev := event.Event{SessionID: sid, Type: typ, Actor: actor, TS: time.Now(), Data: data}
	seqs, err := a.store.Append(ctx, sid, ev)
	if err != nil {
		return err
	}
	ev.Seq = seqs[0]
	a.touch(sid)
	a.bus.Publish(ev)
	if typ == event.TypePartAppended || typ == event.TypeCouncilVerdict || typ == event.TypeCouncilDecided || typ == event.TypeTodosChanged || typ == event.TypePromptSubmitted {
		a.notifyCouncilPreparation(sid, ev)
	}
	return nil
}

// appendBestEffort is appendFact for a write whose caller has nowhere to send a failure: a turn's
// ending, a plan change, an abandoned prompt, a model switch. Each was `_ = a.appendFact(...)`, and a
// store that could not be written left no trace at all — the screen then shows a turn that never
// finished, or a plan that never changed, and nothing anywhere says why. The failure is logged, the
// way todos.go already logged its labels.
func (a *App) appendBestEffort(ctx context.Context, sid session.SessionID, typ event.Type, actor event.Actor, data json.RawMessage) {
	if err := a.appendFact(ctx, sid, typ, actor, data); err != nil {
		log.Printf("magi: recording %s in %s: %v", typ, sid, err)
	}
}

// bear writes the session.created fact this session has been holding, if it still holds one.
//
// Called from the one place every append passes through, so the log's first entry is created and
// the second is whatever arrived — the order the store and every reader of it have always seen.
// Idempotent: the field is cleared under the lock before the append, so two events racing to be
// the first cannot write two created facts.
func (a *App) bear(ctx context.Context, sid session.SessionID) error {
	a.mu.Lock()
	st, ok := a.stateIf(sid)
	if !ok {
		a.mu.Unlock()
		return nil
	}
	if st.born == nil {
		// Somebody else is mid-bear (or the session is long born). Waiting here is what keeps a
		// second event from overtaking the created append inside the store.
		// On waking the waiter RE-ENTERS rather than assuming the birth landed: a failed append
		// puts born back, and a waiter returning nil in that window races the retry exactly the
		// way this function exists to prevent (review's finding on the first cut).
		wait := st.bornWait
		a.mu.Unlock()
		if wait != nil {
			// Iteration, not recursion: under a pathologically failing store every retry round
			// would otherwise add a frame. Local-disk appends make the wait finite in practice;
			// a hung network filesystem is accepted as the caller's hang, not guarded here.
			<-wait
			return a.bear(ctx, sid)
		}
		return nil
	}
	born := st.born
	st.born = nil
	flight := make(chan struct{})
	st.bornWait = flight
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if st, ok := a.stateIf(sid); ok && st.bornWait == flight {
			st.bornWait = nil
		}
		a.mu.Unlock()
		close(flight)
	}()

	ev := event.Event{SessionID: sid, Type: event.TypeSessionCreated, Actor: born.actor,
		TS: born.at, Data: born.data}
	seqs, err := a.rawStore.Append(ctx, sid, ev)
	if err != nil {
		// Put it back: a failed write must not leave the session permanently unborn, with every
		// later event landing in a log that never says what the session is.
		a.mu.Lock()
		if st, ok := a.stateIf(sid); ok && st.born == nil {
			st.born = born
		}
		a.mu.Unlock()
		return err
	}
	ev.Seq = seqs[0]
	a.bus.Publish(ev)
	return nil
}

// appendPromptText appends a single-text-part PromptSubmitted event to a session — the shared
// shape behind every "inject a note into a conversation" site (subagent Q&A, subagent results,
// refine success/failure records, plan-council notes, planner findings). Callers that must
// outlive the current turn pass context.WithoutCancel(ctx); the error is returned for the few
// sites that care and ignored (`_ =`) by the fire-and-forget ones.
func (a *App) appendPromptText(ctx context.Context, sid session.SessionID, actor event.Actor, text string) error {
	pd, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "m_" + newID(),
		Parts:     []session.Part{{Kind: session.PartText, Text: text}},
	})
	return a.appendFact(ctx, sid, event.TypePromptSubmitted, actor, pd)
}

// notePromptText is appendPromptText for a note the loop leaves for the model — a steer, a nudge,
// a permission outcome — where the caller has no one to hand a failure to. A note that did not land
// is advice the model never read, so the failure is logged rather than discarded (see
// appendBestEffort).
func (a *App) notePromptText(ctx context.Context, sid session.SessionID, actor event.Actor, text string) {
	if err := a.appendPromptText(ctx, sid, actor, text); err != nil {
		log.Printf("magi: recording a note from %s in %s: %v", actor.ID, sid, err)
	}
}

// AppendCronRun writes what a scheduled COMMAND did into its session.
//
// A prompt job's session fills itself — the turn writes the prompt, the steps and the answer. A
// command job calls no model, so nothing would be written at all unless this did it, and a firing
// that left no trace is indistinguishable from one that never happened.
//
// Written as a prompt fact rather than a new event type: every reader this tree has already draws
// prompts (the transcript door, the console, the plugin, `magi --resume`), and a shape nobody
// renders is a record only a grep can find.
func (a *App) AppendCronRun(ctx context.Context, sid session.SessionID, actor event.Actor, text string) error {
	return a.appendPromptText(ctx, sid, actor, text)
}

// publishTransient publishes a bus-only event (not persisted). No-op when the App
// was built without a bus (minimal test construction) — a transient event has no
// meaning with no subscribers.
func (a *App) publishTransient(sid session.SessionID, typ event.Type, actor event.Actor, data json.RawMessage) {
	if a.bus == nil {
		return
	}
	a.touch(sid)
	a.bus.Publish(event.Event{SessionID: sid, Type: typ, Actor: actor, TS: time.Now(), Data: data})
}

// emitToolProgress publishes a long-running tool's live progress note as a
// transient (bus-only, droppable) event so the TUI and headless stream can show
// what is being waited on. No-op when the bus is absent.
func (a *App) emitToolProgress(sid session.SessionID, actor event.Actor, callID, name, text string) {
	a.noteDoing(sid, callID, text)
	d, _ := json.Marshal(event.ToolProgressData{CallID: callID, Name: name, Text: text})
	a.publishTransient(sid, event.TypeToolProgress, actor, d)
}

// noteDoing keeps the latest progress note where a reader OUTSIDE this process can be told it.
//
// The bus reaches subscribers in this process — the terminal drawing its own daemon, the headless
// stream. A browser console is a different process reading the shared log, and a transient event
// is never written to the log, so from there a turn making steady progress and a turn wedged on a
// dead socket look the same. This is the only copy anybody else can ask for.
func (a *App) noteDoing(sid session.SessionID, callID, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.mu.Lock()
	st := a.stateLocked(sid)
	st.doing, st.doingCall, st.doingProgress = text, callID, nil
	a.mu.Unlock()
}

// clearDoing drops the note once the call that was reporting it has returned.
//
// Only that call's. A later call's note arriving first is not something to undo — the note names
// what is happening NOW, and a finished call clearing a running one's would blank the line at the
// moment it started being true.
func (a *App) clearDoing(sid session.SessionID, callID string) {
	a.mu.Lock()
	if st, ok := a.stateIf(sid); ok && st.doingCall == callID {
		st.doing, st.doingCall, st.doingProgress, st.doingStages = "", "", nil, nil
	}
	a.mu.Unlock()
}

// Doing is what a long-running tool last said it was waiting on, or "" when nothing has said.
//
// Read across the daemon socket beside Waiting, and for the same reason: both are live facts that
// exist only in the memory of the process holding the run. Waiting says a turn has stopped and
// needs a person; this says it has not stopped and what it is on.
func (a *App) Doing(sid session.SessionID) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok || st.doing == "" {
		return "", false
	}
	return st.doing, true
}

// NoteSessionMoved writes into a conversation that the companion has left it for another.
//
// Into the OLD session, deliberately: it is a fact about that conversation, and what a reader of
// it needs is the reason its transcript stops. The new one needs no mark — what happened there is
// that work carried on, which is what every event in it already says.
//
// Persisted AND on the bus, which is the whole mechanism by which other screens find out: a
// console streaming this session and a terminal attached to it are both already reading it, and a
// viewer who opens it next week reads the same line from the log.
func (a *App) NoteSessionMoved(ctx context.Context, from, to session.SessionID) error {
	d, err := json.Marshal(event.SessionMovedData{To: to})
	if err != nil {
		return err
	}
	return a.appendFact(ctx, from, event.TypeSessionMoved,
		event.Actor{Kind: event.ActorUser, ID: "console"}, d)
}

// EnableBackgroundReconciliation is called only by the daemon that owns execution.
// Readers in another process must never declare the daemon's live jobs unknown.
func (a *App) EnableBackgroundReconciliation() { a.backgroundAuthority.Store(true) }

func (a *App) reconcileBackground(ctx context.Context, sid session.SessionID) {
	a.backgroundMu.Lock()
	defer a.backgroundMu.Unlock()
	events, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		return
	}
	pending := map[string]bool{}
	for _, e := range events {
		switch e.Type {
		case event.TypePartAppended:
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) == nil && d.Part.ToolResult != nil && d.Part.ToolResult.Background {
				pending[d.Part.ToolResult.CallID] = true
			}
		case event.TypeToolBackground:
			var d struct {
				CallID string `json:"callId"`
			}
			if json.Unmarshal(e.Data, &d) == nil {
				delete(pending, d.CallID)
			}
		}
	}
	for call := range pending {
		if _, owned := a.backgroundOwned[string(sid)+"/"+call]; owned {
			continue
		}
		data, _ := json.Marshal(map[string]any{"callId": call, "state": "unknown"})
		a.appendBestEffort(ctx, sid, event.TypeToolBackground, event.Actor{Kind: event.ActorSystem, ID: "background"}, data)
	}
}

// NotifySlotChanged publishes a transient slot.changed event so connected observers reload slots.
func (a *App) NotifySlotChanged(target, plugin string) {
	if a == nil || a.bus == nil {
		return
	}
	payload, _ := json.Marshal(event.SlotChangedData{Target: target, Plugin: plugin})
	// A slot belongs to the workspace, so every session being watched hears about it. Publish
	// without a session would reach subscribers of the empty id, which is nobody.
	a.bus.PublishAll(event.Event{
		Type:  event.TypeSlotChanged,
		Actor: event.Actor{Kind: event.ActorSystem},
		TS:    time.Now(),
		Data:  payload,
	})
}

// noteProgress is noteDoing with a measured count behind the words, and the same note on the bus.
// A screen draws the count as a bar; a screen that only reads words still has the sentence.
func (a *App) noteProgress(sid session.SessionID, actor event.Actor, callID, name, text string, p event.Progress) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	kept := p
	a.mu.Lock()
	st := a.stateLocked(sid)
	st.doing, st.doingCall, st.doingProgress = text, callID, &kept
	a.mu.Unlock()
	d, _ := json.Marshal(event.ToolProgressData{CallID: callID, Name: name, Text: text, Progress: &p})
	a.publishTransient(sid, event.TypeToolProgress, actor, d)
}

// DoingProgress is the measured count behind Doing, when the current note has one.
func (a *App) DoingProgress(sid session.SessionID) (event.Progress, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok || st.doing == "" || st.doingProgress == nil {
		return event.Progress{}, false
	}
	return *st.doingProgress, true
}

func (a *App) emitRetryProgress(sid session.SessionID, actor event.Actor, name, text, kind string, delay time.Duration, attempt int) {
	a.noteDoing(sid, "", text)
	d, _ := json.Marshal(event.ToolProgressData{Name: name, Text: text, RetryUntil: time.Now().Add(delay).UnixMilli(), RetryAttempt: attempt, RetryKind: kind})
	a.publishTransient(sid, event.TypeToolProgress, actor, d)
}

// emitToolStages is emitToolProgress with the steps of the call as the tool reports them. They are
// also kept beside the note, so a screen in another process — the web console, which never hears
// the bus — can ask for them; they go when the call returns (clearDoing).
func (a *App) emitToolStages(sid session.SessionID, actor event.Actor, callID, name, text string, stages []event.ProgressStage) {
	stages = append([]event.ProgressStage(nil), stages...)
	text = strings.TrimSpace(text)
	a.mu.Lock()
	st := a.stateLocked(sid)
	if text != "" {
		st.doing = text
	}
	if st.doing == "" {
		st.doing = name
	}
	st.doingCall, st.doingStages = callID, stages
	a.mu.Unlock()
	d, _ := json.Marshal(event.ToolProgressData{CallID: callID, Name: name, Text: text, Stages: stages})
	a.publishTransient(sid, event.TypeToolProgress, actor, d)
}

// DoingStages are the steps behind Doing, when the running call reported some.
func (a *App) DoingStages(sid session.SessionID) ([]event.ProgressStage, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok || len(st.doingStages) == 0 {
		return nil, false
	}
	return append([]event.ProgressStage(nil), st.doingStages...), true
}
