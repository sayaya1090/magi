package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/change"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/report"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// askUserFn builds the ToolEnv.AskUser closure for one tool call: it publishes
// a question.requested transient and blocks for the user's pick, one question
// at a time (the seq counter keys each question's channel under the call id).
// Only a top-level interactive session has a human to ask — everywhere else it
// returns nil so the ask_user tool degrades to "decide for yourself".
func (a *App) askUserFn(ctx context.Context, s session.Session, depth int, tc *session.ToolCall) func(port.Question) (string, error) {
	if depth != 0 || !a.cfg.Interactive {
		return nil
	}
	sid := s.ID
	return func(q port.Question) (string, error) {
		question, options, grounds := q.Text, q.Options, q.Grounds
		// The id is the call plus the position, so two questions of one call are two prompts a
		// viewer can answer separately. It was a counter kept here; the tool knows the position and
		// now says it, which leaves one source instead of two that agree until they do not.
		qid := fmt.Sprintf("%s#%d", tc.CallID, q.Index)
		ch := make(chan string, 1)
		a.mu.Lock()
		if a.stateLocked(sid).questions == nil {
			a.stateLocked(sid).questions = map[string]chan string{}
		}
		a.stateLocked(sid).questions[qid] = ch
		a.noteAskingLocked(sid, qid, Ask{ID: qid, Kind: "question", What: question, Options: options,
			Report: grounds, Index: q.Index, Total: q.Total, Since: time.Now()})
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			delete(a.stateLocked(sid).questions, qid)
			delete(a.stateLocked(sid).asking, qid)
			a.mu.Unlock()
		}()
		qd, _ := json.Marshal(event.QuestionRequestedData{CallID: qid, Question: question, Options: options,
			Report: grounds, Index: q.Index, Total: q.Total})
		a.syncBeforeWaiting(ctx, sid)
		a.publishTransient(sid, event.TypeQuestionRequested, event.Actor{Kind: event.ActorSystem, ID: "loop"}, qd)
		// questionBound, not answerBound: a question waits for its person in every mode, and only a
		// turn nobody started (a cron firing) has a timer on it at all.
		var expired <-chan time.Time
		bound := a.questionBound(sid)
		if bound > 0 {
			t := time.NewTimer(bound)
			defer t.Stop()
			expired = t.C
		}
		// withdraw takes the question back when the wait ends without an answer, and says so.
		//
		// Only an ANSWER used to publish question.answered, and that is the event every client puts
		// its modal away on. An expired or cancelled question was dropped from the map in silence:
		// measured 2026-10-27, the selection modal stayed open after the three-minute wait and every
		// button on it came back "보내지 못했습니다" — RespondQuestion refusing a question that no
		// longer existed while the screen still drew it. Claimed under the same lock RespondQuestion
		// claims under, so an answer that lands at the same instant is used rather than lost.
		withdraw := func() (string, bool) {
			a.mu.Lock()
			st := a.stateLocked(sid)
			_, open := st.questions[qid]
			if open {
				delete(st.questions, qid)
				delete(st.asking, qid)
			}
			a.mu.Unlock()
			if !open {
				return <-ch, true // RespondQuestion claimed it first; its send is buffered
			}
			wd, _ := json.Marshal(event.QuestionAnsweredData{CallID: qid})
			a.publishTransient(sid, event.TypeQuestionAnswered, event.Actor{Kind: event.ActorSystem, ID: "loop"}, wd)
			return "", false
		}
		select {
		case ans := <-ch:
			return ans, nil
		case <-expired:
			if ans, answered := withdraw(); answered {
				return ans, nil
			}
			// The tool degrades to "decide for yourself", which is what it does anywhere there is
			// no human — but the agent is TOLD, so it does not treat silence as an answer.
			//
			// ⚠ **It used to add "no UI is attached", and nothing here ever checked that.** This
			// path knows one thing — the wait ran out — and the bound it ran out on exists FOR an
			// attached UI (cmd/magi: daemonAnswerWait, "how long a daemon holds an AUTO-mode prompt
			// open for an attached UI"). So the clause was a guess, and on 2026-09-19 it was measured
			// false in the most expensive way: a person was sitting in front of the VS Code panel
			// looking at the three choice buttons this very question had drawn, and did not answer
			// inside three minutes.
			//
			// The cost was not the wording. The model reads this as a tool result, and the council
			// then reasoned FROM it — one member wrote "현재 환경에서는 UI가 없기 때문에 ask_user
			// 도구가 실제 응답을 받을 수 없습니다" and marked the requirement satisfied on that
			// basis, while the others marked it unsatisfied on the same evidence; the closing call
			// recorded the contradiction and the turn went round again. A sentence the code cannot
			// support turned "nobody answered in time" into "this environment has no UI", and the
			// run acted on the second.
			//
			// So it says what it knows. Whether the wait should fire at all is questionBound's to
			// decide, and it now fires only for a turn nobody started; this path is reached only then.
			return "", fmt.Errorf("nobody answered within %s — decide for yourself and say which way you went", bound)
		case <-ctx.Done():
			if ans, answered := withdraw(); answered {
				return ans, nil
			}
			return "", ctx.Err()
		}
	}
}

// requestPermission applies the permission policy, blocking for an interactive
// decision when policy is "ask" (F-LOOP-PERMISSION).
type permissionOutcome struct{ Origin, Reason string }

func (a *App) requestPermission(ctx context.Context, sid session.SessionID, actor event.Actor, tc *session.ToolCall, forcePrompt bool, reason string, outcomes ...*permissionOutcome) (granted bool) {
	finish := func(allowed bool, origin, why string) bool {
		if allowed {
			why = ""
		}
		if len(outcomes) > 0 && outcomes[0] != nil {
			*outcomes[0] = permissionOutcome{origin, why}
		}
		return allowed
	}
	// Delegation does not inherit global grants. A person may explicitly approve
	// routine calls for this task; scanner-forced prompts still ask.
	// A child a tool drives runs for the conversation above it, so the standing state a decision
	// rests on (delegation, the task's auto-approval, "always" grants) is that conversation's.
	home := a.permissionHome(sid)
	asker := a.handedFrom(home)
	handed := asker != ""
	if handed && !forcePrompt && a.cfg.Interactive && a.Permission() != "deny" {
		a.mu.Lock()
		auto := a.stateLocked(home).delegatedAutoApprove
		a.mu.Unlock()
		if auto {
			return finish(true, "policy", "")
		}
	}
	// Whose errand it is goes into the reason, which is the line both surfaces already show. A
	// person looking at "bash: curl … | sh" answers it as their own request unless something says
	// otherwise — and the whole point of the floor above is that a person DOES answer these, so
	// the answer has to be an informed one.
	if handed {
		if reason != "" {
			reason = asker + " asked for this — " + reason
		} else {
			reason = asker + " asked for this"
		}
	}
	if !forcePrompt && !handed {
		switch a.Permission() {
		case "allow":
			return finish(true, "policy", "")
		case "deny":
			return finish(false, "policy", "blocked by the current permission policy")
		case "auto":
			// Accept-edits: file modifications are auto-approved, but commands and
			// network access (bash/webfetch) still prompt — the convenient default
			// for an editing session without going full YOLO.
			//
			// "File modifications" means magi's OWN, which resolvePath confines to the workspace.
			// A tool that merely DECLARES itself a file tool (port.FileTool) is not covered: an MCP
			// server is another process with this machine's privileges and no jail, and it has
			// always been asked about here. Declaring adds obligations — the secret floor, the
			// change tracking, the diagnostics — and must never subtract a question, or the first
			// thing a tool learns is that saying "I edit files" is how you stop being asked.
			if confinedEdit(tc.Name) {
				return finish(true, "policy", "")
			}
			// Non-edit tools fall through to the interactive "ask" path below.
		}
	} else if a.Permission() == "deny" {
		return finish(false, "policy", "blocked by the current permission policy")
	}
	// The diff a yes would apply, for the prompts whose arguments already say (edit-class calls).
	// Computed ONCE, here, and carried everywhere the prompt travels — a viewer that computed its
	// own could show a change the tool will not make. For a write the file is still on disk, so
	// the diff is taken against its REAL content (writeApprovalDiff) instead of showing the whole
	// content as additions; computed before the lock because it reads a file and sessionInfo
	// locks for itself. The always-granted fast path below wastes this one bounded read — rare,
	// and cheaper than file IO under a.mu.
	diff := change.EditDiff(tc.Name, string(tc.Args))
	if tc.Name == "write" && a.cfg.Interactive {
		if d, ok := a.writeApprovalDiffFor(ctx, sid, tc.Args); ok {
			diff = d
		}
	}
	// "ask" (and "auto" for non-edit tools): honor a prior "always" grant.
	a.mu.Lock()
	if st, ok := a.stateIf(home); ok && st.grants[tc.Name] && !handed && !isRepeat(ctx) && !isFreshApproval(ctx) {
		a.mu.Unlock()
		return finish(true, "policy", "")
	}
	// No human to ask (headless/automation): never block on an interactive prompt —
	// resolve by policy. "allow" grants (allow = allow-all, the headless default);
	// "ask"/"auto" deny (the safe default when there's no one to approve). This is what
	// prevents the deadlock where a forced prompt waits forever on a decision that can't
	// come (the run/bus goroutines then all sleep → the Go runtime kills the process).
	if !a.cfg.Interactive {
		a.mu.Unlock()
		// A person's approval (a routine's first run or change) is not something a policy can give:
		// with nobody to ask, it is not approved, whatever the permission mode.
		if isFreshApproval(ctx) {
			return finish(false, "headless", "this needs a person's approval, and this run has no one to ask; this was not a user rejection")
		}
		if handed {
			return finish(false, "headless", "approval is required for delegated work, but this run has no interactive approval channel; this was not a user rejection")
		}
		return finish(a.Permission() == "allow", "headless", a.denyReason(tc.Name))
	}
	// One person, one prompt on screen. Calls a script runs together reach here together; each
	// waits for the slot, then checks again for an "always" the prompt before it may have granted.
	modal := a.stateLocked(home).modal
	if modal == nil {
		modal = make(chan struct{}, 1)
		a.stateLocked(home).modal = modal
	}
	a.mu.Unlock()
	select {
	case modal <- struct{}{}:
	case <-ctx.Done():
		return finish(false, "cancelled", "approval request cancelled; no user rejection was received")
	}
	defer func() { <-modal }()
	a.mu.Lock()
	if st, ok := a.stateIf(home); ok && st.grants[tc.Name] && !handed && !isRepeat(ctx) && !isFreshApproval(ctx) {
		a.mu.Unlock()
		return finish(true, "policy", "")
	}
	ch := make(chan string, 1)
	if a.stateLocked(sid).perms == nil {
		a.stateLocked(sid).perms = map[string]chan string{}
	}
	a.stateLocked(sid).perms[tc.CallID] = ch
	ask := Ask{ID: tc.CallID, Kind: "permission", What: tc.Name, Args: tc.Args, Reason: reason, Diff: diff, Since: time.Now()}
	a.noteAskingLocked(sid, tc.CallID, ask)
	relays := a.relayAskLocked(sid, tc.CallID, ask)
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		delete(a.stateLocked(sid).perms, tc.CallID)
		delete(a.stateLocked(sid).asking, tc.CallID)
		for _, p := range relays {
			delete(a.stateLocked(p).asking, tc.CallID)
			delete(a.stateLocked(p).relayed, tc.CallID)
		}
		a.mu.Unlock()
		// The parents were shown this ask, so they hear that it ended, however it ended (answered,
		// timed out, cancelled): a screen on a parent closes its prompt on permission.decided. The
		// decision itself is recorded once, in this session's log (execute.go); this only tells.
		if len(relays) > 0 {
			dec, out := "deny", permissionOutcome{}
			if granted {
				dec = "allow"
			}
			if len(outcomes) > 0 && outcomes[0] != nil {
				out = *outcomes[0]
			}
			dd, _ := json.Marshal(event.PermissionDecidedData{CallID: tc.CallID, Decision: dec, Origin: out.Origin, Reason: out.Reason})
			for _, p := range relays {
				a.publishTransient(p, event.TypePermissionDecided, actor, dd)
			}
		}
	}()

	rd, _ := json.Marshal(event.PermissionRequestedData{
		CallID: tc.CallID, Name: tc.Name, Args: event.ToolArgsJSON(tc.Args), Reason: reason, Diff: diff})
	a.syncBeforeWaiting(ctx, sid)
	a.publishTransient(sid, event.TypePermissionRequested, actor, rd)
	if len(relays) > 0 {
		shown, _ := json.Marshal(event.PermissionRequestedData{
			CallID: tc.CallID, Name: tc.Name, Args: event.ToolArgsJSON(tc.Args), Reason: relayReason(sid, reason), Diff: diff})
		for _, p := range relays {
			a.publishTransient(p, event.TypePermissionRequested, actor, shown)
		}
	}

	// A bounded wait when the answerer is in another process (see Config.AnswerWait). The timer is
	// only armed when one is configured, so the terminal's prompt still waits as long as the person
	// in front of it needs.
	var expired <-chan time.Time
	if bound := a.answerBound(sid); bound > 0 {
		t := time.NewTimer(bound)
		defer t.Stop()
		expired = t.C
	}
	select {
	case dec := <-ch:
		if dec == "task_allow" && handed {
			return finish(true, "user", "")
		}
		if (dec == "always" || dec == "persist") && handed {
			// Said, not swallowed. Somebody pressing "always" here means it, and quietly treating
			// it as "just this once" would be the console doing something other than what the
			// button said — the next call asking again would look like a bug.
			a.noteOneCallOnly(ctx, sid, tc)
			return finish(true, "user", "")
		}
		if (dec == "always" || dec == "persist") && isFreshApproval(ctx) {
			// It approves what was shown (one routine version), not the tool: no standing grant
			// for the session and no project allow rule, or a routine approval would widen the
			// permission of every later call to the same tool.
			return finish(true, "user", "")
		}
		if dec == "always" || dec == "persist" {
			a.mu.Lock()
			if a.stateLocked(home).grants == nil {
				a.stateLocked(home).grants = map[string]bool{}
			}
			a.stateLocked(home).grants[tc.Name] = true
			a.mu.Unlock()
			// "persist" additionally records the grant as a project allow rule
			// (`tool(**)` in .magi/config.toml), so the choice survives restarts —
			// the answer to permission-prompt fatigue for tools a project always
			// trusts (webfetch on a docs-heavy repo, bash in a scratch sandbox).
			// The session grant above already covers this run; nothing here ever
			// blocks the tool, it only reports.
			if dec == "persist" {
				a.notePersistOutcome(ctx, sid, tc)
			}
			return finish(true, "user", "")
		}
		return finish(dec == "allow", "user", "denied by user")
	case <-expired:
		// Nobody answered. Resolve the way a run with no human resolves — by policy — and record
		// that this is what happened: a decision taken by default reads identically to one somebody
		// made unless the log says otherwise.
		byPolicy := !handed && a.Permission() == "allow" && !isFreshApproval(ctx)
		a.noteUnanswered(ctx, sid, tc, byPolicy)
		return finish(byPolicy, "timeout", fmt.Sprintf("approval timed out after %s; nobody answered. This was not a user rejection. Do not retry the same call without a new approval.", a.answerBound(sid)))
	case <-ctx.Done():
		return finish(false, "cancelled", "approval request cancelled; no user rejection was received")
	}
}

// answerBound is how long THIS prompt waits, read from the mode as it stands now. It governs tool
// permission prompts; an ask_user question is bounded by questionBound instead.
//
// Config.AnswerWait says whether an answerer is somewhere else at all — a property of the process,
// decided when it started: a terminal has the person in front of it and waits, a daemon has whoever
// attaches and cannot wait on them forever in every mode.
//
// Which modes it applies to is decided HERE, per prompt, because the mode changes while the process
// runs: Shift+Tab in an attached terminal, /permission, or SetPermission over the socket. Frozen at
// startup, a companion switched from auto to ask would go on resolving prompts by timer — which is
// the one thing ask exists to prevent — and one switched the other way would hang on a prompt it
// was told to give up on.
//
//   - ask   — no bound. Choosing to be asked and then being answered by a timer is not being asked.
//   - auto  — bounded, where an answerer is elsewhere. The prompts left in auto are commands and
//     the network, where carrying on without an answer is defensible.
//   - allow — bounded too, and this is not a contradiction. Allow does not prompt on its own, but a
//     guardrail can force one over the top of it (a risky command, egress). That prompt exists
//     BECAUSE of the policy rather than because of the mode, and hanging a companion whose operator
//     asked for "allow" on a question they never asked to be asked is the wrong way to be careful.
//     It resolves the way the mode says — allow — and is written down as a default rather than a
//     decision.
func (a *App) answerBound(sid session.SessionID) time.Duration {
	// Delegated work waits for an explicit human response, regardless of the
	// ordinary daemon prompt timeout. Cancellation remains available.
	if a.cfg.Interactive && a.handedFrom(sid) != "" {
		return 0
	}
	// **An unattended turn is bounded whatever the mode says.** "ask" means a person decides, and
	// a job firing at three in the morning has no person — the wait would not end. It is not only
	// that one turn: the overlap gate is about the WORKSPACE, so every later firing is skipped
	// behind the stuck one and the schedule dies with nothing on any screen saying why.
	//
	// The bound is the configured one when there is one, and a default when there is not, because
	// zero here does not mean "no limit is wanted" — it means nobody set one, and for a turn with
	// no audience that is the same as forever.
	if a.isUnattendedSession(sid) {
		if a.cfg.AnswerWait > 0 {
			return a.cfg.AnswerWait
		}
		return unattendedAnswerWait
	}
	if a.cfg.AnswerWait > 0 && a.Permission() != "ask" {
		return a.cfg.AnswerWait
	}
	return 0
}

// questionBound is how long an ask_user question waits for its answer.
//
// Not answerBound, because the two prompts fall back on different things. A tool prompt under auto
// or allow has a policy to resolve by, and the daemon bound exists so a viewer closed hours ago
// does not leave one standing for ever. A question has no policy: its fallback is "decide for
// yourself", which is the agent answering its own question. Bounded by the same three minutes, that
// fallback ran while NERV still held the question card in its inbox — a system built on work being
// left alone for a long time — and the run went on without the person it had asked (CASE-184).
//
// So a question a person's turn raised waits until it is answered or the turn is cancelled, in
// every mode. A turn nobody started keeps the bound answerBound gives it: a schedule must not be
// held for the rest of the night by one question.
func (a *App) questionBound(sid session.SessionID) time.Duration {
	if a.isUnattendedSession(sid) {
		return a.answerBound(sid)
	}
	return 0
}

// unattendedAnswerWait bounds a turn nobody is watching.
//
// Long enough that a person who happens to be at a console when a job fires can still answer, and
// short enough that a schedule is not held for the rest of the night by one prompt. What happens
// at the end is not a guess: the wait resolves by policy and records that it did, so a job under
// "ask" is refused the tool and says so rather than being quietly allowed.
const unattendedAnswerWait = 2 * time.Minute

// isUnattendedSession reports whether the turn in this session was started by something rather
// than somebody. Set once where a top-level turn begins (App.Submit).
func (a *App) isUnattendedSession(sid session.SessionID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	return ok && st.unattended
}

// noteUnanswered records a prompt that timed out with no answer.
func (a *App) noteUnanswered(ctx context.Context, sid session.SessionID, tc *session.ToolCall, allowed bool) {
	verdict := "denied"
	if allowed {
		verdict = "allowed"
	}
	// WithoutCancel: the turn's context may be the very thing being torn down, and a record of why
	// a tool was allowed or denied is worth more than the turn it belonged to.
	a.notePromptText(context.WithoutCancel(ctx), sid,
		event.Actor{Kind: event.ActorSystem, ID: "permission"}, fmt.Sprintf(
			"no UI answered the permission prompt for %s within %s — %s by the %q policy",
			tc.Name, a.answerBound(sid), verdict, a.Permission()))
}

// notePersistOutcome carries out the "project" choice and — whenever it did NOT happen — says so.
//
// The button is labelled `project`: the user is told the approval is being written where the
// project keeps it, so it survives a restart. Three things can stop that, and only one of them
// used to speak. A PersistAllow error was reported; a bash command with no stable program name to
// pin a rule to was declined by design, and a run with no project config to write to had nowhere
// to put it — both silently. In each of those the SESSION grant still stands, so nothing looks
// wrong until the next run asks again, and by then the choice that was supposed to prevent the
// prompt is long out of sight.
//
// Declining to write `bash(**)` for a command whose first token is a shell construct is the right
// call — a blanket bash grant is exactly what the narrowing exists to avoid. Saying nothing about
// it is not.
func (a *App) notePersistOutcome(ctx context.Context, sid session.SessionID, tc *session.ToolCall) {
	note := ""
	switch rule := persistRule(tc.Name, tc.Args); {
	case a.cfg.PermissionPersister == nil:
		note = "note: this run has no project config to write to, so `" + tc.Name +
			"` is approved for the rest of THIS SESSION only — a later run will ask again."
	case rule == "":
		note = "note: this command opens with a shell construct rather than a program name, so " +
			"there is no stable prefix to pin a project rule to and nothing was written " +
			"(a blanket `bash(**)` would pre-approve every future command, which is what the " +
			"narrowing avoids). It is approved for the rest of THIS SESSION; a later run will ask again."
	default:
		if err := a.cfg.PermissionPersister.PersistAllow(rule); err != nil {
			note = "note: could not persist the allow rule " + rule + ": " + err.Error() +
				" — it is approved for the rest of THIS SESSION only."
		}
	}
	if note == "" {
		return // written; the modal already told the user that is what `project` does
	}
	nd, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "m_" + newID(),
		Parts:     []session.Part{{Kind: session.PartText, Text: note}},
	})
	a.appendFact(ctx, sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorSystem, ID: "loop"}, nd)
}

// handedFrom names the companion whose request opened this conversation, or "" for the ordinary
// kind that a person started.
func (a *App) handedFrom(sid session.SessionID) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok {
		return ""
	}
	return st.handedFrom
}

// noteOneCallOnly records that a standing approval was taken as a single one.
func (a *App) noteOneCallOnly(ctx context.Context, sid session.SessionID, tc *session.ToolCall) {
	note := "note: this conversation is work another companion asked for, so `" + tc.Name +
		"` is approved for THIS CALL only — a standing grant here would outlive the request that " +
		"earned it, and the next call asks again."
	nd, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "m_" + newID(),
		Parts:     []session.Part{{Kind: session.PartText, Text: note}},
	})
	a.appendFact(ctx, sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorSystem, ID: "loop"}, nd)
}

// persistRule builds the project allow rule recorded for a "persist" decision.
// For most tools it grants the whole tool (`tool(**)`). For bash — where a
// blanket `bash(**)` would silently pre-approve every future command, including
// destructive ones — it narrows to a command-PREFIX rule (`bash(<cmd>:*)`): the
// user approved `curl ...`, so persist `bash(curl:*)`, not carte blanche. The
// prefix is the leading run of safe command tokens (argv words up to the first
// shell metacharacter), so `bash(git status:*)` persists but a piped or chained
// command falls back to the first token only. If no usable prefix is found the
// grant stays session-only (empty rule → caller no-ops) rather than over-granting.
func persistRule(tool string, args json.RawMessage) string {
	if strings.ToLower(tool) != "bash" {
		return tool + "(**)"
	}
	var m struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(args, &m)
	prefix := safeCommandPrefix(m.Command)
	if prefix == "" {
		return "" // no safe prefix → do not persist a blanket bash grant
	}
	return "bash(" + prefix + ":*)"
}

// safeCommandPrefix returns the program name of a shell command — the first
// argv word — provided the command opens with a plain literal and not a shell
// metacharacter (a leading pipe/redirect/subshell has no stable "program" to
// pin to). Persisting the executable name (`curl`, `git`) is deliberately
// coarse-but-safe: it survives variable arguments (URLs, paths) that a longer
// prefix would bake in, while the destructive/egress scanners still re-prompt on
// dangerous invocations of that same program. Returns "" for an empty command
// or one that starts with a metacharacter.
func safeCommandPrefix(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	first := strings.Fields(cmd)[0]
	if strings.ContainsAny(first, "|&;><`$(){}*?!\\\"'") {
		return ""
	}
	return first
}

// Ask is a prompt the engine is blocked on, for a process that cannot see the transient event that
// announced it.
//
// A permission prompt and an ask_user question live in this process's memory and nowhere else — not
// in the log, because they are not facts about what happened but a question about what should. So a
// dashboard reading the log sees an agent with an open turn that has stopped moving, which looks
// exactly like a slow build. This is the one thing a second process genuinely cannot work out for
// itself, which is the same test the five write calls had to pass.
type Ask struct {
	// ID is the call id an answer must carry. Without it the prompt is legible and unanswerable:
	// a viewer could say a permission is pending and have no way to grant it, which is a worse
	// place to stop than not showing it at all.
	ID   string
	Kind string // "permission" | "question"
	What string // the tool being asked about, or the question itself
	// Args, Reason and Options are the rest of the request. A prompt that arrived as "permission:
	// bash" is not one anybody can answer: what is being decided is the COMMAND, and the policy's
	// reason for stopping on it is what the decision is supposed to be made on. Carrying them means
	// a viewer in another process can draw the same prompt the terminal draws, rather than a
	// summary of it.
	Args    json.RawMessage
	Reason  string
	Options []string
	// Diff is what approving would change, for edit-class calls — see PermissionRequestedData.Diff.
	Diff string
	// Report is why the decision is being put to a person: what the agent tried, what each option
	// costs, which way it leans — whatever the decision-report skill asks for. It travels with the
	// prompt because a viewer in another process has no other way to reach it, and a question
	// without it is the thing this was built to stop.
	Report []report.Filled
	// Index and Total place this question in the run its call is asking, counting from one. A tool
	// may ask several and each one blocks, so a person answering the first is entitled to know
	// that two more are coming.
	Index, Total int
	Since        time.Time // when it was asked, so a viewer can say how long it has been waiting
}

// permissionHome is the session whose standing permission state a call in sid answers to: sid itself,
// or for a child a tool drives (relayParent) the conversation at the top of its chain. Bounded like
// relayAskLocked, so a malformed chain cannot loop.
func (a *App) permissionHome(sid session.SessionID) session.SessionID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.permissionHomeLocked(sid)
}

// permissionHomeLocked requires a.mu.
func (a *App) permissionHomeLocked(sid session.SessionID) session.SessionID {
	home := sid
	for hops := 0; hops < 8; hops++ {
		st, ok := a.stateIf(home)
		if !ok || st.relayParent == "" {
			break
		}
		home = st.relayParent
	}
	return home
}

// relayAskLocked shows an ask raised in a child a tool drives in every conversation above it (the
// parent the person is looking at, and its own parents), and notes there which child it belongs to
// so an answer given in any of them reaches it. It returns the sessions it was shown in, for the
// caller to take it away from when the ask ends. Caller holds a.mu.
func (a *App) relayAskLocked(sid session.SessionID, id string, ask Ask) []session.SessionID {
	var shown []session.SessionID
	ask.Reason = relayReason(sid, ask.Reason)
	for p, hops := a.stateLocked(sid).relayParent, 0; p != "" && hops < 8; hops++ {
		a.noteAskingLocked(p, id, ask)
		st := a.stateLocked(p)
		if st.relayed == nil {
			st.relayed = map[string]session.SessionID{}
		}
		st.relayed[id] = sid
		shown = append(shown, p)
		p = st.relayParent
	}
	return shown
}

// relayReason says, on an ask shown in a parent, which child it is from.
func relayReason(child session.SessionID, reason string) string {
	if reason == "" {
		return "asked inside child " + string(child)
	}
	return "asked inside child " + string(child) + " — " + reason
}

// noteAskingLocked records an open prompt. Caller holds a.mu.
func (a *App) noteAskingLocked(sid session.SessionID, id string, ask Ask) {
	st := a.stateLocked(sid)
	if st.asking == nil {
		st.asking = map[string]Ask{}
	}
	st.asking[id] = ask
}

// Waiting reports the prompt a session has been blocked on longest, if any.
//
// The oldest rather than any: with more than one open (a question asked while a permission prompt
// stands) the one that has been waiting longest is the one holding everything else up.
func (a *App) Waiting(sid session.SessionID) (Ask, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.stateIf(sid)
	if !ok {
		return Ask{}, false
	}
	var oldest Ask
	found := false
	for _, ask := range st.asking {
		if !found || ask.Since.Before(oldest.Since) {
			oldest, found = ask, true
		}
	}
	return oldest, found
}

// freshApprovalKey marks a request only a person can answer (ToolEnv.Approve): it reaches the person
// even when the tool holds an "always" grant, a policy never answers it (no person to ask, or nobody
// answering in time, is not an approval), and answering "always" or "persist" grants nothing beyond it.
type freshApprovalKey struct{}

func asFreshApproval(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshApprovalKey{}, true)
}

func isFreshApproval(ctx context.Context) bool {
	v, _ := ctx.Value(freshApprovalKey{}).(bool)
	return v
}

// approveForTool is ToolEnv.Approve: it puts what a tool shows (reason, detail) in front of the
// person as a permission prompt of that tool, under its own call id, and records the decision. The
// prompt goes where every permission prompt goes (relayed to the parent, one at a time).
func (a *App) approveForTool(ctx context.Context, sid session.SessionID, actor event.Actor, tc *session.ToolCall, reason string, detail json.RawMessage) bool {
	if len(detail) == 0 {
		detail = json.RawMessage(`{}`)
	}
	call := &session.ToolCall{CallID: tc.CallID + "/approve", Name: tc.Name, Args: detail, Parent: tc.CallID}
	out := permissionOutcome{}
	ok := a.requestPermission(asFreshApproval(ctx), sid, actor, call, true, reason, &out)
	decision := "allow"
	if !ok {
		decision = "deny"
	}
	dd, _ := json.Marshal(event.PermissionDecidedData{CallID: call.CallID, Decision: decision, Origin: out.Origin, Reason: out.Reason})
	a.appendBestEffort(context.WithoutCancel(ctx), sid, event.TypePermissionDecided, actor, dd)
	return ok
}
