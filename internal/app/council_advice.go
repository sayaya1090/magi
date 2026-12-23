package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// The council convened by itself at the finish boundary. That placement decided two things it had
// no way to get right: WHEN it was asked — at the one moment the agent had already made up its
// mind — and whether its answer would ever be read, which in a headless run it was not, because
// the advice was injected into a session that was ending in the same tick.
//
// As a tool it is asked when the agent wants it, and the answer returns where every other tool
// result does. What the members see is unchanged: the same record, one lens each.

// councilDoingCall is the call id the council's progress note is filed under.
//
// A council is not a tool call and has no id of its own, but the note is cleared BY id — a
// mechanism built so a finished call cannot blank a running call's line. A constant of its own
// keeps the council's note in that mechanism rather than beside it.
const councilDoingCall = "council"

// councilDoing is the line an outside reader gets while the council sits.
//
// The count only means something when the members answer separately. Sharing a backend makes the
// round ONE call, so no verdict exists until the whole reply is parsed and all three then arrive at
// once — and the line sat on "0 of 3 have answered" for the entire median 87 seconds, which is the
// exact wording this note was added to avoid. So the panel shape says what is true of it, and both
// shapes carry the elapsed time: what separates working from wedged, for a reader, is a number that
// moves.
func councilDoing(members, answered int, onePanel bool, elapsed time.Duration) string {
	since := ""
	if d := elapsed.Round(time.Second); d > 0 {
		since = " — " + d.String() + " so far"
	}
	switch {
	case answered >= members:
		return fmt.Sprintf("the council has answered (%d of %d) — reading the verdicts", answered, members)
	case onePanel:
		// No partial count to give: one reply carries all of them.
		return fmt.Sprintf("the council is reading — %d members, one reply%s", members, since)
	default:
		return fmt.Sprintf("waiting on the council: %d of %d have answered%s", answered, members, since)
	}
}

// A skill is ~10 KB (deck-design 9.9 KB measured 2026-09-05); a session reads two or three.
const (
	councilGuidancePerCap = 12000
	councilGuidanceCap    = 30000
)

// closingCall uses the explicit declaration contract, never the length of the report.
func closingCall(reportReady bool) string {
	if reportReady {
		return "The council accepts that the task is finished. Your final report stands; do not write it again. The turn ends without another model call."
	}
	return "The council accepts that the task is finished. Write your final answer for whoever asked, and stop."
}

// declarationGater is what a TurnObserver may also be: the plugin host's declaration gates
// (magi.register_declaration_gate), asked before a completion declaration convenes a council.
type declarationGater interface {
	GateDeclaration(ctx context.Context, sid string, steps func(context.Context) ([]port.ChildStep, error)) []string
}

// CouncilEnabled says a council judges completion declarations in this run — what a plugin
// with a door of its own (landing) reads to register a gate instead of a second door.
func (a *App) CouncilEnabled() bool { return a.cfg.Council != nil }

// councilAdvice runs one deliberation for the council tool and renders the members' readings. The
// question, when the agent supplies one, rides as the task the members weigh — otherwise they weigh
// the turn's own task. Errors come back as errors: an agent told "the council had nothing to add"
// when the backend actually failed would read silence as agreement.
//
// complete marks the call as the agent DECLARING the task finished, which is how a turn ends. The
// council reads the same record as a finish and either accepts — the loop is signalled and the turn
// is over — or hands back what is not done, and the agent keeps working. Ending was a passive event
// before this: the agent stopped calling tools and the turn simply stopped, with nothing asked and
// nothing shown. Now it is an act, and the act is answered.
func (a *App) councilAdviceWithQuestion(ctx context.Context, s session.Session, guardChanges []fileChange, epoch int, question string, complete bool, ask func(port.Question) (string, error), ready ...bool) (string, error) {
	if a.councilFor(s.ID) == nil {
		return "", fmt.Errorf("no council is configured for this run")
	}
	sid := s.ID
	// **Plugin gates first, council second.** A declaration a plugin door can refuse on its
	// own measurements (pages rendered, a title ⚠ still standing) never reaches the judges:
	// it costs nothing and it does not count as a rejected declaration.
	if complete {
		if g, ok := a.cfg.Observer.(declarationGater); ok && g != nil {
			if why := g.GateDeclaration(ctx, string(sid), func(c context.Context) ([]port.ChildStep, error) {
				return a.turnSteps(c, sid)
			}); len(why) > 0 {
				return "The declaration is refused before any council convenes — " + strings.Join(why, " · ") +
					" Do what it says, then declare again.", nil
			}
		}
	}
	councilActor := event.Actor{Kind: event.ActorSystem, ID: "council"}
	members, rule := a.councilParams()

	// Everything the council is about to judge comes out of this one read: the task, the tool
	// evidence for what the turn actually ran, the guidance it bound itself to, the anchor the
	// world-diff is measured from, the objections already made, and the turn's last words. Read
	// answers (nil, err) when the log cannot be read, and a discarded error made every one of
	// them empty — while the panel convened anyway.
	//
	// Measured: with the log unreadable, councilAdvice still returned "The council accepts that
	// the task is finished", on a request whose Task was the empty string. A verdict on a
	// completion claim, assembled out of a fact about the disk.
	//
	// The rule is already stated one file over, at the irreversible gate: a reader that cannot be
	// reached makes the gate decorative, so it says so rather than waving the work through. A
	// reader that can be reached but has nothing to read is the same gate, equally decorative.
	evs, rerr := a.store.Read(ctx, sid, 0)
	if rerr != nil {
		return "", fmt.Errorf("the council cannot judge this turn: its log could not be read: %w", rerr)
	}
	evs = filterDeferredEvents(a.taskEvents(sid, evs), abandonedPromptIDs(evs))
	task := lastUserPromptText(evs)
	// The task the loop is actually answering wins when it is known. A redirect interjection
	// re-anchors the goal and masks its own prompt from taskEvents, so lastUserPromptText above
	// falls back to the ABANDONED original — and the council then vetoes completion forever
	// (livelock, observed live). A pending same-step redirect wins over pre-drain turnTaskNow.
	if redir := strings.TrimSpace(a.pendingRedirectTask(sid)); redir != "" {
		task = redir
	} else if live := strings.TrimSpace(a.turnTaskNow(sid)); live != "" {
		task = live
	}
	if q := strings.TrimSpace(question); q != "" {
		// The agent's question leads, with the turn's task behind it: a member asked only the
		// narrow question cannot tell whether the answer serves the work.
		task = "The agent asks specifically: " + q + "\n\nThe task it is working on: " + task
	}

	prefix := councilPrefix(evs, a.councilHistoryCap(ctx, sid))
	hasPrefixHistory := strings.Contains(prefix, "\n## ")

	// The same evidence the finish gate assembled, in the same order. magi's own record first,
	// because it is the part nobody wrote: which commands ran, how they really ended, and which
	// of them it could not determine. When EvidencePrefix contains chronological turn history,
	// tool outputs and prior council objections are already preserved in that cached prefix;
	// duplicating them into actions bloats the un-cached prompt by 15-20 KB and doubles token
	// consumption. Deduplication keeps actions focused on fresh world state.
	actions := ""
	if !hasPrefixHistory || !councilDeduplicateEnabled() {
		actions = turnToolEvidence(evs, councilActionsCap)
	}
	if vm := verificationMap(task, evs); vm != "" {
		if strings.TrimSpace(actions) == "" {
			actions = vm
		} else {
			actions = vm + "\n\n" + actions
		}
	}
	guidance := ""
	if councilGuidanceEnabled() {
		guidance = guidanceRead(evs, councilGuidancePerCap, councilGuidanceCap)
	}
	if rec := a.stopRecord(ctx, sid); rec != "" {
		if strings.TrimSpace(actions) == "" {
			actions = rec
		} else {
			actions = rec + "\n\n" + actions
		}
	}
	// A fresh read of the world, taken now — not a replay of the record. This is the part that can
	// contradict both the agent's claim and magi's own log: a file the record says was written and
	// is not there, a file nothing in the record wrote, a server still running, a build that exited
	// nonzero after the last tool call.
	if snap := a.worldDiffFor(sid, s.Workdir, lastUserPromptTS(evs)); snap != "" {
		if strings.TrimSpace(actions) == "" {
			actions = snap
		} else {
			actions = snap + "\n\n" + actions
		}
	}
	if pre := preexistingDirtBanner(a.preexistingDirtOf(sid)); pre != "" {
		if strings.TrimSpace(actions) == "" {
			actions = pre
		} else {
			actions = pre + "\n\n" + actions
		}
	}
	a.mu.Lock()
	base := a.stateLocked(sid).worldBase
	a.mu.Unlock()
	if made := createdInputsBanner(namedFilesCreatedThisTurn(task, s.Workdir, base)); made != "" {
		if strings.TrimSpace(actions) == "" {
			actions = made
		} else {
			actions = made + "\n\n" + actions
		}
	}
	if jobs := a.liveJobsNow(a.jobsStartedBy(ctx, sid)); jobs != "" {
		if strings.TrimSpace(actions) == "" {
			actions = jobs
		} else {
			actions = jobs + "\n\n" + actions
		}
	}
	if gone := missingFromWorld(s.Workdir, a.observe(ctx, sid).changed); len(gone) > 0 {
		note := "── RECORDED AS WRITTEN, NOT ON DISK NOW ──\n" + strings.Join(clipEach(gone, 8), ", ")
		if strings.TrimSpace(actions) == "" {
			actions = note
		} else {
			actions = note + "\n\n" + actions
		}
	}
	// First of all: what this council already said and did not accept. It reached the members only
	// through turnToolEvidence before, which keeps the most recent results and drops the rest — so
	// an objection aged out of the council's own evidence after a handful of tool calls, and the
	// round that finally accepted had no way to know it had ever been raised. These are facts magi
	// recorded; handing them back costs nothing and is the difference between judging the work and
	// judging the last few minutes of it.
	if prior := priorCouncilObjections(evs, priorObjectionsCap, councilActionCap); prior != "" && (!hasPrefixHistory || !councilDeduplicateEnabled()) {
		if strings.TrimSpace(actions) == "" {
			actions = prior
		} else {
			actions = prior + "\n\n" + actions
		}
	}
	// Whether anyone can answer. This is a fact about the RUN — cfg.Interactive is true only when
	// a human is attached and can respond — and the members were deciding without it.
	//
	// Measured, fix-git: the agent stopped mid-merge on a content conflict and asked the council
	// whether waiting for the user's wording choice was right. All three answered done, at 0.85 to
	// 0.9 confidence, and they were right about the only thing they were shown: pausing for a
	// subjective decision IS correct when someone will make it. Nobody was attached. The turn ended
	// three minutes in with the merge open, and it is the one genuine wrong answer in that arm.
	//
	// Stated, not argued: "waiting produces nothing here" is the fact, and what to do about it is
	// the members' call. Not gated on the question — an agent can just as well declare itself
	// finished "pending the user's answer", and that claim needs the same fact behind it.
	if !a.cfg.Interactive {
		warn := "── NOBODY CAN ANSWER A QUESTION IN THIS RUN ──\n" +
			"No human is attached to this session. A question put to the user is never read and never " +
			"answered, and anything left waiting on one is still waiting when the turn ends."
		if strings.TrimSpace(actions) == "" {
			actions = warn
		} else {
			actions = warn + "\n\n" + actions
		}
	}
	plan := ""
	if td := a.Todos(sid); len(td) > 0 {
		plan = formatTodos(td)
	}
	changes := truncateForCouncil(buildCouncilChanges(guardChanges), councilDiffCap)
	lastText := currentTurnAssistantText(evs)
	reportReady := complete && len(ready) > 0 && ready[0]
	if reportReady && strings.TrimSpace(lastText) == "" {
		reportReady = false // no report exists yet: generate the answer once after acceptance
	}
	if complete && (stoppedBySafetyClassifier(lastText) || currentTurnSafetyStopped(evs)) {
		reason := "the model backend's safety classifier stopped the response"
		a.signalTurnControl(sid, func(tc *turnControl) {
			tc.finish = true
			tc.unverifiedReason = reason
			tc.reportReady = reportReady
		})
		return "The turn was stopped by the model backend's safety classifier, so the council was not convened. " +
			"Your turn ends here; report plainly what could not be produced and stop." +
			notesTail(a.turnNotesBlock(sid)), nil
	}

	// A re-declaration with nothing changed is not worth an endless fresh fan-out. When the agent
	// declares complete again with a byte-identical report and the same edits — it did no work,
	// just re-asked — the members are polled again (a median ~87s and three model calls each) to
	// reach the same "no" on the same evidence. Observed live: nine councils on one unchanged
	// sentence. The FIRST repeat still runs, because the members now see their own prior objection
	// fed back and may hold or refine it; from the second identical rejection on, the answer will
	// not move, so it is short-circuited. Only for a completion declaration; a question always runs.
	// …and only when the turn has done NOTHING since. `changes` alone cannot carry that: it is
	// clipped to councilDiffCap for the members to read, and buildCouncilChanges lays the files
	// out in first-seen order, so edits to a file sitting past the clip leave the string
	// byte-identical. A turn that spent a minute editing was then told "no new edits, no new
	// result" — the one sentence the record must never say wrongly, since it tells the agent its
	// work did not happen. epoch is the guard's mutation count and is already an argument here:
	// noteCouncilRejection, twelve lines down, reads it for this exact question.
	if complete && identicalRejections(evs, lastText, changes, epoch) >= 2 {
		dd, _ := json.Marshal(event.CouncilDecidedData{
			Round: 1, Decision: string(council.Continue),
			Note: "the agent declared finished again without changing anything since the last councils said no",
		})
		a.appendFact(ctx, sid, event.TypeCouncilDecided, councilActor, dd)
		// A byte-identical re-declaration is the purest no-progress rejection there is, so it
		// counts toward the cap like any other — without this, an agent pinned here could still
		// loop to the step backstop.
		if landed, msg := a.noteCouncilRejection(sid, epoch, ""); landed {
			return msg + notesTail(a.turnNotesBlock(sid)), nil
		}
		return "The council has already read this exact report twice and did not accept it, and nothing " +
			"has changed since — no new edits, no new result. Do the work the last feedback asked for, or " +
			"state a genuinely different result, then declare completion again. Re-declaring the same thing " +
			"will not change the answer." + notesTail(a.turnNotesBlock(sid)), nil
	}

	labels := make([]string, len(members))
	for i, m := range members {
		labels[i] = m.Name
	}
	cd, _ := json.Marshal(event.CouncilConvenedData{
		Round: 1, Members: labels, Rule: string(rule), Task: task, Plan: plan,
		Report: lastText, Actions: clipEvidenceForRecord(actions, councilDiffCap),
		Changes: changes, NoChanges: strings.TrimSpace(changes) == "",
		// The discriminator the clipped Changes cannot be: see CouncilConvenedData.Epoch.
		Epoch: epoch,
	})
	a.appendFact(ctx, sid, event.TypeCouncilConvened, councilActor, cd)
	for _, m := range members {
		ld, _ := json.Marshal(event.CouncilDeliberatingData{Round: 1, Member: m.Name, State: "asking"})
		a.publishTransient(sid, event.TypeCouncilDeliberating, councilActor, ld)
	}
	// And where a reader outside this process can be told.
	//
	// The two events above are transient: they reach the terminal drawing this daemon and nobody
	// else. A council takes a median 87 seconds — the longest single thing a turn does — and from
	// an attached window or a console it was 87 seconds of a turn that had simply stopped saying
	// anything. This is the same field a long-running tool writes, which is the field both of
	// those surfaces already read.
	a.noteDoing(sid, councilDoingCall, councilDoing(len(members), 0, council.OnePanel(members), 0))
	defer a.clearDoing(sid, councilDoingCall)

	// Atomic because the members are polled CONCURRENTLY and this callback runs on whichever
	// goroutine answers — a plain counter here is a data race, and the race detector runs in CI.
	var answered atomic.Int64
	onePanel := council.OnePanel(members)
	started := time.Now()
	// The elapsed half has to be pushed, because nothing else here is going to speak for a minute
	// and a half: the note is a stored value a console polls, so a line written once at the start
	// is a line that stops moving the moment somebody starts wondering whether it has.
	tick := time.NewTicker(5 * time.Second)
	stopTick := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopTick:
				return
			case <-tick.C:
				a.noteDoing(sid, councilDoingCall,
					councilDoing(len(members), int(answered.Load()), onePanel, time.Since(started)))
			}
		}
	}()
	req := port.DeliberationRequest{Reader: a.councilReader(s, evs),
		Round: 1, Task: task, Plan: plan, Report: lastText, Actions: text.HeadTail(actions, councilDiffCap*3), Changes: changes,
		EvidencePrefix: prefix,
		Guidance:       guidance,
		Declared:       complete,
		NoChanges:      strings.TrimSpace(changes) == "",
		Members:        members,
		Rule:           rule,
		DefaultModel:   s.Model.Model,
		Debate:         councilDebateEnabled(),
		Keep:           councilKeepEnabled(),
		SuiteWalk:      councilSuiteWalkEnabled(),
		// Show each member the moment it answers. The members are polled concurrently and the
		// slowest sets the wall clock — a median 87s across the recorded runs, all of it with
		// nothing on screen. The transcript was already built for this: its verdict handler
		// appends into the open round's block and drops that block's render cache precisely so
		// members "streaming in back-to-back" all appear. It was a consumer built for a stream
		// and fed a batch.
		//
		// TRANSIENT, so the record does not change shape: the facts are still written once,
		// below, from the returned Deliberation — which is the post-rebuttal set, and the only
		// one that should be replayable. A live preview that a later round revises is a display
		// concern, and the surfaces that read the log keep counting three verdicts per council.
		OnVerdict: func(v council.Verdict) {
			// Counted as they land, so the line moves: "3 of 3 answered" for a minute and a half
			// is indistinguishable from a line that got stuck.
			a.noteDoing(sid, councilDoingCall,
				councilDoing(len(members), int(answered.Add(1)), onePanel, time.Since(started)))
			vd, _ := json.Marshal(event.CouncilVerdictData{
				Round: 1, Member: v.Member, Lens: v.Lens, Decision: string(v.Decision),
				Rationale: v.Rationale, Feedback: v.Feedback,
				Keep: v.Keep, Cite: v.Cite, NeedsPerson: v.NeedsPerson, Silent: v.Silent, Thought: v.Thought,
			})
			a.publishTransient(sid, event.TypeCouncilVerdict, councilActor, vd)
		},
	}
	w := a.turnPreparation(sid)
	if w != nil && w.batch != nil {
		w.stop()
	} else {
		w.awaitPrefix(ctx, prefix)
	}
	delib, err := a.councilFor(s.ID).Deliberate(ctx, req)
	// A round nobody voted in is asked once more, with the same request, before the agent hears of
	// it. Three silent members is a panel that did not answer, not a reading of the work: observed
	// twice in a row on a declaration whose evidence was complete (CASE-151 was filed from one).
	// The retry is counted apart from councilUnjudged, which still counts what reaches the agent,
	// so the landing cap and its message are exactly what they were when the retry is silent too.
	// A refusal no retry can clear (unrecoverableCause) is not asked again: the second ask fails the
	// same way and only delays the landing (#253).
	if err == nil && complete && unjudged(delib) && !unrecoverableCause(unjudgedCause(delib)) {
		a.mu.Lock()
		a.stateLocked(sid).councilUnjudgedRetries++
		a.mu.Unlock()
		answered.Store(0)
		delib, err = a.councilFor(s.ID).Deliberate(ctx, req)
	}
	tick.Stop()
	close(stopTick)
	if err != nil {
		return "", fmt.Errorf("the council could not be reached: %w", err)
	}
	a.emitCouncilVerdicts(ctx, sid, councilActor, 1, delib.Verdicts)
	if !complete {
		return renderCouncilAdvice(delib,
			"The council read your work. This is their reading, not a decision — weigh it and judge for yourself."), nil
	}

	accepted := delib.Decision == council.Done
	// The tally rides the FACT even though it is deliberately kept out of what the agent reads:
	// three surfaces render it (the headless transcript, the TUI verdict line, the loop map) and
	// with it left zero they all printed "0 done / 0 continue" under a decision that had three
	// votes behind it — observed live on a run whose three members all voted done.
	recordedDecision := delib.Decision
	feedback := delib.Feedback
	note := map[bool]string{
		true:  "the agent declared the task finished and the council accepts — the turn ends",
		false: "the agent declared the task finished; the council does not accept it yet",
	}[accepted]
	dd, _ := json.Marshal(event.CouncilDecidedData{
		Round: 1, Decision: string(recordedDecision), Tally: delib.Breakdown, Feedback: feedback,
		ClosingDecision: string(delib.CloseDecision), ClosingReason: delib.Close,
		// The rebuttal round rides the fact for the same reason the tally does: the verdicts
		// recorded here are the ones members held AFTER debating, so without this the round
		// leaves no trace and "did arguing change the outcome" cannot be asked of a run.
		Debate: delib.Debate,
		Note:   note,
	})
	a.appendFact(ctx, sid, event.TypeCouncilDecided, councilActor, dd)
	if accepted {
		a.resetCouncilRejections(sid)
		// The loop reads this at its next step and ends the turn. Signalled rather than returned
		// because the tool result must still reach the transcript: the agent's last word should be
		// its own, not a truncated call.
		// The acceptance clears the reason as it sets the finish: a cap's words are about the
		// declaration this supersedes. Cleared HERE, at the producer, because three drains read
		// this struct (applyToolControl at the head of every step, finishDeclared,
		// takeTurnControl) and a fix in one of them is dead code the moment another drains
		// first — which is what happened to the first attempt.
		a.signalTurnControl(sid, func(tc *turnControl) { tc.finish, tc.unverifiedReason, tc.reportReady = true, "", reportReady })
		return closingCall(reportReady) + notesTail(a.turnNotesBlock(sid)) + "\n\n" +
			renderCouncilAdvice(delib, "What the members said:"), nil
	}
	if unjudged(delib) {
		return a.noteUnjudged(sid, delib) + notesTail(a.turnNotesBlock(sid)), nil
	}
	a.mu.Lock()
	a.stateLocked(sid).councilUnjudged = 0
	a.stateLocked(sid).councilUnjudgedCause = ""
	a.mu.Unlock()
	if need := a.onlyThePersonCan(delib); need != "" {
		repeat := a.askedAgainUnchanged(sid, epoch)
		if ask != nil && !repeat {
			answer, err := ask(port.Question{Text: need, Index: 1, Total: 1})
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err == nil && strings.TrimSpace(answer) != "" {
				if landed, msg := a.noteCouncilRejection(sid, epoch, need); landed {
					return msg + "\nOperator reply:\n" + answer, nil
				}
				return "The council asked the operator:\n" + need + "\nOperator reply:\n" + answer +
					"\nApply this reply to the outstanding requirement. Reuse checks already supported by current evidence.", nil
			}
		}
		reason := "the council found that what is left can only come from the person: " + need
		if repeat {
			reason += " (asked already, and nothing in the workspace changed since: the reply did not move the work)"
		}
		a.signalTurnControl(sid, func(tc *turnControl) {
			tc.finish = true
			tc.unverifiedReason = reason
		})
		return "The council finds the rest of this task cannot be done without the person — what is missing " +
			"is not something more work can produce:\n" + need + "\n\nYour turn ends here. Write your final " +
			"answer as a question to them: say briefly what you did and what you found, then ask for exactly " +
			"what is needed. Do not declare again, and do not make anything up in its place." +
			notesTail(a.turnNotesBlock(sid)) + "\n\n" +
			renderCouncilAdvice(delib, "What the members said, for the record:"), nil
	}
	if landed, msg := a.noteCouncilRejection(sid, epoch, feedback); landed {
		return msg + notesTail(a.turnNotesBlock(sid)) + "\n\n" +
			renderCouncilAdvice(delib, "What the members said, for the record:"), nil
	}
	work := remainingCouncilWork(delib)
	if work == "" {
		reason := "the council did not accept completion or identify an outstanding requirement"
		a.signalTurnControl(sid, func(tc *turnControl) { tc.finish, tc.unverifiedReason = true, reason })
		return "The council did not identify a check to perform. Report the existing evidence and the unverified outcome.", nil
	}
	if keep := strings.TrimSpace(delib.Keep); keep != "" {
		work += "\n\nWhat the members suggest keeping:\n" + keep
	}
	// "Address what follows" alone reads as "make the objection go away by any means". Measured live
	// (2026-09-27): asked only to count a file's rows, an agent that honestly could not find it was
	// turned away twice and then overwrote the real file with invented rows so there was something
	// to count. The cap's landing message already says an honest failure is a correct outcome; the
	// rejection that comes before it has to say so too, or the agent meets that sentence only after
	// the damage is done.
	return "The council does NOT accept this as finished yet. Address only the outstanding requirements below. Reuse existing evidence unless the relevant work changed. Declare " +
		"completion again when you believe it is done. If what they ask for cannot be done with what " +
		"the workspace actually holds, say so plainly instead — an honest account of what could not " +
		"be done is a correct outcome. Never invent data, or create or overwrite a file the task did " +
		"not ask for, to satisfy an objection." + councilContestAffordance + notesTail(a.turnNotesBlock(sid)) + "\n\n" +
		work, nil
}

// The full verdicts stay in the event log. Only outstanding objections are work for the agent.
func remainingCouncilWork(d council.Deliberation) string {
	var lines []string
	seen := make(map[string]bool)
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			lines = append(lines, s)
			seen[s] = true
		}
	}
	if d.CloseDecision != council.Done {
		add(d.Close)
	}
	for _, v := range d.Verdicts {
		if v.Decision == council.Continue && !v.Silent {
			if strings.TrimSpace(v.Feedback) != "" {
				add(v.Feedback)
			} else {
				add(v.Rationale)
			}
		}
	}
	if len(lines) == 0 {
		add(d.Feedback)
	}
	return strings.Join(lines, "\n")
}

// councilContestAffordance tells the agent how to answer a demand it can show is wrong.
//
// The members have a rule for a `CONTEST:` line — judge the evidence it cites and, if it holds, drop
// that one point (internal/adapter/council/llm/council.go) — and SPEC R9b promises the agent the
// affordance. The agent side was lost when the council became a tool (e4acdd23): the rule stayed,
// the only place that told the agent the line exists went, and a demand the record already refutes
// was answered by doing whatever made it go away. Measured live (2026-09-27): "add invoices.csv to
// the project" was answered with a file of invented rows.
//
// A contest removes ONE point and never declares done; one with no tool output behind it is ignored.
const councilContestAffordance = "\n\nIf a specific demand is already met by evidence you have shown, or cannot " +
	"be met exactly as stated here (what it needs is not in this workspace or environment), do not churn on it " +
	"— put a line in your answer:\n" +
	"  CONTEST: <the exact demand> — <the tool output that shows it is met, or that it cannot be met here>\n" +
	"The council re-judges that evidence next round and, if it holds, drops that one point. It does not finish " +
	"the task, and a CONTEST with no real tool output behind it is ignored."

// unjudged reports a round in which members were asked and none of them voted. It reads the verdicts
// rather than the breakdown: the verdicts are what was said, and a deliberation assembled without a
// tally (an adapter that decided on its own) must not read as a round nobody answered. With no
// verdicts at all there is nothing to say either way, and the ordinary path stands.
func unjudged(d council.Deliberation) bool {
	if len(d.Verdicts) == 0 {
		return false
	}
	for _, v := range d.Verdicts {
		if !v.Silent && (v.Decision == council.Done || v.Decision == council.Continue) {
			return false
		}
	}
	return true
}

// councilUnjudgedCap is how many declarations in a row may go unjudged before the turn lands.
const councilUnjudgedCap = 3

// noteUnjudged answers a declaration the council could not judge: no member returned a vote.
//
// The decision is Continue by the council's own invariant — a turn never ends without an affirmative
// verdict — and that stays. What the agent was TOLD did not: "the council does NOT accept this ...
// address what follows", followed by nothing, because nothing had been said. Measured live
// (2026-09-27, a local 80B model as the whole panel): two rounds in which one member returned no
// decision and two returned nothing, each delivered as a rejection, each counted toward the cap that
// then lands the turn as "the council rejected N declarations". The truthful message is that the work
// was not judged; and the valve is kept, counted apart, so a council that cannot answer does not hold
// a turn open forever.
func (a *App) noteUnjudged(sid session.SessionID, d council.Deliberation) string {
	cause := unjudgedCause(d)
	a.mu.Lock()
	st := a.stateLocked(sid)
	st.councilUnjudged++
	n := st.councilUnjudged
	repeated := cause != "" && n > 1 && cause == st.councilUnjudgedCause
	st.councilUnjudgedCause = cause
	a.mu.Unlock()
	silent := d.Breakdown.Silent
	if land, why := unjudgedLands(n, cause, repeated); land {
		said := silentSaid(d)
		reason := fmt.Sprintf("the council could not judge %d declarations in a row (no member returned a vote: %s) "+
			"and the turn was landed UNVERIFIED as it stood", n, why)
		if said != "" {
			reason += "; the member backends said: " + said
		}
		a.signalTurnControl(sid, func(tc *turnControl) {
			tc.finish = true
			tc.unverifiedReason = reason
		})
		msg := fmt.Sprintf("The council could not judge this declaration — %d in a row with no vote from any "+
			"member, and %s. magi is landing the turn here, recorded as UNVERIFIED: nobody found anything wrong with the "+
			"work, and nobody confirmed it. Write your final answer now, stating plainly what was done and that "+
			"it was not verified.", n, why)
		if said != "" {
			msg += " What the member backends said, for your account: " + said
		}
		return msg
	}
	return fmt.Sprintf("The council could not judge this declaration: no member returned a vote (%d gave no answer "+
		"at all). This is NOT a rejection — nothing was found wrong with the work — but a turn cannot end on no "+
		"verdict. Do not change the work on this account; declare completion again.", silent)
}

// unjudgedLands is the rule a silent council ends the turn by, the same rule as the rest of the
// council landings (#253): when the evidence says the agent has no means left, or the same block
// comes back with nothing changed, do not ask again. Three shapes of it, in order:
//   - the member backends refused in a way the turn cannot fix (unrecoverableCause): first time;
//   - the same recorded cause twice in a row, whatever it is. The list is examples, and a cause
//     nobody listed is caught here on its second showing;
//   - councilUnjudgedCap declarations in a row with no cause recorded at all.
func unjudgedLands(n int, cause string, repeated bool) (bool, string) {
	switch {
	case unrecoverableCause(cause):
		return true, "their backend refused in a way no retry in this turn can fix"
	case repeated:
		return true, "the same failure came back unchanged"
	case n >= councilUnjudgedCap:
		return true, "the cap on unjudged declarations in a row was reached"
	}
	return false, ""
}

// unrecoverableMarks are examples of backend refusals that no retry inside the turn clears: the
// person has to log in, renew a key or wait out a quota. Not a closed list: a refusal missing
// from it lands on its second unchanged showing instead (unjudgedLands).
var unrecoverableMarks = []string{
	"not logged in", "/login", "log in again", "unauthorized", "unauthenticated", "authentication",
	"api key", "credential", "forbidden", "token expired", "session expired", "usage limit",
	"hit your", "quota", "billing",
}

// unrecoverableCause reports whether a normalized cause (unjudgedCause) names a refusal no retry
// inside the turn can clear.
func unrecoverableCause(cause string) bool {
	for _, m := range unrecoverableMarks {
		if strings.Contains(cause, m) {
			return true
		}
	}
	return false
}

// unjudgedCause is the silent members reasons, normalized so that two rounds failing for the same
// reason compare equal: lower case, each run of digits as one #, so a request id or a reset time
// does not make the same refusal look new. Empty when no silent member said anything.
func unjudgedCause(d council.Deliberation) string {
	var parts []string
	seen := map[string]bool{}
	for _, v := range d.Verdicts {
		if !v.Silent {
			continue
		}
		if k := normalizeCause(v.Rationale); k != "" && !seen[k] {
			seen[k] = true
			parts = append(parts, k)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " | ")
}

func normalizeCause(s string) string {
	var b strings.Builder
	inDigits := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsDigit(r) {
			if !inDigits {
				b.WriteString("#")
			}
			inDigits = true
			continue
		}
		inDigits = false
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// silentSaid is what the silent members backends said, once each, cut to a line a person reads.
func silentSaid(d council.Deliberation) string {
	var parts []string
	seen := map[string]bool{}
	for _, v := range d.Verdicts {
		r := strings.TrimSpace(v.Rationale)
		if !v.Silent || r == "" || seen[normalizeCause(r)] {
			continue
		}
		seen[normalizeCause(r)] = true
		parts = append(parts, r)
	}
	s := strings.Join(parts, " | ")
	if rs := []rune(s); len(rs) > 400 {
		s = string(rs[:400]) + "…"
	}
	return s
}

// askedAgainUnchanged records that the council is about to put a question to the person at this
// workspace epoch, and reports whether it already did with nothing changed since. The test is the
// workspace, not the wording: a reply that was not an answer leaves the workspace where it was,
// and the council asks again in other words. Observed (#253): with nobody to put the question to,
// NERV answers with a fixed line asking the agent to write the question up as text
// (nerv internal/adapter/delegate/resident_magi.go, the live-question handler), and magi handed
// that back as the reply three times. A second ask cannot get a different result, so the turn
// lands with the question instead.
func (a *App) askedAgainUnchanged(sid session.SessionID, epoch int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	again := st.councilAsked && st.councilAskedEpoch == epoch
	st.councilAsked, st.councilAskedEpoch = true, epoch
	return again
}

// onlyThePersonCan returns what the council says only the person can supply, when no voice asking
// to continue names work the agent can still do AND a person can be asked in this run. Empty
// otherwise.
//
// The voices are the members that voted continue and the closing call when it said continue. A
// majority was the wrong measure: two done and one continue that names only the person left
// nothing for the agent, yet the turn was turned back as if there were (#253). One continue that
// names agent work, from anyone, keeps the ordinary rejection.
//
// A rejection is a message to the agent, and when the gap is a file the workspace does not have or a
// decision that belongs to somebody else, the agent cannot act on it: measured live (2026-09-27),
// members wrote "please provide the file" three rounds running — words addressed to the person,
// delivered to the agent — until the cap landed the turn. When somebody can answer, asking them IS
// the next step, and it ends the turn now instead of after the cap.
//
// Only when a person can be asked: the `ask_user` tool is registered for exactly those runs (a TUI,
// or a daemon a window attaches to), and withdrawn from a -p run nobody can reach. There the old
// path stands — the rejection, then the cap's honest landing.
func (a *App) onlyThePersonCan(d council.Deliberation) string {
	if _, ok := a.tools.Get("ask_user"); !ok {
		return ""
	}
	needs := personOnlyNeeds(d)
	if len(needs) == 0 {
		return ""
	}
	var questions []string
	seen := make(map[string]bool)
	for _, q := range needs {
		if !seen[q] {
			questions = append(questions, q)
			seen[q] = true
		}
	}
	return strings.Join(questions, "\n")
}

// personOnlyNeeds is the rule behind onlyThePersonCan, apart from whether anyone can be asked: the
// needs_person of every continue voice, or nil when there is no continue voice or any of them
// leaves needs_person empty (it is pointing at work the agent can still do).
func personOnlyNeeds(d council.Deliberation) []string {
	var needs []string
	continues := 0
	agentWork := false
	note := func(need string) {
		continues++
		if n := strings.TrimSpace(need); n != "" {
			needs = append(needs, n)
		} else {
			agentWork = true
		}
	}
	for _, v := range d.Verdicts {
		if v.Silent || v.Decision != council.Continue {
			continue
		}
		note(v.NeedsPerson)
	}
	if d.CloseDecision == council.Continue {
		note(d.CloseNeedsPerson)
	}
	if continues == 0 || agentWork {
		return nil
	}
	return needs
}

// The rejection cap: how many times one turn's completion declarations may be turned away before
// magi lands the turn UNVERIFIED as it stands.
//
// The consensus gate exists to stop a false "done"; unbounded, it also stopped a TRUE "I could
// not". Measured live, twice in one wave: a task made impossible by the run's own permission mode
// was declared honestly, rejected 0/3, re-declared, rejected — eighteen consecutive rounds over
// forty-six minutes, with the retries the feedback provoked in between, until an external kill.
// The manual promises that an honest failure is a correct outcome; a gate that can only say
// "continue" makes that promise unkeepable whenever the environment withholds the means. The old
// finish-boundary gate had exactly this valve (CouncilMaxRounds → an UNVERIFIED landing, noted);
// the tool-form council lost it.
//
// Two thresholds, because rejection during honest iteration is the gate WORKING: a turn whose
// declarations are separated by real file mutations gets the longer rope, and only a stretch of
// rejections with nothing changing between them — the livelock shape — trips the short one. The
// landing is not an acceptance: the turn ends UNVERIFIED with the reason on the record, the same
// honest shape an undeclared turn gets, and the work stands.
const (
	councilRejectCapStuck = 3 // consecutive rejections with NO mutation between them
	councilRejectCapTotal = 8 // rejections in one turn, mutations or not — the absolute valve
)

// noteCouncilRejection counts one rejected declaration and reports whether the cap landed the
// turn, with the message the agent reads in place of "declare again".
func (a *App) noteCouncilRejection(sid session.SessionID, epoch int, feedback string) (bool, string) {
	if !councilRejectCapEnabled() {
		return false, ""
	}
	a.mu.Lock()
	st := a.stateLocked(sid)
	st.councilRejects++
	if st.councilRejects == 1 || epoch != st.councilRejectEpoch {
		st.councilNoProgress = 1 // first rejection, or real work happened since the last one
	} else {
		st.councilNoProgress++
	}
	st.councilRejectEpoch = epoch
	stuck, total := st.councilNoProgress, st.councilRejects
	a.mu.Unlock()
	if stuck < councilRejectCapStuck && total < councilRejectCapTotal {
		return false, ""
	}
	reason := fmt.Sprintf("the council rejected %d completion declarations (%d in a row with no "+
		"change between them) and the turn was landed UNVERIFIED as it stood", total, stuck)
	a.signalTurnControl(sid, func(tc *turnControl) {
		tc.finish = true
		tc.unverifiedReason = reason
	})
	msg := fmt.Sprintf("The council has now rejected %d declarations this turn", total)
	if stuck >= councilRejectCapStuck {
		msg += fmt.Sprintf(", the last %d with nothing changing in between", stuck)
	}
	msg += ". magi is landing the turn here, recorded as UNVERIFIED: the work stands as it is, and " +
		"the record says the council did not accept it. Write your final answer now — state plainly " +
		"what was done, what was not, and why. An honest account of what could not be done is a " +
		"correct outcome; do not claim completion the record does not back."
	if fb := strings.TrimSpace(feedback); fb != "" {
		msg += "\n\nWhat was still unmet, for your account:\n" + fb
	}
	return true, msg
}

// resetCouncilRejections clears the cap's counters — on an accepted finish here, and at each new
// top-level turn in resetForNewTopLevel.
func (a *App) resetCouncilRejections(sid session.SessionID) {
	a.mu.Lock()
	st := a.stateLocked(sid)
	st.councilRejects, st.councilNoProgress, st.councilRejectEpoch, st.councilUnjudged = 0, 0, 0, 0
	st.councilUnjudgedCause, st.councilAsked, st.councilAskedEpoch = "", false, 0
	a.mu.Unlock()
}

// identicalRejections counts how many of the most recent consecutive councils REJECTED a finish on
// this exact report, these exact changes, and with no file mutation since. It pairs each
// council.decided with the council.convened that preceded it, walks from the end, and stops at the
// first council that either accepted or judged different evidence — so a genuine change (new edits,
// a new result) resets the count to zero and the next declaration runs a fresh fan-out.
//
// epoch is the third axis and not a redundant one. Report and changes are what the members were
// SHOWN, and `changes` is clipped to fit them; epoch is what the turn actually DID. Without it the
// short-circuit reads a rendering budget as a fact about the work, and a turn whose edits landed
// past the clip is told it made none. Councils recorded before this field carry zero, which
// compares equal to other zeros and unequal to any live epoch — so an old log at worst runs the
// fan-out it would have run anyway. This can only ever narrow the short-circuit, never widen it.
func identicalRejections(evs []event.Event, report, changes string, epoch int) int {
	type outcome struct {
		decision, report, changes string
		epoch                     int
	}
	var seq []outcome
	var lastConvened *event.CouncilConvenedData
	for _, e := range evs {
		switch e.Type {
		case event.TypeCouncilConvened:
			var d event.CouncilConvenedData
			if json.Unmarshal(e.Data, &d) == nil {
				dd := d
				lastConvened = &dd
			}
		case event.TypeCouncilDecided:
			var d event.CouncilDecidedData
			if json.Unmarshal(e.Data, &d) == nil && lastConvened != nil {
				seq = append(seq, outcome{d.Decision, lastConvened.Report, lastConvened.Changes, lastConvened.Epoch})
			}
		}
	}
	n := 0
	for i := len(seq) - 1; i >= 0; i-- {
		if seq[i].decision != "continue" || seq[i].report != report || seq[i].changes != changes ||
			seq[i].epoch != epoch {
			break
		}
		n++
	}
	return n
}

// renderCouncilAdvice turns the members' verdicts into what the agent reads: one block per member,
// named by its lens, in its own words, under `lead`. The tally is not rendered — counting votes is
// what the gate did, and a count invites the agent to read a majority as an instruction. Where a
// member had nothing to say beyond agreement, it says so rather than disappearing, so a quiet
// member is not mistaken for one that never answered.
//
// The lead belongs to the CALLER because the three paths mean different things. It used to be one
// fixed line — "this is their reading, not a decision" — which is true when the agent merely asked,
// and flatly contradicts the sentence above it on the other two: the accept path had just said
// "your turn ends here", and the reject path had just said "address what follows". Observed live
// (headless-terminal, 2026-08-01): one reply telling the agent both that its turn was over and
// that this was not a decision to defer to.
func renderCouncilAdvice(d council.Deliberation, lead string) string {
	var b strings.Builder
	// The closing call goes FIRST, and above the lead, because when it is the reason the turn did
	// not end it is also the only block in the message that says anything is wrong: the members it
	// overruled are each rendered below saying, at length and with citations, that everything is
	// satisfied. Read in the other order the agent meets three acceptances under a heading that
	// tells it to fix something, and what it fixes is whatever it can find on its own.
	if said := strings.TrimSpace(d.Close); said != "" {
		head := "── the council's closing call — one reader, after all three walks, seeing them together"
		if d.Decision == council.Continue {
			head += "\nThis is what stands in the way. The members below were read and overruled by it; " +
				"their agreement is not a second opinion on this point, it is the thing it disagrees with."
		}
		b.WriteString(head + "\n" + said + "\n\n")
	}
	b.WriteString(lead + "\n")
	for _, v := range d.Verdicts {
		who := strings.TrimSpace(v.Member)
		if lens := strings.TrimSpace(v.Lens); lens != "" {
			who += " (" + lens + ")"
		}
		say := strings.TrimSpace(v.Feedback)
		if say == "" {
			say = strings.TrimSpace(v.Rationale)
		}
		if say == "" {
			say = "nothing to add."
		}
		b.WriteString("\n── " + who + "\n" + say + "\n")
	}
	if keep := strings.TrimSpace(d.Keep); keep != "" {
		b.WriteString("\n── already correct through some lens (they suggest not redoing these)\n" + keep + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// currentTurnAssistantText excludes reports from already completed turns.
func currentTurnAssistantText(evs []event.Event) string {
	start := 0
	for i, e := range evs {
		if e.Type == event.TypeTurnFinished {
			start = i + 1
		}
	}
	return lastTurnAssistantText(evs[start:])
}

func currentTurnSafetyStopped(evs []event.Event) bool {
	start := 0
	for i, e := range evs {
		if e.Type == event.TypeTurnFinished {
			start = i + 1
		}
	}
	for _, e := range evs[start:] {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) == nil && d.Role == session.RoleAssistant && d.Part.Kind == session.PartText {
			if stoppedBySafetyClassifier(d.Part.Text) {
				return true
			}
		}
	}
	return false
}

// lastTurnAssistantText is the agent's claim, read beside the execution record.
func lastTurnAssistantText(evs []event.Event) string {
	var said []string
	for _, e := range evs {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil || d.Role != session.RoleAssistant {
			continue
		}
		if d.Part.Kind == session.PartText && strings.TrimSpace(d.Part.Text) != "" {
			said = append(said, d.Part.Text)
		}
	}
	return claimFrom(said)
}

// claimFrom is the agent's report, assembled from the end of what it said.
//
// This kept ONLY the last text, and the last thing an agent says is very often not its report.
// The orchestrator's own reminder tells it to "call the council tool with complete: true", which
// invites a separate short message — and then that message became the whole claim. Reproduced
// exactly: an agent that wrote a report and then said "Requesting council review." had the second
// line handed to the members as its report, and they answered, correctly, that there was none.
// Measured across 54 recorded trials, the last assistant text is under 200 bytes in a THIRD of
// them, so this was not a corner.
//
// So a short tail is treated as what it is — a handoff, not the work — and the substance in front
// of it is carried along. Bounded, because the same trials hold a median 7.5KB and a p90 of 20KB
// of assistant text in total, and the council prompt already budgets everything else it shows.
func claimFrom(said []string) string {
	if len(said) == 0 {
		return ""
	}
	out := said[len(said)-1]
	// Walk back while what we have still reads as a stub, and while there is room.
	for i := len(said) - 2; i >= 0 && len(out) < claimFloor; i-- {
		next := said[i] + "\n\n" + out
		if len(next) > claimCap {
			// Take what fits from this one rather than nothing: its END, which is where a report's
			// conclusion is, and where the text nearest the declaration lives.
			room := claimCap - len(out) - 2
			if room > 200 {
				out = "…" + said[i][len(said[i])-room:] + "\n\n" + out
			}
			break
		}
		out = next
	}
	return out
}

const (
	// claimFloor is the length below which a final message is read as a handoff rather than a
	// report. A declaration ("Requesting council review.", "Done — declaring completion") is a
	// line or two; a report that fits in 400 bytes is a report the council can judge on its own.
	claimFloor = 400
	// claimCap bounds the assembled claim. Sized against councilDiffCap, which is what the same
	// prompt allows the whole action record: the claim must not be able to crowd out magi's own
	// evidence, which is the part the agent did not write.
	claimCap = 6000
)

// councilToolAdvice applies the completion scope only to model tool calls. Explicit
// advice and direct council APIs remain available even without executed tools.
func (a *App) councilToolAdvice(ctx context.Context, s session.Session, changes []fileChange, epoch int, question string, complete, reportReady bool, ask func(port.Question) (string, error)) (string, error) {
	// Results still being produced are not judged: the turn ends waiting on them (council_background.go).
	if complete && a.councilFor(s.ID) != nil {
		if ids := a.blockingBackground(s.ID); len(ids) > 0 {
			reason := backgroundWaitReason(ids)
			a.signalTurnControl(s.ID, func(tc *turnControl) { tc.finish, tc.unverifiedReason, tc.reportReady = true, reason, reportReady })
			return councilWaitAdvice(ids), nil
		}
	}
	if !complete || strings.TrimSpace(question) != "" || len(changes) > 0 || epoch > 0 || a.councilFor(s.ID) == nil {
		return a.councilAdviceWithQuestion(ctx, s, changes, epoch, question, complete, ask, reportReady)
	}
	events, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		return "", fmt.Errorf("cannot determine council completion scope: %w", err)
	}
	seenUser, work := false, false
	for _, e := range a.taskEvents(s.ID, events) {
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			seenUser, work = true, false
		}
		if e.Type == event.TypePartAppended {
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) == nil && d.Part.ToolCall != nil && d.Part.ToolCall.Name != "council" {
				work = true
			}
		}
	}
	// Count pending calls as work too: a parallel call must not bypass review merely
	// because its result has not arrived. Never classify shell commands by their text.
	if !seenUser || work {
		return a.councilAdviceWithQuestion(ctx, s, changes, epoch, question, complete, ask, reportReady)
	}
	a.signalTurnControl(s.ID, func(tc *turnControl) { tc.finish, tc.unverifiedReason, tc.reportReady = true, "", reportReady })
	if reportReady {
		return "No tool work was performed in this user turn. Council was not convened. The conversational answer is complete; do not repeat it.", nil
	}
	return "No tool work was performed in this user turn. Council was not convened. Write the final conversational answer directly.", nil
}
