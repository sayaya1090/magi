package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Bounds a spawned child runs inside. They are deliberately dumb numbers.
//
// The machinery that came out of this tree bounded a child with an elastic attempt cap keyed on
// observed model latency, a lease ladder with five deterministic arms, an LLM judge to decide the
// sixth, and a backstop credit — several hundred lines whose job was to guess whether a child that
// had gone quiet was still worth waiting for. None of it is coming back. A child gets a step count
// and a clock, both from the caller, both clamped here.
const (
	spawnMaxSteps       = 60               // hard ceiling on a child's steps, whatever the spec asks
	spawnDefaultSteps   = 20               // when the spec asks for none
	spawnMaxTimeout     = 15 * time.Minute // hard ceiling on a child's wall clock
	spawnDefaultTimeout = 5 * time.Minute
	spawnAgentName      = "spawn" // what a child is called in its events and the parent's progress line
	// spawnMaxRounds caps how many times a caller's review may send a child back. The step budget
	// already bounds the work; this bounds the number of model round trips spent on the QUESTION,
	// which the step budget does not see.
	spawnMaxRounds = 5
	// wrapUpSteps is what a cut-off child gets to answer the wrap-up prompt with. Two, not one: a
	// model that answers the prompt with a tool call anyway (told not to, they still do) would
	// otherwise spend the only step it had on that and return nothing. The second step is where the
	// report lands. More would be a reprieve, and the budget is spent.
	wrapUpSteps = 2
)

// Bounds on the WHOLE tool call, not one child. Each child is clamped above, but nothing counted
// how many a plugin starts: `while true do magi.spawn{...} end` is one step to the parent loop no
// matter how long it runs, and a tool call has no timeout of its own. Loop engineering is exactly
// the shape that spawns repeatedly, so the budget belongs at the call.
//
// Cumulative STEPS rather than a spawn count: how many rounds a loop wants is the plugin's
// business, and how much model work the host will hand one tool call is the host's. The clock is
// here because a child can burn its own 15 minutes doing almost no steps.
//
// Vars, not consts, so a test can lower them and actually reach the refusal — at the shipped
// numbers that would take hundreds of child runs.
var (
	spawnCallStepBudget = 240
	spawnCallDeadline   = 45 * time.Minute
	// spawnMaxParallel bounds how many of one call's children RUN at once (spawn_all fans out a
	// goroutine per child and nothing else counts them). A dumb number like the rest: each child
	// is a whole agent loop against the same backend, and past a handful they are queueing on the
	// model anyway. A var so a test can lower it and actually observe the gate.
	spawnMaxParallel = 4
)

// spawnChild runs one child agent to completion and returns what it produced. onProgress, when
// non-nil, receives a line per tool the child finishes — see forwardChildProgress.
//
// It is synchronous on purpose. A background child needs a lease, a reaper, and a way to show a
// user that something is running they cannot see — the three things that made the removed version
// large. Here the parent's tool call blocks, the parent's spinner keeps turning, and the child's
// progress is forwarded onto the parent's own stream.
//
// Everything it needs already exists: runLoop takes a depth, and every depth>0 branch in the loop
// (interjection detection, route_interjection, ask_user, the top-level contract reset) is already
// written for a child. What this adds is the four things that had no owner once the spawn path was
// removed — a session with a parent, the parent's scratch, a bounded context registered for
// interrupt and shutdown, and the seed.
func (a *App) spawnChild(ctx context.Context, parent session.Session, actor event.Actor, spec port.SpawnSpec, onProgress func(string)) (port.SpawnResult, error) {
	return a.spawnChildFrom(ctx, parent, actor, spec, onProgress, childExecution{source: parent.Workdir})
}

func scopedExploreDirectory(workdir, scope string) (string, error) {
	if !filepath.IsLocal(scope) || filepath.Clean(scope) == "." {
		return "", fmt.Errorf("scoped explore: specify a workspace subdirectory")
	}
	base, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return "", fmt.Errorf("scoped explore: %w", err)
	}
	root := filepath.Join(base, scope)
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return "", fmt.Errorf("scoped explore: directory must exist without symlink aliases")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("scoped explore: scope must be a directory")
	}
	return root, nil
}

// childExecution carries host-only bindings. A plugin cannot select a child ID.
type childExecution struct {
	source     string
	memory     *string
	checkpoint *checkpointWorkspace
	reader     session.SessionID
}

func (a *App) spawnChildFrom(ctx context.Context, parent session.Session, actor event.Actor, spec port.SpawnSpec, onProgress func(string), exec childExecution) (port.SpawnResult, error) {
	source, memoryOverride, checkpoint := exec.source, exec.memory, exec.checkpoint
	meter := &trialMetrics{started: time.Now()}
	ctx = context.WithValue(ctx, trialMetricsKey{}, meter)
	var verifier *pinnedVerifier
	if spec.VerifyPath != "" {
		if !spec.Trial {
			return port.SpawnResult{}, fmt.Errorf("verify_path requires trial mode")
		}
		var err error
		verifier, err = readTrialVerifier(source, spec.VerifyPath)
		if err != nil {
			return port.SpawnResult{}, fmt.Errorf("trial verifier: %w", err)
		}
	}
	prompt := strings.TrimSpace(spec.Prompt)
	if prompt == "" {
		return port.SpawnResult{}, fmt.Errorf("spawn: prompt is required")
	}
	steps := spec.MaxSteps
	if steps <= 0 {
		steps = spawnDefaultSteps
	}
	steps = min(steps, spawnMaxSteps)
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = spawnDefaultTimeout
	}
	timeout = min(timeout, spawnMaxTimeout)

	model := parent.Model
	if spec.Model != "" {
		model.Model = spec.Model
	}
	if spec.Provider != "" {
		model.Provider = spec.Provider
	}

	// Its own checkout, when the caller asked for one. Done BEFORE the session exists so a clone
	// that cannot be made fails the spawn outright instead of leaving a child session behind with
	// nowhere to work.
	workdir, workspace, base := parent.Workdir, "", ""
	if scope := port.ExploreReadScope(ctx); spec.ToolName == "explore" && scope != "" {
		if len(a.cfg.Hooks) > 0 || spec.Workspace != "" || spec.Trial {
			return port.SpawnResult{}, fmt.Errorf("scoped explore: incompatible workspace or lifecycle hooks")
		}
		rootDir := parent.Workdir
		if pinned := exploreComparisonFrom(ctx); pinned != nil {
			rootDir = pinned.source.Root
		}
		root, err := scopedExploreDirectory(rootDir, scope)
		if err != nil {
			return port.SpawnResult{}, err
		}
		workdir = root
		spec.Tools = []string{"read", "grep", "glob", "list"}
		spec.System += "\nYour workspace root is the delegated directory. Use paths relative to it."
		spec.Lean, spec.Trial = true, true
		empty := ""
		memoryOverride = &empty
	}

	if spec.Workspace == "checkpoint" {
		workdir, workspace = source, source
		if hasHEAD(ctx, source) {
			out, err := gitRun(ctx, source, "rev-parse", "HEAD")
			if err != nil {
				return port.SpawnResult{}, err
			}
			base = strings.TrimSpace(out)
		}
	}
	if strings.EqualFold(strings.TrimSpace(spec.Workspace), "clone") {
		dir, b, err := a.cloneWorkspace(ctx, source)
		if err != nil {
			return port.SpawnResult{}, fmt.Errorf("spawn: %w", err)
		}
		workdir, workspace, base = dir, dir, b
		// Say so, where the child reads. The file tools' jail follows its workdir and the OS
		// sandbox is pinned below, so this states a boundary the child is actually held to —
		// a constraint enforced without being announced is the kind of surprise this tree
		// refuses on principle.
		spec.System = strings.TrimSpace(spec.System + "\n\n" +
			"You work in your own checkout of the repository: " + workspace + ". The file tools " +
			"are jailed to it, and shell writes outside it are refused where the platform can " +
			"enforce that. Do all your work inside this checkout — when you finish, the caller " +
			"decides whether your changes travel home as a commit range.")
	}

	// Parent is what keeps the child out of the resume list; the store already hides sessions that
	// carry one. Project files a cloned child's log under the PARENT's project — keyed by its own
	// temp clone it would land where no child listing ever scans.
	project := ""
	if workdir != parent.Workdir {
		project = parent.Workdir
	}
	child, reusable := exec.reader, exec.reader != ""
	previous := 0
	if reusable {
		previous = a.countTurns(ctx, child)
	} else {
		var err error
		child, err = a.CreateSession(ctx, command.CreateSession{
			Workdir: workdir,
			Parent:  string(parent.ID),
			Project: project,
			Agent:   spawnAgentName,
			Model:   model,
			Actor:   actor,
		})
		if err != nil {
			return port.SpawnResult{}, fmt.Errorf("spawn: %w", err)
		}

	}
	spentThisRun := func() int { return max(0, a.countTurns(context.WithoutCancel(ctx), child)-previous) }
	// The scratch directory is created at depth 0 only, and scratchFor reads the session's OWN
	// pointer — so without this the child's tools are handed empty log/tmp paths. Sharing the
	// parent's is what scratch.go's own comment describes: a child inherits the pointer and must
	// not remove it.
	if spec.Trial || reusable {
		scratch := newTurnScratch()
		if scratch == nil {
			return port.SpawnResult{}, fmt.Errorf("spawn: could not allocate private scratch")
		}
		defer scratch.remove()
		a.setScratch(child, scratch)
	} else {
		a.setScratch(child, a.scratchFor(parent.ID))
	}

	// A child with its own checkout has its shell held to it too. The file tools' jail follows the
	// child's workdir by construction; bash does not — its confinement is the OS sandbox, and the
	// global setting defaults to unconfined. Pinning "workspace-write" here is what makes the
	// isolation a property of the child rather than of the operator's config, and effectiveSandbox
	// keeps a STRICTER global setting in charge. Best effort by platform (seatbelt/bwrap; a
	// platform with neither runs unwrapped) — the jail on the file tools holds regardless.
	if workspace != "" {
		a.setSandboxMode(child, "workspace-write")
	}

	if checkpoint != nil {
		spec.System += "\nInherited checkpoint messages are historical evidence. Their original file/document/node IDs do not grant access to the original or sibling resources. Re-read the current branch resource before relying on its state."
		if checkpoint.contextSystem != "" {
			spec.System = checkpoint.contextSystem + "\n\n# Checkpoint execution constraints (current branch binding and tool limits take precedence)\n" + spec.System
		}
		if err := a.seedCheckpointContext(ctx, child, checkpoint); err != nil {
			return port.SpawnResult{SessionID: string(child)}, err
		}
	}
	// Seed it VERBATIM. seedTurnTask at depth>0 takes the last user prompt from the child's log,
	// so this one prompt is the whole task, unrewritten.
	if err := a.appendPromptText(ctx, child, event.Actor{Kind: event.ActorUser, ID: spawnAgentName}, prompt); err != nil {
		return port.SpawnResult{SessionID: string(child)}, fmt.Errorf("spawn: seed: %w", err)
	}

	// Derived from the PARENT's ctx, so cancelling the parent turn cancels the child. Registered on
	// the child's own state so Interrupt reaches it by session id, and on the wait group so Close
	// does not return while a child is still writing to the store.
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return port.SpawnResult{SessionID: string(child)}, fmt.Errorf("spawn: shutting down")
	}
	a.stateLocked(child).cancel = cancel
	a.wg.Add(1)
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		// Evict the child's whole state entry, not just its cancel. A reusable reader rebuilds its
		// state from the log on demand. For a one-shot child the
		// parent takes the child's result through the SpawnResult return — its text, its step count
		// off the store — not through this map, so nothing reads states[child] after the run ends.
		// Left in, every spawned child leaked a sessionState (with up to eight maps) for the process
		// lifetime; a daemon that spawns subagents continuously grew without bound. A stray later
		// access simply recreates an empty entry through stateLocked, so the delete cannot panic.
		delete(a.states, child)
		a.usage.forget(child)
		a.mu.Unlock()
		a.liveness.Delete(child) // same lifetime as the state entry — see ForgetSessionState
		a.wg.Done()
	}()

	// Put the child on the strip before it starts, so a pane exists for the whole time it runs
	// rather than appearing once it has something to say.
	a.subJobs.start(child, spec.ToolName, prompt)
	stop := a.forwardChildProgress(cctx, child, onProgress)
	defer stop()

	agent := AgentSpec{Name: spawnAgentName, Trial: spec.Trial, isolatedReader: reusable, preserveContext: checkpoint != nil, memoryOverride: memoryOverride, lean: spec.Lean, System: spec.System, Tools: spec.Tools, Model: model,
		Provider: spec.Provider, Groups: spec.Groups}
	if pinned := exploreComparisonFrom(ctx); pinned != nil && spec.ToolName == "explore" {
		agent.pinnedProvider = pinned.provider
	}

	// Round-trip with the caller's review, if it set one. Each round runs the SAME session, so the
	// child keeps what it has already read — that is the whole reason this is a loop here rather
	// than the caller spawning a second child, which would start by re-gathering what the first one
	// knew. The step budget is the child's TOTAL, spent down across rounds, so a review that never
	// accepts runs out of steps rather than running forever.
	var text string
	var rerr error
	left, rounds := steps, 0
	for {
		rounds++
		text, rerr = a.runLoop(cctx, a.sessionInfo(cctx, child), agent, 1, left, true)
		if rerr != nil || cctx.Err() != nil || spec.Review == nil {
			break
		}
		spent := spentThisRun()
		if left = steps - spent; left <= 0 {
			break // the child has spent its whole budget; there is nothing to send it back with
		}
		if rounds >= spawnMaxRounds {
			break
		}
		more, err := spec.Review(rounds, text, spent, string(child))
		if err != nil {
			// The caller's own judgement failed. Report it rather than treating a broken review as
			// acceptance — "it did not answer" and "it said yes" are different facts.
			rerr = fmt.Errorf("review round %d: %w", rounds, err)
			break
		}
		if strings.TrimSpace(more) == "" {
			break // accepted
		}
		// VERBATIM again, for the same reason the first prompt is: what the caller sends back is
		// the instruction, and a paraphrase of it is how the identifiers go missing.
		if err := a.appendPromptText(ctx, child, event.Actor{Kind: event.ActorUser, ID: spawnAgentName}, more); err != nil {
			rerr = fmt.Errorf("review round %d: seed: %w", rounds, err)
			break
		}
	}

	// A child cut off mid-work is asked for what it has, once.
	//
	// runLoop returns its last text whichever way it ended, so a spent budget does not lose the
	// child's work — but what comes back is whatever it happened to say last, which on a cut-off
	// run is a step's narration and not a report. The parent then reads a partial thought as the
	// answer. magi already refuses to let that happen at the TOP level: a turn that never declares
	// is reminded, lands UNVERIFIED, and is asked for its honest final account. A child got no such
	// ending, and it is the same failure one level down.
	//
	// So: one wrap-up prompt and a small allowance to answer it. Not a reprieve — the allowance
	// buys a REPORT, not more work, and the prompt says so. Two conditions, both about being able
	// to ask at all:
	//
	//   - the run ended cleanly. An error is already the answer, and it is a better one.
	//   - the context is still live. A child that hit its wall clock (or whose parent turn was
	//     cancelled) cannot be asked anything; cctx is done and every call under it fails at once.
	//     That case keeps the truncated text and the bound in res.Err, as before.
	//
	// The allowance is charged like any other step: res.Steps is counted off the log below, after
	// this runs, and the per-call budget reads the same count. It cannot become a way to exceed the
	// call's budget either — the caller reserves before the child starts, and this is bounded by
	// wrapUpSteps whatever the child asked for.
	if rerr == nil && cctx.Err() == nil && !reusable && spentThisRun() >= steps {
		if err := a.appendPromptText(cctx, child, event.Actor{Kind: event.ActorUser, ID: spawnAgentName},
			"You have used your whole step budget and this run is ending now. Do not start any new "+
				"work, and do not call any tool: reply with what you found and what you did, "+
				"including what is unfinished and what you would do next. Whatever you write here "+
				"is the only thing that reaches whoever asked."); err == nil {
			if wrapText, werr := a.runLoop(cctx, a.sessionInfo(cctx, child), agent, 1, wrapUpSteps, true); werr == nil {
				if t := strings.TrimSpace(wrapText); t != "" {
					text = wrapText
				}
			}
		}
	}

	// Steps is the child's model round trips. Nothing set it before, so a caller reading it saw
	// zero however much work the child did — and the per-call budget that charges it was really
	// counting spawns. Counted from the log because runLoop reports text and an error, not a count.
	// Commit whatever the child left behind, so what it did is a COMMIT RANGE and not a pile of
	// loose files. base..HEAD is then exactly the child's work — the parent's own uncommitted
	// changes are below the baseline and do not travel home as though the child had written them.
	head := base
	spentSteps := spentThisRun() // verifier records are host actions, not model steps
	var verification *port.TrialVerification
	if verifier != nil && rerr == nil && cctx.Err() == nil {
		verification = a.verifyTrial(cctx, a.sessionInfo(cctx, child), verifier)
	}
	if workspace != "" && spec.Workspace != "checkpoint" {
		if h, cerr := commitAll(ctx, workspace, "magi: "+spec.ToolName+" — what the child changed"); cerr == nil {
			head = h
		} else if rerr == nil {
			rerr = cerr
		}
	}
	res := port.SpawnResult{SessionID: string(child), Text: text, Steps: spentSteps,
		Metrics:      meter.snapshot(),
		Verification: verification,
		Workspace:    workspace, Branch: childBranch, BaseCommit: base, HeadCommit: head,
		Model: model.Model, Provider: model.Provider}
	defer func() { a.subJobs.finish(child, res.Steps, res.Err) }()
	switch {
	case rerr != nil:
		res.Err = rerr.Error()
	case cctx.Err() != nil:
		// Say which bound was hit. A caller handed a truncated answer with no reason cannot tell it
		// apart from a short one.
		res.Err = fmt.Sprintf("child stopped: %v (bound %s)", cctx.Err(), timeout)
	}
	if checkpoint != nil {
		if contextErr := a.recordCheckpointBranchContext(ctx, checkpoint, spec.CheckpointBranch, string(child)); contextErr != nil {
			return res, contextErr
		}
	}
	return res, nil
}

// onlyLooks holds a tool to its declaration: if it said its children are read-only, the child it is
// starting may ask for nothing but the four tools that look.
//
// An empty list is refused for the same reason a write tool is: it means "everything this companion
// has", which is a child that can write.
func onlyLooks(reg port.ToolRegistry, toolName string, want []string) error {
	if reg == nil || toolName == "" {
		return nil
	}
	t, ok := reg.Get(toolName)
	if !ok || !port.ToolMetaOf(t).ReadOnlyChildren {
		return nil
	}
	if len(want) == 0 {
		return fmt.Errorf("spawn: %s says its children only read, so it must name their tools "+
			"(any of %s) rather than leaving them the whole set", toolName, readOnlyList())
	}
	for _, n := range want {
		if !readOnlyTools[n] {
			return fmt.Errorf("spawn: %s says its children only read, and %q is not one of the "+
				"tools that only read (%s)", toolName, n, readOnlyList())
		}
	}
	return nil
}

// childCanWrite reports whether a spec's tool list leaves the child able to change anything: a
// named tool that is not one of the readers, or no list at all — an empty list means "whatever the
// agent spec defaults to", and the default set writes.
func childCanWrite(names []string) bool {
	if len(names) == 0 {
		return true
	}
	for _, n := range names {
		if !readOnlyTools[n] {
			return true
		}
	}
	return false
}

// spawnHooks is the spawn seam for ONE tool call: the four hooks a tool may be handed, and the one
// magi keeps for itself.
//
// A struct because the four already have names on the other side — they are assigned straight to
// port.ToolEnv's Spawn, ChildSteps, RestoreChild and MergeChild. Returned positionally, every call
// site had to count to say which one it meant, and adding the fifth turned a dozen tests into
// `spawn, _, _, _, _ :=`. The zero value is every hook nil, which is what depth != 0 wants to say
// and what every consumer already reads as "not offered here".
type spawnHooks struct {
	Close   func() // removes the common trial source after all of this call's children finish
	Spawn   func(context.Context, port.SpawnSpec) (port.SpawnResult, error)
	Steps   func(context.Context, string) ([]port.ChildStep, error)
	Restore func(context.Context, string) ([]port.RestoredPath, error)
	Merge   func(context.Context, string) error
	// Report is magi's own and is NOT on ToolEnv: it is what the children of this call said, kept
	// for the call's own result. A tool cannot be relied on to volunteer it, which is the whole
	// reason it is recorded on this side of the seam.
	Report func() string
}

// spawnFnFor is the Spawn hook a tool at this depth gets, and nil is the answer for a CHILD.
//
// A child with no hook cannot spawn, which makes recursion impossible by construction rather than
// bounded by a counter somebody has to remember to check. It is a named method so a test can ask
// the question directly instead of inferring it from a tool call that never happens.
func (a *App) spawnFnFor(depth int, s session.Session, actor event.Actor, callID, toolName string) spawnHooks {
	if depth != 0 {
		return spawnHooks{}
	}
	// One budget per tool call, closed over by every spawn the call makes. spawnFnFor runs once
	// per call (execute.go), so these are per-call state and not per-App.
	// accounts is what each child of THIS call said when it finished, kept so the tool's result can
	// carry it. Without this magi guarantees nothing: spawnChild writes only to the CHILD's log,
	// the progress it emits to the parent is transient (publishTransient), and whether the child's
	// answer reaches the parent at all is left to whatever the plugin chose to return. The parent's
	// transcript is the parent's context, so a child whose account never lands there did work the
	// next turn cannot see.
	var accounts []string
	var (
		mu        sync.Mutex
		usedSteps int
		children  int
		started   time.Time
		mine      = map[string]bool{} // children THIS call spawned; childStepsFnFor answers for these only
		// Where each child worked, so a later merge names a RANGE instead of a directory the
		// caller had to remember. Per tool call, like the ownership set above it.
		spaces        = map[string][3]string{} // sid -> {workspace, base, head}
		trialChildren = map[string]bool{}
		// How many children RUN at once. spawn_all starts a goroutine per child; this is the only
		// thing between "ten children" and "ten agent loops at the same time".
		slots = make(chan struct{}, spawnMaxParallel)
	)
	trials := &trialSource{}
	spawn := func(sctx context.Context, spec port.SpawnSpec) (port.SpawnResult, error) {
		// Check and reserve under the lock. Spawns from one plugin serialise on its own mutex
		// today, but the budget must not depend on that staying true.
		mu.Lock()
		if started.IsZero() {
			started = time.Now()
		}
		spent, kids, elapsed := usedSteps, children, time.Since(started)
		// Say which bound and what it was. A plugin told only "refused" cannot tell a budget from
		// a crash, and its loop will keep asking.
		if spent >= spawnCallStepBudget {
			mu.Unlock()
			return port.SpawnResult{}, fmt.Errorf(
				"spawn: this tool call has used its whole child-step budget (%d/%d steps across %d children); "+
					"return what you have to the caller instead of starting another",
				spent, spawnCallStepBudget, kids)
		}
		if elapsed >= spawnCallDeadline {
			mu.Unlock()
			return port.SpawnResult{}, fmt.Errorf(
				"spawn: this tool call has been running children for %s (bound %s); return what you have",
				elapsed.Round(time.Second), spawnCallDeadline)
		}
		// Do not let one child exceed what is left, or the budget overshoots by a whole child.
		// Fill the default FIRST: clamping a spec that asked for nothing would otherwise read 0 as
		// "one step", and every child a plugin started without naming a count would run once.
		if spec.MaxSteps <= 0 {
			spec.MaxSteps = spawnDefaultSteps
		}
		spec.MaxSteps = min(spec.MaxSteps, spawnCallStepBudget-spent) // >= 1: spent < budget above
		// RESERVE the clamp under the same lock as the check, or the budget is only advisory:
		// concurrent spawns each saw the same `spent`, each clamped against it, and together ran
		// past the stated bound by up to three whole children — the charge landed only at
		// settlement. The reservation is settled to the real spend below, and refunded on every
		// refusal between here and the child actually running.
		reserved := spec.MaxSteps
		usedSteps += reserved
		mu.Unlock()
		// A panic between reservation and settlement would leak the reservation — but the
		// hooks are per tool call, so the leaked budget dies with this closure (noted by
		// review, accepted).
		refund := func() {
			mu.Lock()
			usedSteps -= reserved
			mu.Unlock()
		}
		// The user's choice in /subagents outranks what the plugin asked for. Planning on a strong
		// model while the work runs on a cheap one is the case this exists for, and the setting
		// belongs where the user can see and change it — not in a plugin's own config section,
		// which the /subagents screen has no way to edit.
		spec.ToolName = toolName // the host names it, not the plugin
		// A tool that claims its children only look has that claim checked here, at the one place a
		// child's tools are decided. Refused rather than narrowed: a spawn that quietly loses the
		// tool it asked for is a child that fails later, somewhere else, for a reason nobody can
		// see from the call.
		//
		// This is what makes ReadOnlyChildren a mechanism instead of a promise — the loop runs two
		// of these at once on the strength of it, and what it is promising about is two children
		// writing the same file at the same time.
		if spec.Reader != nil {
			if err := a.validateReaderSpawn(sctx, toolName, spec); err != nil {
				refund()
				return port.SpawnResult{}, err
			}
		}
		if err := onlyLooks(a.tools, toolName, spec.Tools); err != nil {
			refund()
			return port.SpawnResult{}, err
		}
		// IsolatedChildren is applied here for the same reason ReadOnlyChildren is checked here:
		// this is the one place a child's workspace is decided. A tool that made the declaration
		// gets each writing child its own clone whether or not the spec repeated it — the loop runs
		// two of these tools at once on the strength of the declaration, and what it is promising
		// about is two children writing the same tree. A child that can only read keeps the shared
		// tree: it has nothing to collide over, and a clone would cost it a copy to see a staler
		// version of what it already had.
		if a.tools != nil {
			if t, ok := a.tools.Get(toolName); ok && port.ToolMetaOf(t).IsolatedChildren &&
				childCanWrite(spec.Tools) {
				spec.Workspace = "clone"
			}
		}
		if pinned := exploreComparisonFrom(sctx); pinned != nil && toolName == "explore" {
			spec.Model, spec.Provider = pinned.route(a, s.Model, spec)
		} else if m, pv := a.subagentOverride(toolName); m != "" || pv != "" {
			if m != "" {
				spec.Model = m
			}
			if pv != "" {
				spec.Provider = pv
			}
		}
		// The gate sits AFTER the budget reservation and the spec checks, so a child that will be
		// refused is refused at once instead of holding a slot to hear no. Waiting respects the
		// child's own context: a cancelled batch stops queueing instead of starting children into
		// a turn that has already ended.
		select {
		case slots <- struct{}{}:
		case <-sctx.Done():
			refund()
			return port.SpawnResult{}, fmt.Errorf("spawn: %w", sctx.Err())
		}
		source, snapshot := s.Workdir, ""
		var capturedMemory *string
		var checkpoint *checkpointWorkspace
		if spec.CheckpointBranch != "" && !spec.Trial {
			<-slots
			refund()
			return port.SpawnResult{}, fmt.Errorf("checkpoint branches require trial mode")
		}
		if spec.Trial {
			if len(a.cfg.Hooks) > 0 {
				<-slots
				refund()
				return port.SpawnResult{}, fmt.Errorf("trial: configured lifecycle hooks cannot yet be confined to checkpoint branches")
			}
			if err := validateTrial(spec); err != nil {
				<-slots
				refund()
				return port.SpawnResult{}, err
			}
			var err error
			var memory string
			if spec.CheckpointBranch != "" {
				a.mu.Lock()
				w := a.stateLocked(s.ID).checkpoint
				checkpoint = w
				a.mu.Unlock()
				if w == nil {
					err = fmt.Errorf("checkpoint: no tree for this session")
				} else {
					var release func()
					source, release, err = w.acquire(spec.CheckpointBranch)
					if err == nil {
						defer release()
						if err = w.prepareFileVerifier(spec.CheckpointBranch, spec.VerifyPath); err != nil {
							<-slots
							refund()
							return port.SpawnResult{}, err
						}
						w.mu.Lock()
						snapshot = fmt.Sprintf("%x", sha256.Sum256([]byte(w.current)))
						w.mu.Unlock()
						memory = w.memory
					}
				}
			} else {
				source, snapshot, memory, err = trials.get(sctx, a, s.Workdir)
			}
			capturedMemory = &memory
			if err != nil {
				<-slots
				refund()
				return port.SpawnResult{}, err
			}
			if spec.CheckpointBranch != "" {
				spec.Workspace = "checkpoint"
			} else {
				spec.Workspace = "clone"
			}
		}
		progress := func(line string) { a.emitToolProgress(s.ID, actor, callID, toolName, line) }
		var res port.SpawnResult
		var err error
		if spec.Reader != nil {
			res, err = a.readerOperation(sctx, s, actor, spec, progress)
		} else {
			res, err = a.spawnChildFrom(sctx, s, actor, spec, progress, childExecution{source: source, memory: capturedMemory, checkpoint: checkpoint})
		}
		if toolName == "explore" && port.ExploreReadScope(sctx) != "" {
			port.ReportExploreMetrics(sctx, res.Metrics, spec.Model, spec.Provider)
		}
		res.Trial, res.Snapshot = spec.Trial, snapshot
		<-slots
		// Charge what the child actually spent, including when it failed — a child that burned
		// twenty steps and then errored consumed the same model work as one that succeeded, and a
		// loop that only pays for successes is not bounded at all. The floor of 1 is so a child
		// that produced nothing measurable still costs something; without it a failing spawn is
		// free and the loop is unbounded again.
		mu.Lock()
		usedSteps += max(res.Steps, 1) - reserved // settle the reservation to the real spend
		children++
		if spec.Reader == nil {
			accounts = append(accounts, childAccount(res, err))
		}
		if res.SessionID != "" && spec.Reader == nil {
			mine[res.SessionID] = true
			trialChildren[res.SessionID] = spec.Trial
			spaces[res.SessionID] = [3]string{res.Workspace, res.BaseCommit, res.HeadCommit}
		}
		mu.Unlock()
		return res, err
	}

	restore := func(sctx context.Context, sid string) ([]port.RestoredPath, error) {
		mu.Lock()
		ok := mine[sid]
		mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("restore: %q was not spawned by this tool call", sid)
		}
		out := a.RestoreChild(sctx, session.SessionID(sid))
		paths := make([]port.RestoredPath, 0, len(out))
		for _, r := range out {
			paths = append(paths, port.RestoredPath{
				Path: r.Path, Restored: r.Restored, How: r.How, Reason: r.Reason})
		}
		return paths, nil
	}

	merge := func(sctx context.Context, sid string) error {
		mu.Lock()
		ok, w := mine[sid], spaces[sid]
		trial := trialChildren[sid]
		mu.Unlock()
		if trial {
			return fmt.Errorf("merge: trial outputs are evidence only; inspect the checkout separately")
		}
		if !ok {
			return fmt.Errorf("merge: %q was not spawned by this tool call", sid)
		}
		return a.MergeChildWork(sctx, s.Workdir, w[0], w[1], w[2])
	}

	steps := func(sctx context.Context, sid string) ([]port.ChildStep, error) {
		mu.Lock()
		ok := mine[sid]
		trial := trialChildren[sid]
		mu.Unlock()
		if !ok {
			// Naming a session this call did not spawn is not a lookup failure to paper over.
			return nil, fmt.Errorf("child steps: %q was not spawned by this tool call", sid)
		}
		if trial {
			evs, err := a.store.Read(sctx, session.SessionID(sid), 0)
			if err != nil {
				return nil, fmt.Errorf("trial evidence: %w", err)
			}
			return stepsOfMode(evs, false, true), nil
		}
		return a.childSteps(sctx, session.SessionID(sid))
	}
	report := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(accounts) == 0 {
			return ""
		}
		return strings.Join(accounts, "\n\n")
	}
	return spawnHooks{Close: trials.close, Spawn: spawn, Steps: steps, Restore: restore, Merge: merge, Report: report}
}

// countTurns counts the child's model round trips: one per distinct assistant message in its log.
// Best effort — a read failure yields 0 rather than failing a run that has already produced work,
// and the caller's budget applies its own floor.
func (a *App) countTurns(ctx context.Context, sid session.SessionID) int {
	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		return 0
	}
	seen := map[string]bool{}
	for _, e := range evs {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil || d.Role != session.RoleAssistant || d.MessageID == "" {
			continue
		}
		seen[d.MessageID] = true
	}
	return len(seen)
}

// resultText unwraps a tool result's JSON string encoding and CHANGES NOTHING ELSE.
//
// The package's other decoder (toolResultText) replaces newlines with a marker because it feeds a
// one-line council row. A stack trace with its newlines flattened is not the raw output the caller
// asked for, so this one keeps them — no trimming, no clipping, no substitution.
func resultText(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	return string(raw)
}

// childSteps reads one child's log and returns the tool calls it made, paired with their results.
//
// Ordering comes from the log itself, and a call with no result (the child was cut off mid-tool) is
// still reported — a step that never finished is exactly the kind of thing a caller deciding
// whether to retry needs to see, and dropping it would make the child look like it stopped one tool
// earlier than it did.
func (a *App) childSteps(ctx context.Context, sid session.SessionID) ([]port.ChildStep, error) {
	evs, err := a.store.Read(ctx, sid, 0)
	if err != nil {
		return nil, fmt.Errorf("child steps: %w", err)
	}
	return stepsOf(evs, false), nil
}

// forwardChildProgress relays what the child is doing onto the PARENT's transcript, returning a
// stop function the caller defers.
//
// The child's events are published under the child's session id and the TUI subscribes to exactly
// one — so without this a spawn that runs for minutes is a silent gap on screen. It is a summary,
// not a mirror: one clipped line per tool call the child makes, on the channel a long-running tool
// already uses for its heartbeat.
func (a *App) forwardChildProgress(ctx context.Context, child session.SessionID, onProgress func(string)) func() {
	if onProgress == nil {
		return func() {}
	}
	ch, cancel := a.bus.Subscribe(ctx, child)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		for e := range ch {
			if e.Type != event.TypePartAppended {
				continue
			}
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) != nil || d.Part.Kind != session.PartToolCall || d.Part.ToolCall == nil {
				continue
			}
			n++
			onProgress(fmt.Sprintf("%s · step %d · %s", spawnAgentName, n, d.Part.ToolCall.Name))
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// childAccountCap bounds one child's account on the parent's result. A child can talk for as long
// as its step budget allows, and the parent's window is the thing this is trying to protect, not
// spend. The cut is announced rather than silent: a truncation the reader cannot see is a claim
// that the account was complete.
const childAccountCap = 4000

// childAccount is the verbatim record of one child, for the parent's log.
//
// Verbatim, and that is the point. This tree has measured twice what a paraphrase costs — a brief
// rewritten until the graded identifier was gone, and an answer folded into a report by a model
// that could not tell which detail was load-bearing because it never saw the workspace the answer
// came from. The account carries the child's session id so its own transcript can be opened, and
// its failure when it had one: a child that stopped short and is reported as silence reads as
// success.
func childAccount(res port.SpawnResult, err error) string {
	var b strings.Builder
	b.WriteString("[child ")
	if res.SessionID != "" {
		b.WriteString(res.SessionID)
	} else {
		b.WriteString("(no session)")
	}
	fmt.Fprintf(&b, ", %d step(s)", res.Steps)
	switch {
	case err != nil:
		b.WriteString(", did not run: " + err.Error())
	case res.Err != "":
		b.WriteString(", stopped short: " + res.Err)
	}
	b.WriteString("]")
	text := strings.TrimSpace(res.Text)
	if text == "" {
		b.WriteString(" it finished without saying anything.")
		return b.String()
	}
	if len(text) > childAccountCap {
		text = text[:childAccountCap] + "\n… (cut here: the child said more, and its own transcript has all of it)"
	}
	b.WriteString(" it reported:\n")
	b.WriteString(text)
	return b.String()
}
