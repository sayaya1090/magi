package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Mid-turn interjection / steer machinery, split out of loop.go: routing a user
// message that arrives while a turn runs (applyRoute / noteInterjection), the
// the finish-boundary triage mini-turn (triageQueued /
// interjectTurn / execAsideTool) and late-steer
// enqueue at the finish boundary. Behavior unchanged; runLoop/finishTurn stay in loop.go.

// applyRoute computes the turnTask after routing a mid-turn interjection. "redirect"
// re-anchors on the interjection; "append" folds it into the current task; anything else
// ("queue"/"") leaves the task unchanged. changed reports whether the anchor moved (and
// thus whether the caller should absorb the interjection and reground).
func applyRoute(action, turnTask, interject string) (newTask string, changed bool) {
	switch action {
	case "redirect":
		return strings.TrimSpace(interject), true
	case "append":
		return strings.TrimSpace(turnTask + "\n\n" + interject), true
	default:
		return turnTask, false
	}
}

// isExplicitRedirectIntent reports whether a user interjection explicitly cancels,
// abandons, or switches away from prior work (e.g. "이전 작업 집어치우고 X만 해",
// "drop the previous task and just do X"). Conservative by design: normal additive
// constraints or technical terms mentioning "cancel"/"skip" return false so valid
// "append" routes are never misclassified.
func isExplicitRedirectIntent(text string) bool {
	s := strings.TrimSpace(text)
	if s == "" {
		return false
	}
	// Korean unmistakable abandonment idioms.
	for _, kw := range []string{
		"집어치우", "집어치워", "때려치우", "때려치워",
		"방향 바꿔", "방향을 바꿔", "방향 전환", "방향전환",
		"그건 됐고", "그거 됐고", "그건 말고", "그거 말고",
		"그건 취소", "그거 취소", "그건 그만", "그거 그만",
		"그건 버리", "그거 버리", "그건 버려", "그거 버려",
		"그건 잊고", "그거 잊고", "그건 무시", "그거 무시",
		"아까 건 취소", "아까 거 취소", "아까 건 말고", "아까 거 말고",
		"다 버리고", "다 취소하고", "다 잊고", "다 무시하고", "다 중단하고", "다 그만두고",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	// Korean prior-work referent paired with an abandonment/cancellation/switch verb.
	koPrior := []string{
		"이전 작업", "기존 작업", "앞의 작업", "앞선 작업", "원래 작업", "방금 작업", "하던 작업", "지금 작업", "그 작업",
		"이전 요청", "기존 요청", "앞의 요청", "앞선 요청", "원래 요청", "방금 요청", "그 요청",
		"이전 거", "이전 건", "앞에 거", "앞에 건", "기존 거", "기존 건", "원래 거", "원래 건", "하던 거", "하던 건",
		"이전에 시킨", "아까 시킨", "이전 큐", "대기열",
	}
	koAbandon := []string{
		"취소", "중단", "멈추", "멈춰", "그만", "버리", "버려", "무시", "잊어", "잊고",
		"폐기", "접고", "접어", "포기", "하지 말고", "말고", "안 해도", "필요 없",
		"신경 쓰지", "제쳐", "치우", "치워", "대신",
	}
	if containsAny(s, koPrior...) && containsAny(s, koAbandon...) {
		return true
	}
	if (strings.Contains(s, "그만두고") || strings.Contains(s, "그만 하고") || strings.Contains(s, "그만하고")) &&
		(strings.Contains(s, "만 해") || strings.Contains(s, "만해") || strings.Contains(s, "대신") || strings.Contains(s, "바꿔") || strings.Contains(s, "전환")) {
		return true
	}

	// English case-insensitive checks.
	low := strings.ToLower(s)
	for _, phrase := range []string{
		"never mind", "nevermind",
		"scratch that", "scrap that", "forget that", "forget about that",
		"drop that", "abort that", "abandon that", "ignore that", "disregard that",
		"cancel that", "belay that", "stop doing that", "don't do that", "do not do that",
		"change direction", "switch direction", "switch focus to",
	} {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	enPrior := []string{
		"previous task", "previous work", "previous request",
		"prior task", "prior work", "prior request",
		"old task", "old work", "old request",
		"original task", "original work", "original request",
		"current task", "current work", "current request",
		"earlier task", "earlier work", "earlier request",
		"queued task", "queued work", "queued request", "queued item",
		"what you were doing", "what you're doing", "what you are doing",
	}
	enAbandon := []string{
		"cancel", "drop", "abort", "abandon", "stop", "forget", "ignore",
		"disregard", "discard", "scrap", "scratch", "skip", "instead of",
		"switch away from", "set aside", "never mind", "nevermind",
	}
	return containsAny(low, enPrior...) && containsAny(low, enAbandon...)
}

// applyInterjectRoute absorbs a routed mid-turn interjection into the running turn and
// applies the reground the loop owns. It returns the (possibly re-anchored) turnTask and
// whether it changed. The reground COST differs by route, and that difference is the whole
// point of the fix:
//   - "redirect": the goal itself changed, so reground() — the stall accounting starts over.
//   - "append": the approved plan is FROZEN for the turn. The steer is injected as a
//     constraint on the in-progress work (injectSteerConstraint) and reground() resets
//     only the stall/council accounting — NO re-plan, NO re-audit, NO explorer re-dispatch.
//     The steer is still enforced at completion because turnTask now folds it in, so the
//     termination council judges against original+steer.
//   - "queue"/"" : nothing changed; the interjection stays queued to run as its own turn.
//
// msgID identifies the specific queued interjection being absorbed; it is consumed by id so
// re-draining the same signal is a no-op (idempotency) even when two interjections share text.
func (a *App) applyInterjectRoute(ctx context.Context, sid session.SessionID, route, turnTask, msgID, interject string, reground func()) (newTask string, changed bool) {
	// "answered" claims the reply already covers it. It does not re-anchor anything, and it does
	// NOT leave the queue here: a claim is not an answer, and dropping a user's request on an
	// assertion is the one outcome worth ruling out. Recording it stops the pending note (the
	// thing the user reads as "still queued") and hands the finish boundary a fact to check.
	if route == "answered" {
		a.markInterjectAnswered(sid, msgID, a.lastSeq(ctx, sid))
		// Say it out loud. The queue is in-memory app state; the transcript is the only thing the
		// display layer reads, so without this a bubble the model has just answered keeps its
		// "waiting" glyph and its pinned position for the rest of the turn.
		ad, _ := json.Marshal(event.InterjectionAnsweredData{MessageID: msgID})
		a.appendFact(ctx, sid, event.TypeInterjectionAnswered, event.Actor{Kind: event.ActorSystem, ID: "interject"}, ad)
		return turnTask, false
	}
	promoted := false
	if route == "append" && isExplicitRedirectIntent(interject) {
		route = "redirect"
		promoted = true
	}
	nt, changed := applyRoute(route, turnTask, interject)
	if !changed {
		return turnTask, false
	}
	if route == "redirect" {
		a.consumeRedirectByID(ctx, sid, msgID)
		a.injectRedirectNotice(ctx, sid, interject)
		if promoted {
			a.mu.Lock()
			a.stateLocked(sid).asideNoteOnce = "magi runtime note: the routed request explicitly cancels or replaces prior work, so magi promoted it from append to redirect — the previous task and any older queued requests are set aside. Focus only on the redirected request."
			a.mu.Unlock()
		}
		a.setLiveTurnTask(sid, nt)
		reground()
	} else {
		a.consumeInterjectByID(ctx, sid, msgID)
		a.injectSteerConstraint(ctx, sid, interject)
		a.setLiveTurnTask(sid, nt)
		reground()
	}
	return nt, true
}

// noteInterjection tells the agent a new user message arrived mid-turn. When
// deferred (not dispatching) it has been QUEUED to run after the current task, so the
// agent keeps focus instead of oscillating between the two (the live-observed thrash:
// plexus #7–#10) and may call route_interjection to redirect/append when confident.
// When dispatching (background subagents running, agent otherwise idle) the message is
// left visible and the agent is invited to answer it briefly without abandoning the task.
//
// The notice is EPHEMERAL: it is staged in session state and injected into the per-step
// volatile context (buildStepRequest), never persisted as a PromptSubmitted fact. A
// persisted notice outlived its interjection — every later turn (and a session reload)
// still carried a stale "queued" note with a copy of the prompt, so an already-resolved
// interjection could influence the next request. The queued-case note is keyed by the
// origin MessageID and vanishes the moment the interjection resolves; the dispatch-case
// nudge is one-shot (consumed by the next step's request).
func (a *App) noteInterjection(sid session.SessionID, turnTask, msgID, interject string) {
	reqLine := ""
	if h := shortReqID(msgID); h != "" {
		reqLine = "\n\nThis request's id is [req: " + h + "] — pass it as route_interjection request_id to route THIS one."
	}
	var text string
	{
		text = "magi runtime note (not user input): a new user request arrived while you are mid-task:\n" +
			clipSpec(interject, 800) + "\n\n" +
			"It has been QUEUED and will run as its own turn after you finish the current task:\n" +
			clipSpec(turnTask, 800) + "\n\n" +
			"Keep working on the current task; do not switch away from it. If — and only if — you are confident the new " +
			"request should change your direction NOW, or be folded into the current task, call route_interjection " +
			"(action \"redirect\" or \"append\") with a one-line reason:\n" +
			"- A request that sets aside, cancels, or switches away from the current work (\"drop that, just do X\") " +
			"is a redirect, never an append: redirect replaces the current task and drops older queued requests, " +
			"whereas an append keeps the set-aside work in what this turn is judged against.\n" +
			"- Use \"append\" only to add a constraint to the current task so both must be satisfied.\n" +
			"When unsure, do nothing and it stays queued.\n\n" +
			"If you simply ANSWER it in your reply — a question you can settle in a sentence, without changing what " +
			"you are doing — say so with route_interjection action \"answered\". Otherwise it stays queued and gets " +
			"handled a second time after this task, and the user keeps seeing it marked as waiting while you have " +
			"already replied."
	}
	text += reqLine
	a.mu.Lock()
	st := a.stateLocked(sid)
	if st.interjectNotes == nil {
		st.interjectNotes = map[string]string{}
	}
	st.interjectNotes[msgID] = text
	a.mu.Unlock()
}

// takeInterjectNotes assembles the interjection notices to append to THIS step's
// volatile context: every note whose queued interjection is still unresolved (pruning
// the rest — a note must not outlive its interjection), plus the one-shot dispatch
// nudge, which is consumed here. Empty when there is nothing pending.
func (a *App) takeInterjectNotes(sid session.SessionID) string {
	deferred := a.deferredInterjectIDs(sid)
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok {
		return ""
	}
	// An entry the agent marked "answered" is still queued (the claim is checked at the finish
	// boundary), but re-showing its note every step is the thing that reads as "I answered it and
	// it is still pending". Silence the note on the claim; the entry's fate is decided later.
	claimed := map[string]bool{}
	for _, p := range st.pendingInterject {
		if p.AnsweredAtSeq != 0 {
			claimed[p.MsgID] = true
		}
	}
	var parts []string
	if len(st.interjectNotes) > 0 {
		// Prune resolved notes; emit the live ones in a stable (msgID) order.
		ids := make([]string, 0, len(st.interjectNotes))
		for id := range st.interjectNotes {
			if deferred == nil || !deferred[id] || claimed[id] {
				delete(st.interjectNotes, id) // resolved (routed/drained/resurfaced/answered) → gone
				continue
			}
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			parts = append(parts, st.interjectNotes[id])
		}
	}
	if st.asideNoteOnce != "" {
		parts = append(parts, st.asideNoteOnce)
		st.asideNoteOnce = ""
	}
	return strings.Join(parts, "\n\n")
}

// maxAsideSteps caps the triage mini-loop so it always terminates: enough to
// ask_user and then route in the same handling, but bounded against a tool-call loop.
const maxAsideSteps = 4

// asideEffect captures what an idle-park aside handling actually did to the running work, so
// handleAside can both set its queue disposition AND persist a durable audit record — the raw
// tool call/result parts stay in the mini-loop (to keep the delegated task's log clean), so
// without this the effect (a route redirect/append, a cancel) would leave no trace at all.
type asideEffect struct {
	route    string // route_interjection action that fired (redirect/append/queue), "" if none
	reason   string // route reason as given by the model
	escalate bool   // the model routed → run the steer as its own top-level turn
	// held is what the mini-turn said, not yet written, when it ran with holdReplies and routed.
	// The caller writes it once the request it is about is back on the record (heldReply.write).
	held []heldReply
}

// heldReply is one visible reply the triage kept back instead of writing at once.
type heldReply struct {
	actor   event.Actor
	msgID   string
	replyTo string
	part    session.Part
}

// writeHeld puts held replies on the record, in the order they were said.
func (a *App) writeHeld(ctx context.Context, sid session.SessionID, held []heldReply) {
	for _, h := range held {
		a.appendReplyPart(ctx, sid, h.actor, h.msgID, h.replyTo, session.RoleAssistant, h.part)
	}
}

// queuedTriageSystem drives the finish-boundary triage of a dequeued steer (modeQueued). The
// previous task is done, so the model either answers a question/chitchat from the session's
// recent context, or routes (any action) to hand real work to a fresh, fully-tooled turn. Safe
// default is to route: a needless fresh turn is cheap, a dropped task is not.
const queuedTriageSystem = "A user message was queued while you were finishing the previous task, which is now " +
	"complete. Handle ONLY this message and decide:\n" +
	"- If it is a question, a greeting, or otherwise fully answerable from the conversation so far, ANSWER it now in " +
	"one or two sentences and end your turn with NO tool call.\n" +
	"- If it needs real work — editing files, running commands, investigating the codebase, or anything you cannot " +
	"answer from what you already know — call route_interjection (any action) with a one-line reason. Do NOT attempt " +
	"the work here; routing hands it to a fresh, fully-tooled turn.\n" +
	"When unsure, route it — a needless fresh turn is cheap, a dropped task is not."

// startTriageSystem drives the re-evaluation a new turn does over whatever is still queued.
//
// It differs from the finish-boundary triage in the one way that matters: a turn is STARTING, so
// "fold it into this one" is available and is usually the right answer for anything related. The
// previous turn's result is also in the transcript now, which is the other reason to look again —
// a message that could not be answered while the work was in flight often can be the moment it
// lands.
//
// Ambiguity resolves to keeping it queued: that costs one more look at this turn's finish boundary,
// where it becomes its own turn. Folding unrelated work into a task the user did not ask it of is
// the expensive mistake, so it is the one the wording steers away from.
const startTriageSystem = "A user message has been waiting since before the task you are about to start. That task's " +
	"prompt is below it. Handle ONLY the waiting message and decide:\n" +
	"- If it is a question, a greeting, or otherwise fully answerable from the conversation so far — including " +
	"anything the work you just finished now makes answerable — ANSWER it now in one or two sentences and end your " +
	"turn with NO tool call.\n" +
	"- If it explicitly cancels, abandons, or replaces the task about to start (e.g. dropping prior work to do only " +
	"something else), call route_interjection with action \"redirect\" and a one-line reason. NEVER use \"append\" " +
	"for a direction change or cancellation.\n" +
	"- If it belongs WITH the task about to start (it narrows it, adds a constraint, or asks for something that is " +
	"part of the same job), call route_interjection with action \"append\" and a one-line reason. It will be folded " +
	"into that task and carried out with it.\n" +
	"- If it is SEPARATE work, call route_interjection with action \"queue\". It stays waiting and runs as its own " +
	"turn after this one.\n" +
	"- If the task about to start sets aside, cancels or replaces earlier work (\"drop that, just do X\"), a message " +
	"waiting from before it does NOT belong with it: never append it, choose queue.\n" +
	"Do NOT do the work here. When unsure between append and queue, choose queue: a task the user did not ask for " +
	"is worse than one that waits a little longer."

// startTriageDisposition is what the re-evaluation decided for one waiting message.
type startTriageDisposition int

const (
	startAnswered   startTriageDisposition = iota // answered inline; it leaves the queue
	startFold                                     // fold it into the task about to start
	startRedirect                                 // replaces the task about to start and drops older queued work
	startKeepQueued                               // separate work; leave it waiting
)

// triageAtTurnStart re-decides ONE waiting message now that a turn is starting.
//
// Nothing looked at the queue here before. A message left waiting was masked out of the model's
// context (liveEvents drops deferred prompts) and got no note either — noteInterjection is only
// reached from detectInterjections, which runs from step 1 — so for the whole of the next turn it
// did not exist, and only that turn's finish boundary would look at it again.
func (a *App) triageAtTurnStart(ctx context.Context, agent AgentSpec, s session.Session, turnTask, msgID, waiting string) startTriageDisposition {
	sys := startTriageSystem
	if t := strings.TrimSpace(turnTask); t != "" {
		sys += "\n\nThe task about to start:\n" + clipSpec(t, 500)
	}
	if tail := a.recentTranscript(ctx, s.ID, 8, 2000); tail != "" {
		sys += "\n\nRecent conversation (for context — do not re-answer it):\n" + tail
	}
	replied, eff := a.interjectTurn(ctx, agent, s, 0, sys, waiting, msgID, false)
	switch {
	case eff.route == "redirect":
		return startRedirect
	case eff.route == "append":
		if isExplicitRedirectIntent(waiting) {
			return startRedirect
		}
		return startFold
	case eff.escalate:
		// Any other route ("queue"). It keeps waiting and this turn's finish boundary gives it a
		// turn of its own.
		return startKeepQueued
	case replied:
		return startAnswered
	default:
		return startKeepQueued // nothing usable: waiting is the outcome that loses nothing
	}
}

// triageQueued runs the shared interjection mini-turn on a steer dequeued at the finish
// boundary and reports whether it must ESCALATE to its own top-level turn. A question or
// chitchat is answered inline here (in the session's own recent context, no fresh-slate
// reset — so a follow-up like "how many files did you change?" keeps the task context) and
// returns false. Anything the model routes, or that produces nothing usable, returns true so
// the drain resurfaces it as a fresh turn. The safe default is escalate: no work is dropped.
//
// When it escalates, held is what the mini-turn said about it ("queued, taking it next"), NOT yet
// written: the request it is about is re-emitted by the drain, and a reply written first would sit
// above the request in every transcript — an answer to a question not yet asked. The drain writes
// held right after the re-emitted prompt (writeHeld). Reported from a live session exactly so.
func (a *App) triageQueued(ctx context.Context, agent AgentSpec, s session.Session, msgID, aside string) (escalate bool, held []heldReply) {
	sys := queuedTriageSystem
	if tail := a.recentTranscript(ctx, s.ID, 8, 2000); tail != "" {
		sys += "\n\nRecent conversation (for context — do not re-answer it):\n" + tail
	}
	replied, eff := a.interjectTurn(ctx, agent, s, 0, sys, aside, msgID, true)
	if eff.escalate {
		return true, eff.held // routed → run it as its own fully-tooled turn
	}
	if replied {
		return false, nil // answered inline from context — the drain consumes it (pops the queue)
	}
	return true, nil // nothing usable → run it as its own turn rather than risk dropping real work
}

// recentTranscript renders the last maxMsgs reconstructed messages of a session as compact
// "role: text" lines, byte-bounded by maxBytes, for use as read-only context in an isolated
// mini-turn (e.g. finish-boundary triage). Returns "" if the session cannot be read.
func (a *App) recentTranscript(ctx context.Context, sid session.SessionID, maxMsgs, maxBytes int) string {
	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		return ""
	}
	msgs := reconstruct(evs)
	if len(msgs) > maxMsgs {
		msgs = msgs[len(msgs)-maxMsgs:]
	}
	var b strings.Builder
	for _, m := range msgs {
		if txt := strings.TrimSpace(partsText(m.Parts)); txt != "" {
			fmt.Fprintf(&b, "%s: %s\n", m.Role, clipLine(txt, 400))
		}
	}
	return clipSpec(strings.TrimSpace(b.String()), maxBytes)
}

// interjectTurn runs the shared focused mini-turn for a user interjection: it offers only the
// signal/interaction tools (route_interjection/cancel_dispatch/ask_user), streams a reply,
// executes any tool calls against a minimal env (no execution tools, so it cannot do delegated
// work here), persists a durable effect trace, and returns whether it produced a text reply
// plus the accumulated effect. Queue disposition (consume vs escalate vs break-park) is the
// caller's, since it differs by mode. mode selects how route_interjection is wired: modeAside
// signals turnControl to re-anchor the parked turn; modeQueued marks escalate.
//
// holdReplies keeps every visible reply back until the mini-turn has decided. Without a route they
// are written as it ends, exactly as before; with one they go back to the caller in eff.held to be
// written after the request they are about. They are not streamed either: a live draft would put
// the reply on screen ahead of the request just the same.
func (a *App) interjectTurn(ctx context.Context, agent AgentSpec, s session.Session, depth int, sys, aside string, replyTo string, holdReplies bool) (replied bool, eff asideEffect) {
	var held []heldReply
	// Signal/interaction tools only — the model can reply or change course but cannot start
	// (or duplicate) delegated work here.
	var specs []port.ToolSpec
	for _, name := range []string{"route_interjection", "ask_user"} {
		if t, ok := a.tools.Get(name); ok {
			specs = append(specs, port.ToolSpec{Name: name, Description: t.Description(), Schema: t.Schema()})
		}
	}
	actor := event.Actor{Kind: event.ActorAgent, ID: orDefault(agent.Name, "default")}
	msgs := []session.Message{{Role: session.RoleUser, Parts: []session.Part{{Kind: session.PartText, Text: aside}}}}
	for step := 0; step < maxAsideSteps; step++ {
		req := port.ChatRequest{Model: s.Model.Model, System: sys, Messages: msgs, Tools: specs}
		stream, err := a.providerFor(agent).StreamChat(ctx, req)
		if err != nil {
			break
		}
		msgID := "m_" + newID()
		textPartID := "p_" + newID()
		// Drain the stream ourselves rather than via consumeStream: this isolated turn must not
		// overwrite the session's real context-size meter with its tiny request, nor append a
		// stray TypeError to the delegated task's log on a transient failure — on error we stop.
		var text strings.Builder
		var calls []session.ToolCall
		failed := false
		for ev := range stream {
			switch ev.Type {
			case port.ProviderText:
				text.WriteString(ev.Text)
				if !holdReplies {
					d, _ := json.Marshal(event.PartDeltaData{MessageID: msgID, Kind: session.PartText, Text: ev.Text})
					a.publishTransient(s.ID, event.TypePartDelta, actor, d)
				}
			case port.ProviderToolCall:
				if ev.ToolCall != nil {
					calls = append(calls, *ev.ToolCall)
				}
			case port.ProviderError:
				failed = true
			}
		}
		if failed {
			break
		}
		reply := strings.TrimSpace(text.String())
		// Persist visible text (a chitchat reply, or a brief ack before a route) so it streams
		// and stays in the transcript. Tool-call/result parts are kept only in this mini-loop's
		// local context — not persisted — to avoid polluting the delegated task's log; the tool
		// EFFECTS (turnControl route, cancel notices) reach the loop through their own channels.
		if reply != "" {
			// Tag the visible reply with the answered message's origin id (replyTo) so the TUI
			// can pull that question bubble down into a [question → answer] group — but ONLY for a
			// PURE inline answer with no side effect. If the interjection ROUTED, its visible text
			// is an ack for a real action woven into the main flow, not a standalone answer, and
			// grouping it would double-move the bubble against the resurface. The flag is sticky
			// across the mini-loop's steps, so a confirmation emitted in a later tool-call-free
			// step (calls==0) still reads the earlier route and stays untagged; len(calls)>0
			// covers the same-step ack, before execAsideTool sets it.
			rt := replyTo
			if len(calls) > 0 || eff.escalate {
				rt = ""
			}
			part := session.Part{ID: textPartID, Kind: session.PartText, Text: reply}
			if holdReplies {
				held = append(held, heldReply{actor: actor, msgID: msgID, replyTo: rt, part: part})
			} else {
				a.appendReplyPart(ctx, s.ID, actor, msgID, rt, session.RoleAssistant, part)
			}
			replied = true
		}
		if len(calls) == 0 {
			break // final turn: replied (or produced nothing) — done
		}
		asgParts := []session.Part{}
		if reply != "" {
			asgParts = append(asgParts, session.Part{ID: textPartID, Kind: session.PartText, Text: reply})
		}
		for i := range calls {
			c := calls[i]
			asgParts = append(asgParts, session.Part{Kind: session.PartToolCall, ToolCall: &c})
		}
		msgs = append(msgs, session.Message{Role: session.RoleAssistant, Parts: asgParts})
		for i := range calls {
			c := calls[i]
			res := a.execAsideTool(ctx, s, depth, &c, &eff)
			msgs = append(msgs, session.Message{Role: session.RoleTool, Parts: []session.Part{{Kind: session.PartToolResult, ToolResult: &res}}})
		}
	}
	if eff.escalate {
		// Routed: a reply must not tag the question (the route made it an ack, not an answer), and
		// it is written by the caller after the re-emitted request.
		for i := range held {
			held[i].replyTo = ""
		}
		eff.held = held
	} else {
		a.writeHeld(ctx, s.ID, held)
	}
	// A route leaves no trace here: the drain's resurfaced prompt is itself the record.
	return replied, eff
}

// execAsideTool executes one signal/interaction tool call from the triage mini-turn against a
// minimal ToolEnv (only route/ask_user wired; every execution tool is nil, so the model cannot
// do delegated work here). It records whether the steer routed, which is what triageQueued
// reads to choose between answering inline and escalating to a full turn.
func (a *App) execAsideTool(ctx context.Context, s session.Session, depth int, c *session.ToolCall, eff *asideEffect) session.ToolResult {
	env := port.ToolEnv{
		SessionID: s.ID,
		RouteInterjection: func(action, reason, requestID string) error {
			// The turn has already ended, so there is no running turn to re-anchor. Any route
			// action here simply means "this needs real work" — mark it so the drain runs the
			// steer as its own fresh, fully-tooled turn.
			eff.escalate = true
			eff.route = action
			if reason != "" {
				eff.reason = reason
			}
			return nil
		},
		AskUser: a.askUserFn(ctx, s, depth, c),
	}
	tool, ok := a.tools.Get(c.Name)
	if !ok {
		b, _ := json.Marshal("unknown tool: " + c.Name)
		return session.ToolResult{CallID: c.CallID, Content: b, IsError: true}
	}
	res, err := tool.Execute(ctx, c.Args, env)
	if err != nil {
		b, _ := json.Marshal(err.Error())
		return session.ToolResult{CallID: c.CallID, Content: b, IsError: true}
	}
	res.CallID = c.CallID
	return res
}

// ---- interjection / steer state accessors (moved from app.go) ----
// State-management layer for the mid-turn steer machinery above: turnControl signals,
// the pending-interjection queue, and the interjection-seen mask. All guard a.mu.
