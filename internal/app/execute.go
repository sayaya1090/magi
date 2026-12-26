package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// gateAllowlist blocks a tool the agent isn't permitted to call. Returns true to stop.
//
// The refusal NAMES what the agent may call instead, from the same toolSpecs that built the
// offer it was given — so the list cannot drift from the one the model saw. A bare "not
// permitted" is a dead end: it says the call failed and nothing about what would not, so the
// model's only move is to try again. Observed repeatedly — a read-only explorer calls a tool
// outside its set, is refused with no alternative, retries the identical call four times, and
// the loop guard kills the turn. The last sentence exists for the case the list cannot help
// with: an agent that genuinely has no way to do the thing should SAY so, not keep asking.
func (a *App) gateAllowlist(ctx context.Context, s session.Session, agent AgentSpec, depth int, actor event.Actor, tc *session.ToolCall, toolMsgID string) bool {
	if agent.isolated() && (tc.Name == "write" || tc.Name == "edit" || tc.Name == "multiedit") {
		var args any
		if json.Unmarshal(tc.Args, &args) == nil && checkpointMetadataPath(args, s.Workdir) {
			a.appendToolResult(ctx, s.ID, actor, toolMsgID, tc.CallID, "trial: Git metadata is host-owned and cannot be modified", true)
			return true
		}
	}
	if agent.isolated() && tc.Name == "bash" {
		var args struct {
			Background bool `json:"background"`
		}
		if json.Unmarshal(tc.Args, &args) == nil && args.Background {
			a.appendToolResult(ctx, s.ID, actor, toolMsgID, tc.CallID, "trial: background execution is not supported; use foreground checks", true)
			return true
		}
	}
	roleAllowed := ClientRoleAllows(a.cfg.ClientRole, tc.Name)
	if roleAllowed && agent.allows(tc.Name) {
		return false
	}
	// **광고한 것은 부를 수 있어야 한다.** 읽기만 하는 턴에는 「읽기만 한다고 선언한」 도구도 실린다(prompt.go
	// looksOnlyReads) — 그 둘이 갈리면 모델은 목록에서 본 도구를 부르고 여기서 거절당한다. 실측(2026-09-07):
	// 광고만 고쳤더니 워드 컴패니언이 list_paragraphs 를 불러 "tool not permitted for agent looking" 을 받았다.
	if t, ok := a.tools.Get(tc.Name); ok && roleAllowed && looksOnlyReads(agent, t) {
		return false
	}
	msg := "tool not permitted for agent " + agent.Name + " — this call did nothing."
	var names []string
	for _, spec := range a.sessionToolSpecs(s.ID, agent) {
		names = append(names, spec.Name)
	}
	if len(names) > 0 {
		msg += " " + agent.Name + " may call: " + strings.Join(names, ", ") + "."
	}
	msg += " Retrying " + tc.Name + " will be refused the same way. Use one of the tools above, or " +
		"if none of them can do this, say so in your reply and continue with what you can."
	a.appendToolResult(ctx, s.ID, actor, toolMsgID, tc.CallID, msg, true)
	return true
}

// dangerGated reports whether a tool needs approval before it runs: prompted under ask/auto,
// refused under deny, waved through under allow.
//
// Two sources, because the set is not fixed at startup. The configured map covers the built-ins
// (and anything cmd wires in). An MCP tool is danger-gated BY CONSTRUCTION, read off the
// `mcp__<server>__<tool>` namespace the manager enforces: the set of MCP tools changes while the
// process runs (a server registered by a plugin, one that dies mid-session), so a map filled at
// startup cannot know them — and it didn't, which meant every MCP tool ran without a prompt in
// every mode, `deny` included, while EXTENDING promised the opposite. An external tool is a
// process this binary did not write doing whatever it does; "ask first" is the only default that
// matches what the mode names mean.
func (a *App) dangerGated(name string) bool {
	return a.cfg.DangerTools[name] || strings.HasPrefix(name, "mcp__")
}

// gatePermission applies the guardrail policy (a hard deny blocks regardless of mode) and
// prompts for dangerous or policy-forced tool calls, recording the PermissionDecided fact.
// Returns true to stop (policy deny, or the user denied the prompt).
func (a *App) gatePermission(ctx context.Context, sid session.SessionID, actor event.Actor, tc *session.ToolCall, toolMsgID string) bool {
	verdict, reason := a.policy.Decide(tc.Name, tc.Args)
	if verdict == "deny" {
		dd, _ := json.Marshal(event.PermissionDecidedData{CallID: tc.CallID, Decision: "deny", Origin: "policy", Reason: reason})
		a.appendBestEffort(context.WithoutCancel(ctx), sid, event.TypePermissionDecided, actor, dd)
		a.appendToolResult(context.WithoutCancel(ctx), sid, actor, toolMsgID, tc.CallID, "blocked by policy: "+reason, true)
		return true
	}
	forcePrompt := verdict == "ask"
	if !forcePrompt {
		reason = "" // routine danger-tool confirmation, not a policy hit
	}
	// A call recovery left uncertain is not repeated on the model's say-so: the same call goes to
	// the person whatever the mode, and with no person to ask it is refused, not re-run.
	if why := a.uncertainRepeat(ctx, sid, tc); why != "" {
		if !a.cfg.Interactive {
			dd, _ := json.Marshal(event.PermissionDecidedData{CallID: tc.CallID, Decision: "deny", Origin: "recovery", Reason: why})
			a.appendBestEffort(context.WithoutCancel(ctx), sid, event.TypePermissionDecided, actor, dd)
			a.appendToolResult(context.WithoutCancel(ctx), sid, actor, toolMsgID, tc.CallID, "not run: "+why+". There is no one here to approve it", true)
			return true
		}
		forcePrompt, reason = true, why
		ctx = asRepeat(ctx)
	}
	// A call a tool's script asked for passes this same gate: the script runs for the conversation
	// it was called from, so its calls follow that conversation's mode and grants (permissionHome).
	// A scanner-forced "ask" (a destructive invocation, an egress command, a pipe-to-shell, a
	// secret-path reference) is NOT waived by an allow rule. An allow rule pre-approves a program
	// for ordinary use — `bash(git:*)` trusts git — but "git status && rm -rf build" both matches
	// that rule (it begins "git ") AND carries a destructive tail the scanner flagged, and a broad
	// prefix rule persisted from one benign approval must not become a standing waiver for the
	// dangerous invocation chained after it. So forcePrompt prompts regardless of the rule; the
	// rule only skips the prompt for a routine danger-tool call the scanner did not flag.
	if forcePrompt || (a.dangerGated(tc.Name) && !a.policy.AllowedByRule(tc.Name, tc.Args)) {
		outcome := permissionOutcome{}
		allowed := a.requestPermission(ctx, sid, actor, tc, forcePrompt, reason, &outcome)
		decision := "allow"
		if !allowed {
			decision = "deny"
		}
		dd, _ := json.Marshal(event.PermissionDecidedData{CallID: tc.CallID, Decision: decision, Origin: outcome.Origin, Reason: outcome.Reason})
		a.appendBestEffort(context.WithoutCancel(ctx), sid, event.TypePermissionDecided, actor, dd)
		if !allowed {
			a.appendToolResult(context.WithoutCancel(ctx), sid, actor, toolMsgID, tc.CallID, outcome.Reason, true)
			return true
		}
	}
	return false
}

// denyReason explains a permission denial to the agent as its tool result. In a
// headless run there is no human to say "no": requestPermission denied the call
// categorically because the permission mode (ask/auto/deny) cannot approve a
// dangerous/forced tool with no interactive prompt. Reporting that as "denied by
// user" is a lie that invites a pointless retry — the agent re-issues the same call,
// gets denied again, and flails. So name the real cause and tell it not to retry.
// Interactive calls use permissionOutcome at the gate; this legacy fallback
// remains for callers without a recorded outcome.
func (a *App) denyReason(tool string) string {
	if a.cfg.Interactive {
		return "denied by user"
	}
	return fmt.Sprintf(
		"%s is unavailable in this headless run: permission mode %q cannot approve it with no interactive prompt. "+
			"Do not retry this tool — continue without it, or stop and report that it could not be run and why. "+
			"(The operator can re-run with --permission allow to enable it.)",
		tool, a.Permission())
}

// readOnlyPaths is what stays read-only inside whatever the sandbox makes writable.
//
// The transcript, and only the transcript so far. Everything else magi owns is either outside the
// writable set already (the config dir) or is the workspace itself, which is the point.
func readOnlyPaths(cfg Config) []string {
	if cfg.StoreDir == "" {
		return nil
	}
	return []string{cfg.StoreDir}
}

// gatePreHooks runs PreToolUse hooks, which can block execution (e.g. protect paths).
// Returns true to stop.
func (a *App) gatePreHooks(ctx context.Context, s session.Session, actor event.Actor, tc *session.ToolCall, toolMsgID string) bool {
	// Trimmed like every other consumer of this path: the pre-hook must not be the one place
	// a padded path survives (post-hook and the guard already see it trimmed).
	if block := a.runPreToolHooks(ctx, s.Workdir, tc.Name, strings.TrimSpace(pathArg(tc.Args))); block != "" {
		a.appendToolResult(ctx, s.ID, actor, toolMsgID, tc.CallID, "blocked by hook: "+block, true)
		return true
	}
	return false
}

// gateStaleAnchor refuses an `at`/`to` edit whose anchored line no longer holds what the agent was
// shown. Returns true to stop.
//
// The anchored edit path is the one place a tool call names a location without naming its content:
// `old`/`new` is checked by construction (the string has to match), and `at`/`to` is checked only
// for being in range. So an edit that shifted the line count — the agent's own previous edit, a
// post-edit formatter, anything — leaves every later anchor pointing one place and meaning another,
// and the write lands silently on the wrong line.
//
// It fires only where magi has a record of that exact line (see runGuard.shownLines), so a file the
// agent never read is not refused; it is simply unguarded, as it was before.
func (a *App) gateStaleAnchor(ctx context.Context, s session.Session, actor event.Actor, tc *session.ToolCall, guard *runGuard, toolMsgID string) bool {
	if guard == nil || tc.Name != "edit" {
		return false
	}
	var ea struct {
		Path string `json:"path"`
		At   any    `json:"at"`
	}
	// Tolerant on purpose, like every other reader of a model's arguments here: "540.0" is as
	// common as 540, and a strict parse would drop the guard rather than the call.
	//
	// Read with a local helper rather than the tool layer's FlexInt: this is `internal/app`, and
	// importing an adapter for a three-line conversion is the coupling boundaries_test freezes.
	if json.Unmarshal(tc.Args, &ea) != nil || ea.Path == "" {
		return false
	}
	at := looseInt(ea.At)
	if at <= 0 {
		return false
	}
	abs := ea.Path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(s.Workdir, abs)
	}
	current, err := os.ReadFile(abs)
	if err != nil {
		return false // the tool reports a missing/unreadable file in its own words
	}
	if !guard.anchorDrifted(relForChange(s.Workdir, ea.Path), at, string(current)) {
		return false
	}
	a.appendToolResult(ctx, s.ID, actor, toolMsgID, tc.CallID,
		fmt.Sprintf("line %d of %s is not the line you read — the file changed after that read "+
			"(an earlier edit, a formatter, or something outside this turn). Re-read the file and "+
			"anchor to the line numbers it returns; editing this anchor now would write to the "+
			"wrong line.", at, ea.Path), true)
	return true
}

// ToolObservation associates a completion with the dispatch that scheduled it.
type ToolObservation struct {
	RoutineRole                      port.RoutineRole
	JobOutcome                       string
	ElapsedMS                        int64
	ResultBytes                      int
	InventoryRead, InventoryProduced string // workspace-scoped identities for the observed inventory edge
	InventoryItems                   string // transient input for matching literal pipeline stage operands
	AuthoredModel                    string // single, top-level model-authored call
	AuthoredTokens                   int    // output usage of the tool-only response, zero when unknown
	ResponseID                       string // the model response that wrote this call, shared by all of its calls
	ResponseTokens                   int    // that response's output usage, zero when unknown

	InputRefs, OutputRefs string // digests of opaque identifiers for in-turn dataflow
	JobRef                string // daemon-scoped digest of a job issued by bash or referenced by a consumer
	GlobItems             string // JSON array of workspace-salted path digests, only for a bounded successful glob
	CallID                string
	ParallelBatch         string
	ParallelSize          int
	OrderKnown            bool
	Background            bool // this result acknowledges launch; the work may still be running
}

var observedRef = regexp.MustCompile(`\b(?:[[:xdigit:]]{7,64}|[A-Za-z][A-Za-z0-9_./-]{2,62}[0-9][A-Za-z0-9_./-]*)\b`)

// Keep only bounded, workspace-scoped digests. A reference already supplied in
// this call is not evidence that a later consumer learned it from this output.
func observedCallRefs(workdir string, args, output json.RawMessage) (string, string) {
	seen := map[string]bool{}
	collect := func(text string) string {
		var ids []string
		add := func(v string) {
			if len(v) < 4 || len(v) > 200 || strings.HasPrefix(v, "-") || seen[v] || len(ids) >= 96 {
				return
			}
			seen[v] = true
			digest := sha256.Sum256([]byte(workdir + "\x00result reference\x00" + v))
			ids = append(ids, fmt.Sprintf("%x", digest[:10]))
		}
		var parsed any
		if trimmed := strings.TrimSpace(text); (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Unmarshal([]byte(trimmed), &parsed) == nil {
			var walk func(any, int)
			walk = func(v any, depth int) {
				if depth > 6 || len(ids) >= 96 {
					return
				}
				switch x := v.(type) {
				case string:
					if !strings.ContainsAny(x, " \t\r\n") {
						add(x)
					}
				case []any:
					for i := 0; i < len(x) && i < 32; i++ {
						walk(x[i], depth+1)
					}
				case map[string]any:
					for _, val := range x {
						walk(val, depth+1)
					}
				}
			}
			walk(parsed, 0)
		}
		for _, v := range observedRef.FindAllString(text[:min(len(text), 32768)], 96) {
			add(v)
		}
		return strings.Join(ids, " ")
	}
	inputs := collect(string(args))
	return inputs, collect(resultText(output))
}

// Background job numbers restart with the daemon.
var jobObserverSalt = rand.Text()

func observedJobRef(role port.RoutineRole, args json.RawMessage, res session.ToolResult) string {
	if res.IsError {
		return ""
	}
	var id string
	switch role {
	case port.JobLaunch:
		if res.Background {
			id = res.BackgroundJobID
		}
	case port.JobWait, port.JobOutput:
		var input struct{ Job, ID string }
		if json.Unmarshal(args, &input) != nil {
			return ""
		}
		if role == port.JobWait {
			id = strings.TrimSpace(input.Job)
		} else {
			id = input.ID
		}
	}
	if id == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(jobObserverSalt+"\x00"+id)))
}

// The observer only needs to correlate results with later read paths.
func observedGlobItems(workdir string, res session.ToolResult) string {
	return observedSearchItems(workdir, "glob", res)
}

func observedSearchItems(workdir, tool string, res session.ToolResult) string {
	if res.IsError || res.Background {
		return ""
	}
	paths := port.SearchFiles(tool, res.Content)
	if len(paths) < 2 {
		return ""
	}
	for i, path := range paths {
		paths[i] = fmt.Sprintf("%x", sha256.Sum256([]byte(workdir+"\x00"+path)))
	}
	encoded, _ := json.Marshal(paths)
	return string(encoded)
}

type toolDispatchKey struct{}

type toolDispatch struct {
	inventory      string
	consumers      []json.RawMessage // one writer per dispatch index, inspected after the batch joins
	index          int
	grouped        bool
	authoredModel  string
	authoredTokens int
	call           *session.ToolCall
	parallelBatch  string
	parallelSize   int
	responseID     string
	responseTokens int
}

// executeTool runs one tool call (with permission gating) and persists the result.
// turnTask is the user instruction this turn answers. It reaches here for one reason: what an agent
// learns is worth little without what it was doing when it learned it, and the experience store had
// no way to know. See the Propose closure below.
func (a *App) executeTool(ctx context.Context, s session.Session, agent AgentSpec, depth int, actor event.Actor, tc *session.ToolCall, guard *runGuard, turnTask string) {
	a.executeToolLive(ctx, s, agent, depth, actor, tc, guard, turnTask, nil)
}

// The child event log deliberately omits runtime job handles. Pass them
// directly to the script that made the call, without parsing display text.
func (a *App) executeToolLive(ctx context.Context, s session.Session, agent AgentSpec, depth int, actor event.Actor, tc *session.ToolCall, guard *runGuard, turnTask string, live *session.ToolResult) {
	observationStart := time.Now()
	sid := s.ID
	workdir := s.Workdir
	var priorInventory string
	dispatch, _ := ctx.Value(toolDispatchKey{}).(toolDispatch)
	if dispatch.call != tc {
		dispatch = toolDispatch{}
	}
	if tc.Parent == "" && depth == 0 && guard != nil && !dispatch.grouped {
		guard.mu.Lock()
		priorInventory, guard.previousInventory = guard.previousInventory, ""
		guard.mu.Unlock()
	}
	toolMsgID := "m_" + newID()

	// A panic anywhere under one tool call used to end the whole run. Observed live: an off-by-one
	// in the result-truncation path panicked on a bare read, magi exited 2 eight calls into a
	// three-hour task, harbor recorded NonZeroAgentExitCodeError, and the task scored 0 with nothing
	// attempted. One call's bug cost every call that would have followed it.
	//
	// So a crash under a tool becomes that TOOL's failure, not the run's. Two things this must not
	// do. It must not leave the call unanswered — the loop waits on a result, and a call recorded
	// with no result is the same silent nothing that oversized results used to return — so the
	// deferred emit fires only when the normal path did not get that far (resultEmitted). And it
	// must not hide the crash: the agent is handed the panic value verbatim, the top frames go to
	// the run's error stream where the operator sees them, and neither is softened into "the tool
	// failed". A recovered panic is a magi bug that still needs fixing; this only stops it from
	// taking the run's remaining hours with it.
	resultEmitted := false
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		stack := string(debug.Stack())
		a.emitError(ctx, sid, actor, fmt.Sprintf("magi panicked while running tool %q: %v\n%s",
			tc.Name, r, firstFrames(stack, 8)))
		if !resultEmitted {
			a.appendToolResult(ctx, sid, actor, toolMsgID, tc.CallID, fmt.Sprintf(
				"magi crashed while running this call and could not complete it: %v\n\n"+
					"This is a defect in magi, not in what you asked for. The call did not run to "+
					"completion, so nothing here says whether its work happened — check the state "+
					"yourself before assuming either way. A different shape of the same request "+
					"(a narrower range, a smaller batch) may get through.", r), true)
		}
	}()

	// Another harness's name for a tool this one HAS: run it, and say which name is real.
	//
	// Measured across the recorded runs: 134 of 10,580 calls named a tool that does not exist, in
	// 21% of sessions, and the guesses are not confusion about what to do — 91 of them were
	// `todo_write`/`todo`/`todo write` carrying the one argument `todos`, which is `todowrite`
	// spelled the way every other harness spells it. Refusing those cost a round trip each and did
	// not teach: one run made the same `todo_write` call four times over four hours, each answered
	// with the exact name and each followed by the same guess.
	//
	// Resolved HERE, before the gates and the guard, because both key on the name: the allowlist
	// would refuse a name it does not know, and the repeat fingerprint would file two spellings of
	// one call as two different calls. Only nearestToolName's matches are taken — a spelling that
	// normalises to a registered name, or a prefix unique among them — so an ambiguous guess
	// (`recall`, `web`) and one that means nothing here (`run`, 33 calls with mixed arguments) are
	// still refused with the roster. And only to a tool this agent is ALLOWED, so the alias can
	// never route around the allowlist.
	//
	// The tool-call part is already in the log under the model's own spelling, so the record keeps
	// what it actually said; the result says what actually ran.
	aliasedFrom := ""
	if _, known := a.tools.Get(tc.Name); !known {
		var allowed []string
		for _, n := range a.ToolNames() {
			if agent.allows(n) {
				allowed = append(allowed, n)
			}
		}
		if near := nearestToolName(tc.Name, allowed); near != "" {
			if _, ok := a.tools.Get(near); ok {
				aliasedFrom, tc.Name = tc.Name, near
			}
		}
	}

	// The call is RECORDED, not judged. This used to refuse an identical call repeated past a
	// limit, on the theory that a repeat whose outcome cannot change is a loop worth breaking. The
	// theory did not survive being measured: across the recorded runs, the trials magi force-stopped
	// itself produced not one pass, while the trials that ran to the external deadline produced 76.
	// A repeat the model can see in its own context is the model's to break.
	var guardFP string
	var guardNovel bool // this call's first occurrence this epoch (check n==1) — exercise novelty
	if guard != nil {
		_, n, fp := guard.check(tc.Name, tc.Args)
		guardFP = fp
		guardNovel = n == 1
	}

	// Pre-execution gates, run in order — the first that blocks emits its own tool result
	// and stops the call (allowlist → guardrail policy/permission prompt → PreToolUse hooks).
	//
	// Staleness runs FIRST: it is a correctness check, and asking a person to approve an edit magi
	// is about to refuse spends their attention on nothing.
	if a.gateStaleAnchor(ctx, s, actor, tc, guard, toolMsgID) ||
		a.gateIrreversible(ctx, s, actor, tc, guard, toolMsgID) ||
		a.gateAllowlist(ctx, s, agent, depth, actor, tc, toolMsgID) ||
		a.gatePermission(ctx, sid, actor, tc, toolMsgID) ||
		a.gatePreHooks(ctx, s, actor, tc, toolMsgID) {
		return
	}

	// Tool-env callbacks. Route a mid-turn user interjection — top level only, since the user
	// steers the agent they are talking to. The tool has already validated
	// action ∈ {queue,redirect,append}; this records the signal for the loop to drain and apply
	// at its next step.
	hooks := a.spawnFnFor(depth, s, actor, tc.CallID, tc.Name)
	if hooks.Spawn != nil && tc.Name == "explore" {
		spawn := hooks.Spawn
		hooks.Spawn = func(ctx context.Context, spec port.SpawnSpec) (port.SpawnResult, error) {
			if spec.Reader != nil {
				if err := validateReaderCaller(agent, tc, spec.Tools); err != nil {
					return port.SpawnResult{}, err
				}
			}
			return spawn(ctx, spec)
		}
	}
	if hooks.Close != nil {
		defer hooks.Close()
	}
	var expectFn func(port.Elsewhere) error
	var routeInterjectionFn func(action, reason, requestID string) error
	if depth == 0 {
		expectFn = func(e port.Elsewhere) error { return a.Expect(sid, actor, e) }
		routeInterjectionFn = func(action, reason, requestID string) error {
			if !a.hasPendingInterject(sid) {
				return fmt.Errorf("there is no queued interjection to route right now")
			}
			a.signalTurnControl(sid, func(tc *turnControl) {
				tc.route = action
				tc.routeID = requestID
				if reason != "" {
					tc.reason = reason
				}
			})
			return nil
		}
	}
	tool, ok := a.tools.Get(tc.Name)
	if !ok {
		// A bare "unknown tool" reply gets retried verbatim: models carry other harnesses' tool
		// names as priors and, told only that the name is unknown, guess the same name again —
		// observed 4 identical todo_write calls in one run, each a full round trip on a slow model.
		// Name the roster, and when the guess differs from a REGISTERED tool only in separators,
		// say which one it meant: that converts the rejection into a correct next call.
		//
		// The message used to append "there is no todo/plan tool" unconditionally, which was false
		// whenever todowrite was registered — and it was, so the same reply both listed todowrite
		// and denied it existed. Derive everything from the roster instead of asserting it.
		names := a.ToolNames()
		msg := "unknown tool: " + tc.Name + "."
		if near := nearestToolName(tc.Name, names); near != "" {
			msg += " Did you mean `" + near + "`? (that is the exact registered name)"
		}
		msg += " Available tools: " + strings.Join(names, ", ")
		a.appendToolResult(ctx, sid, actor, toolMsgID, tc.CallID, msg, true)
		return
	}
	// An argument the tool does not declare is dropped by encoding/json without a word, so the
	// tool answers a DIFFERENT question than the one asked and returns it in the ordinary shape
	// of an answer — neither the model nor magi can tell. This is the same defect as the unknown
	// tool name handled above, one level down, and it is not hypothetical: across the recorded
	// runs 387 of 25291 calls carried a key the tool never declared, and almost all of them were
	// a real loss (`ignore_case` on a search, a todo list written EMPTY because the key arrived
	// as `.todos`, another harness's `file_path` on a write).
	//
	// The two shapes need different answers, so they are separated by the same normalization the
	// unknown-tool path uses. A key that is a DECLARED key up to case and separators is a
	// misspelling: the model meant to pass it, so running without it silently discards an
	// argument it is relying on — refuse and name the real key. A key that matches nothing is a
	// capability the tool does not have; refusing those would break calls that work today (the
	// single largest group is a harmless `description` on bash), so let the call run and say
	// plainly what was ignored.
	misspelled, ignored, declared := unknownToolArgs(tool.Schema(), tc.Args)
	if len(misspelled) > 0 {
		a.appendToolResult(ctx, sid, actor, toolMsgID, tc.CallID,
			"not run — "+tc.Name+" has no argument "+quoteJoin(argKeys(misspelled))+". "+
				renamesFor(misspelled)+" Nothing was dropped silently: re-issue the call with the "+
				"correct name(s). "+tc.Name+" accepts: "+strings.Join(declared, ", "), true)
		return
	}
	// For a file edit, snapshot the file's content BEFORE the tool runs so the council can
	// be shown the agent's actual before→after change (reconstructed from its own tools).
	var changeBefore, changePath string
	var changeReadable, changeExisted bool
	if touch, ok := a.touchesFile(tc.Name, tc.Args); guard != nil && ok && touch.writes {
		changePath = touch.path
		if changePath != "" {
			changeBefore, changeReadable = readForChange(workdir, changePath)
			// …and whether it was THERE, which the content cannot say. An absent file and an empty
			// one both read as "", and so does a file too large to snapshot (readForChange refuses
			// past its cap, because a part of a file is not the file). The bash path has taken this
			// stat from the beginning, with that reason written beside it; the file-tool path asked
			// the content instead, so every write to a file over the cap was recorded as "this run
			// created it". The one reader of that record is the gate on irreversible commands,
			// which lets a run delete what it made — so a big file magi merely EDITED could be
			// deleted without the question being asked.
			changeExisted = pathExists(workdir, changePath)
		}
		// Journal it for a child, before the call runs. This is the only moment the pre-touch state
		// exists, and a loop that wants to put a failed round back has nothing else to go on.
		if depth > 0 && changePath != "" {
			a.journalFor(sid, workdir).note(relForChange(workdir, changePath),
				changeBefore, changeReadable, changeExisted)
		}
	}
	// The same snapshot for a bash mutation, whose destination has to be read out of the command
	// text (bashWritePaths) because bash carries no path argument. It gives the bash path the
	// content-level self-revert check that write/edit already have — see the retraction below.
	var bashChanges []bashChange
	if guard != nil && tc.Name == "bash" {
		var ba struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(tc.Args, &ba) == nil {
			// One entry per DESTINATION, not per redirect. A command that writes the same path
			// twice (`printf … > f && printf … >> f`, or a heredoc re-run in one line) produced two
			// entries, and the self-revert check below appended its note once per entry — observed
			// live: "this write left the file byte-for-byte as it already was" printed twice in a
			// single tool result. The second copy says nothing the first did not.
			seen := map[string]bool{}
			for _, p := range bashWritePaths(ba.Command) {
				if seen[p] {
					continue
				}
				seen[p] = true
				before, ok := readForChange(workdir, p)
				// Existence, not just content: an absent path and an empty one both read as "",
				// and the difference between them is the difference between a command that
				// created or deleted something and one that did nothing at all.
				existed := pathExists(workdir, p)
				bashChanges = append(bashChanges, bashChange{
					path: p, before: before, readable: ok, existedBefore: existed})
				// Same journal, for the destinations a bash command names. This is what covers the
				// mutations write/edit never sees — a redirect, an `mv`, an `rm`.
				if depth > 0 {
					a.journalFor(sid, workdir).note(relForChange(workdir, p), before, ok, existed)
				}
			}
		}
	}
	// A move or a delete takes a path AWAY, and bashWritePaths names destinations — so the file
	// that is now missing appears nowhere. Journal those too, or a restore puts back everything the
	// child wrote and none of what it removed.
	if depth > 0 && guard != nil && tc.Name == "bash" {
		var ba struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(tc.Args, &ba) == nil {
			for _, p := range bashMoveSources(ba.Command) {
				before, ok := readForChange(workdir, p)
				a.journalFor(sid, workdir).note(relForChange(workdir, p), before, ok, pathExists(workdir, p))
			}
		}
	}
	// Mark a tool as in flight so the stall watchdog does not kill a child that is
	// legitimately blocked in a long, silent tool (e.g. a multi-minute bash). Held
	// through the rest of executeTool (result append / council eval), which is short.
	a.enterTool(sid)
	defer a.leaveTool(sid)
	scratch := a.scratchFor(sid)
	// An isolated child's sandbox loses the SHARED temp trees and keeps only this scratch: /tmp is
	// world-shared and the per-user temp tree holds every sibling's clone — observed live, a
	// child's `echo … > /tmp/…` sailed through the seatbelt on the strength of the general temp
	// allowance. bash points TMPDIR here already, so tooling inside the child keeps working.
	isolatedTemp := ""
	if a.sandboxOverridden(sid) {
		isolatedTemp = scratch.tmpDir()
	}
	// About to run for real — past the gates AND past the refusals for an unknown tool or a
	// misspelled argument. Held here rather than earlier because the note rides the RESULT, and
	// those refusals return before there is one: a call refused for a camelCase key left a link
	// on disk and said nothing, and the corrected retry then found the file already held and said
	// nothing either. A rescue the model cannot see is a rescue it cannot undo.
	rescued := ""
	if confinedEdit(tc.Name) && !recoverableTree(s.Workdir) {
		// The same way back, for the other way a file is lost. An edit replaces the contents and
		// there is no object store to read the old ones out of, so they are held by a second name
		// before the write — and the model is told where, because a rescue it cannot see is one
		// it cannot undo.
		a.mu.Lock()
		turn := a.stateLocked(sid).turnStart
		a.mu.Unlock()
		if turn.IsZero() {
			turn = time.Now()
		}
		var mineNow func(string) bool
		if guard != nil {
			mineNow = guard.didCreate
		}
		if where, kept, _ := keepBeforeEditing(s.Workdir, strings.TrimSpace(pathArg(tc.Args)), turn, mineNow); kept {
			rescued = "\n\n[this workspace has no git history, so what this file held before this " +
				"turn's first edit is kept at " + where + " — copy it back to undo the edits made " +
				"here. It is a second name for the same storage, so a command that rewrites the " +
				"file IN PLACE (sed -i, >>, truncate) changes it too; magi's own edits replace the " +
				"file and leave it intact.]"
		}
	}

	var verification []loadedExperience
	if runner, ok := tool.(port.ForegroundProcessTool); guard != nil && ok && runner.ObservesProcessExit() {
		verification = guard.experience.before(tc)
	}
	// Written before the tool runs, through the log's synced append: after a crash, a call with
	// this fact and no result may have done its work, and recovery hands it to the person rather
	// than running it again; a call without it never started. A start that cannot be written is
	// not run: after a crash nobody could tell whether it had.
	startFact, serr := json.Marshal(event.ToolStartedData{CallID: tc.CallID, Tool: tc.Name})
	if serr == nil {
		serr = a.appendFact(ctx, sid, event.TypeToolStarted, actor, startFact)
	}
	if serr != nil {
		a.appendToolResult(ctx, sid, actor, toolMsgID, tc.CallID,
			"not run — magi could not record that "+tc.Name+" was starting ("+serr.Error()+"), "+
				"and a call it could not account for after a crash is not started", true)
		return
	}
	var background <-chan port.BackgroundCompletion
	var finishBackground func()
	var cancelBackground context.CancelFunc
	ready := make(chan struct{})
	defer func() {
		if finishBackground != nil {
			// The launch never reached the completion observer. Cancel before releasing the worker.
			cancelBackground()
			close(ready)
			<-background
			a.backgroundMu.Lock()
			delete(a.backgroundOwned, string(sid)+"/"+tc.CallID)
			a.backgroundMu.Unlock()
			finishBackground()
		}
	}()
	observeBackground := func(done <-chan port.BackgroundCompletion) {
		background = done
		a.backgroundMu.Lock()
		if a.backgroundOwned == nil {
			a.backgroundOwned = map[string]backgroundKind{}
		}
		a.backgroundOwned[string(sid)+"/"+tc.CallID] = backgroundJob
		a.backgroundMu.Unlock()
	}
	var startBackground func(func(context.Context) port.BackgroundCompletion) error
	if depth == 0 && tc.Parent == "" && !agent.isolated() {
		startBackground = func(work func(context.Context) port.BackgroundCompletion) error {
			if background != nil {
				return fmt.Errorf("this call already started background work")
			}
			done, cancel, finish, err := a.startToolBackground(ctx, sid, tc.CallID, ready, work)
			if err != nil {
				return err
			}
			finishBackground, cancelBackground = finish, cancel
			observeBackground(done)
			return nil
		}
	}
	var innerCalls int32
	innerSlots := make(chan struct{}, max(1, a.cfg.MaxParallelChildren))
	// The children this call drove itself (OpenChild), named on its result like spawned ones.
	var opened []string
	var openedMu sync.Mutex
	var fileExperiment func(context.Context, map[string]string, func(port.FileExperimentCall)) (map[string]string, error)
	if runner, ok := a.tools.(port.FileExperimentRunner); ok {
		fileExperiment = func(ctx context.Context, files map[string]string, run func(port.FileExperimentCall)) (map[string]string, error) {
			return runner.FileExperiment(ctx, files, func(name string, args json.RawMessage) (string, string) {
				return a.policy.decideFixturePath(workdir, name, args)
			}, run)
		}
	}
	// Script children have no model turn of their own. Relay waits and
	// follow-up job tools to the conversation that can use them.
	conversation := sid
	if tc.Parent != "" {
		a.mu.Lock()
		if parent := a.stateLocked(sid).relayParent; parent != "" {
			conversation = parent
		}
		a.mu.Unlock()
	}
	res, err := tool.Execute(ctx, tc.Args, port.ToolEnv{
		RoutineRole: func(name string) port.RoutineRole {
			t, _ := a.tools.Get(name)
			return port.ToolMetaOf(t).RoutineRole
		},
		FileExperiment: fileExperiment,
		ExploreComparison: func(ctx context.Context, run func(context.Context, port.ExploreComparison)) error {
			return a.exploreComparison(ctx, workdir, run)
		},
		CallTool: func(cctx context.Context, name string, args json.RawMessage) (session.ToolResult, error) {
			return a.callInner(cctx, s, agent, depth, actor, tc, guard, turnTask, &innerCalls, innerSlots, name, args)
		},
		ParallelToolSafe: func(name string) bool {
			return a.innerParallelSafe(name)
		},
		OpenChild: func(cctx context.Context, label string) (port.ChildRun, error) {
			return a.openChild(cctx, s, agent, depth, actor, tc, guard, turnTask, &innerCalls, innerSlots, label, func(line string) {
				openedMu.Lock()
				opened = append(opened, line)
				openedMu.Unlock()
			})
		},
		PromptArrived:     func() <-chan struct{} { return a.promptArrived(conversation) },
		ObserveBackground: observeBackground,
		StartBackground:   startBackground,
		SessionID:         sid,
		ChildSession:      depth > 0,
		Workdir:           workdir,
		ScratchLogs:       scratch.logsDir(),
		ScratchTmp:        scratch.tmpDir(),
		Platform:          a.plat,
		EmitProgress:      func(text string) { a.emitToolProgress(sid, actor, tc.CallID, tc.Name, text) },
		EmitStages: func(text string, stages []event.ProgressStage) {
			a.emitToolStages(sid, actor, tc.CallID, tc.Name, text, stages)
		},
		// Only at depth 0. A child has no Spawn, so a child cannot spawn — recursion is impossible
		// by construction rather than bounded by a depth counter somebody has to remember to check.
		Spawn: hooks.Spawn,
		// Paired with Spawn and scoped to the same tool call: it answers only for children this
		// call started, so a plugin cannot read a session it did not create.
		ChildSteps: hooks.Steps,
		TurnSteps:  func(c context.Context) ([]port.ChildStep, error) { return a.turnSteps(c, sid) },
		// Same scope again: a call can only put back a child it started.
		RestoreChild: hooks.Restore,
		MergeChild:   hooks.Merge,
		Council: func(cctx context.Context, question string, complete bool, reportReady bool) (string, error) {
			return a.councilToolAdvice(cctx, s, guardChanges(guard), guardEpoch(guard), question, complete, reportReady, a.askUserFn(cctx, s, depth, tc))
		},
		RouteInterjection: routeInterjectionFn,
		AskUser:           a.askUserFn(ctx, s, depth, tc),
		Approve: func(reason string, detail json.RawMessage) (bool, error) {
			return a.approveForTool(ctx, sid, actor, tc, reason, detail), nil
		},
		SetTodos:    func(td []session.Todo) { a.putTodos(ctx, sid, actor, td) },
		SetLabels:   func(ls []string) { a.putLabels(ctx, sid, actor, ls) },
		NoteForTurn: func(t string) error { return a.noteForTurn(sid, t) },
		Propose:     a.proposeFn(ctx, sid, turnTask),
		LoadSkill: func(name string) (string, bool) {
			body, ok := a.skillBody(s.Workdir, name)
			if ok && guard != nil {
				body = guard.experience.load(ctx, name, body)
			}
			return body, ok
		},
		SearchSkills: func(query string) []port.Skill {
			return a.searchSkills(s.Workdir, query, 20)
		},
		LoadTools: func(names []string, query string) (string, error) {
			return a.loadDeferredTools(sid, agent, names, query)
		},
		Recall: func(query string) (string, error) {
			// Budget/dedupe is applied inside recallContext, keyed on the RESOLVED topic
			// (so two phrasings of one topic don't both spend it, and a miss is free).
			return a.recallContext(ctx, sid, query, guard)
		},
		RecallMemory: func(q string) (string, error) {
			out, err := a.recallMemoryFn(ctx, agent, guardExperience(guard))(q)
			if depth == 0 {
				a.mu.Lock()
				st := a.stateLocked(sid)
				st.memoryPulls++
				if err == nil && out != "" {
					st.memoryHits++
				}
				a.mu.Unlock()
			}
			return out, err
		},
		CodingTask: func(c context.Context, raw json.RawMessage) (string, error) { return a.codingTask(c, workdir, raw) },
		WikiAdvise: func(page string) string { return a.wikiNeighborNote(ctx, page) },
		Schedule: func(c port.ScheduleChange) (string, error) {
			return a.EditSchedule(s.Workdir, c)
		},
		// Only at depth 0, and for the same reason Spawn is. A child handing work to a companion
		// would put the answer into the CHILD's conversation, which ends when the child does — so
		// the reply would be written into a transcript nobody reads again.
		Expect: expectFn,
		SearchSessions: func(query, open string) (string, error) {
			if open != "" {
				return a.OpenTurn(ctx, open)
			}
			return a.SearchSessions(ctx, s.Workdir, query)
		},
		// AllowNet ties network egress to the APPROVAL axis: permission=allow means full trust
		// (the headless/bench posture), so the OS sandbox must not hard-block the network — a
		// confined mode still confines the FILESYSTEM, but ssh/curl/apt/pip work. Without this a
		// benchmark run silently loses network the moment a container has bwrap/sandbox-exec, and
		// subagents (same execute path) inherit it too.
		Checkpoint: a.checkpointFn(depth, s),
		Sandbox: port.SandboxSpec{Mode: a.sandboxModeFor(sid), Workdir: workdir, AllowNet: !agent.isolated() && a.cfg.Permission == "allow",
			ReadOnly: trialReadOnlyPaths(a.cfg, workdir, agent.isolated()), TempDir: isolatedTemp, StrictWrites: agent.isolated()},
	})
	// Cut by the process shutting down while it ran: the same uncertainty a crash leaves, so the
	// same answer startup recovery gives — it may have run, it was not run again, the person decides.
	// What it returned when stopped is kept below that, for whoever checks its effect.
	if ctx.Err() != nil && a.cutByShutdown(sid) {
		got := ""
		if err != nil {
			got = err.Error()
		} else if json.Unmarshal(res.Content, &got) != nil {
			got = string(res.Content)
		}
		a.noteShutdownCut(sid, tc.CallID)
		resultEmitted = true
		text := string(capToolResult([]byte(fmt.Sprintf(
			"interrupted: magi shut down while %s was running; it may have run, in part or in full. "+
				"It was not run again — check its effect before continuing.\n\n[what it returned when stopped]\n%s", tc.Name, got))))
		if err := a.appendCutResult(context.WithoutCancel(ctx), sid, actor, toolMsgID, tc.CallID, text); err != nil {
			a.noteShutdownUnsaved(sid)
		}
		return
	}
	if err != nil {
		resultEmitted = true
		rawErr := []byte(err.Error())
		rawErrJSON, _ := json.Marshal(err.Error())
		cappedErrJSON := a.capAndStoreToolResult(sid, tc.Name, tc.CallID, rawErrJSON)
		var digest string
		if !bytes.Equal(rawErrJSON, cappedErrJSON) {
			sum := sha256.Sum256(rawErr)
			digest = fmt.Sprintf("%x", sum)
		}
		var errText string
		if json.Unmarshal(cappedErrJSON, &errText) != nil {
			errText = string(cappedErrJSON)
		}
		c, _ := json.Marshal(errText)
		a.appendPart(ctx, sid, actor, toolMsgID, session.RoleTool, session.Part{
			ID:   "p_" + newID(),
			Kind: session.PartToolResult,
			ToolResult: &session.ToolResult{
				CallID:        tc.CallID,
				Content:       c,
				ContentSHA256: digest,
				IsError:       true,
			},
		})
		return
	}
	res.CallID = tc.CallID
	if tc.Name == "bash" && !res.IsError && res.Background {
		if res.BackgroundService && background != nil {
			a.backgroundMu.Lock()
			a.backgroundOwned[string(sid)+"/"+tc.CallID] = backgroundService
			a.backgroundMu.Unlock()
		}
		a.activateTools(conversation, []string{"bash_output", "bash_input", "bash_kill", "wait_for"})
	}
	var producedInventory string
	if tc.Parent == "" && depth == 0 && !agent.isolated() && guard != nil {
		if planner, ok := a.cfg.Observer.(inventoryRoutinePlanner); ok {
			inventory := ""
			eligible := !dispatch.grouped && !res.IsError && !res.Background && ctx.Err() == nil
			if eligible {
				inventory = resultInventory(tc.Name, tc.Args, res)
				producedInventory = inventory
			}
			if !dispatch.grouped {
				guard.mu.Lock()
				guard.previousInventory = inventory
				guard.mu.Unlock()
			} else if tc.Name == "bash" && !res.IsError && !res.Background && len(dispatch.consumers) > 0 {
				dispatch.consumers[dispatch.index] = tc.Args
			}
			if eligible && priorInventory != "" && tc.Name == "bash" {
				planner.InventoryRoutine(workdir, priorInventory, string(tc.Args))
			}
			if inventory != "" {
				res.Content = appendInventoryResult(res.Content, planner, guard, workdir, inventory, func(plan json.RawMessage) (session.ToolResult, error) {
					return a.callInner(ctx, s, agent, depth, actor, tc, guard, turnTask, &innerCalls, innerSlots, "run_routine", plan)
				})
			}
		}
	}
	// Cap a single tool result so one giant output (e.g. reading a 500KB file) can't blow
	// the model's context window past what compaction can recover (compaction can't summarize
	// a result that's still in the recent, un-compacted window). Truncate the raw output here,
	// before diagnostics are appended, so the agent is told to narrow its read/command.
	rawContent := res.Content
	res.Content = a.capAndStoreToolResult(sid, tc.Name, tc.CallID, res.Content)
	if !bytes.Equal(rawContent, res.Content) {
		sum := sha256.Sum256(rawContent)
		res.ContentSHA256 = fmt.Sprintf("%x", sum)
	}
	// Ran under a name the model does not use. Silence here would be a side effect it cannot see:
	// the call worked, so nothing in the result would say the name was wrong, and the next call
	// spells it wrong again. Naming it is the whole reason this is an alias and not a rename.
	if rescued != "" {
		res.Content = appendToContent(res.Content, rescued)
	}
	if aliasedFrom != "" {
		res.Content = appendToContent(res.Content, "\n\n[note: there is no `"+aliasedFrom+
			"` tool here — this ran `"+tc.Name+"`, which is the exact registered name. Use that one.]")
	}
	// What the children this call spawned actually said, onto the call's own result.
	//
	// Onto the RESULT rather than into an event of its own: the context is rebuilt from prompts and
	// parts (reconstruct.go), so a new event type would draw in the transcript and never reach the
	// model — the one place it has to reach. And onto this result rather than beside it, because a
	// second result for one call id is not a thing the wire can say.
	//
	// magi records it rather than trusting the tool to: a plugin is handed the child's text and its
	// session id (bridge.go) and may return a sentence, a summary, or nothing at all. What the
	// parent's log does not hold, the parent's next turn cannot read.
	if hooks.Report != nil {
		if acct := hooks.Report(); acct != "" {
			res.Content = appendToContent(res.Content, "\n\n"+acct)
		}
	}
	openedMu.Lock()
	if len(opened) > 0 {
		res.Content = appendToContent(res.Content, "\n\n"+strings.Join(opened, "\n"))
	}
	openedMu.Unlock()
	// The tool's OWN success, before post-edit diagnostics/hooks below flip IsError: a write
	// that landed but fails gofmt/a hook still changed the file, and the council must see
	// that (broken) change — so change capture keys off this, not the post-diagnostics flag.
	toolOK := !res.IsError
	if guard != nil {
		guard.noteOutcome(tc.CallID, toolOK)
	}

	// An unrecognized argument that is not a misspelling ran anyway (see the dispatch check), so
	// the result answers a narrower question than the model asked. Say which part of the call was
	// not honored, on the same result, so the correction arrives with the evidence it explains.
	if len(ignored) > 0 {
		// Two different things happened and they need two different sentences. When the call
		// SUCCEEDED, the result is real and merely narrower than what was asked for. When it
		// FAILED, there is no narrower result to disclaim — and the old wording said there was.
		//
		// Measured live (extract-elf, 2026-08-01): `write{file_name, content}` came back as
		// "path is required" followed by "the call ran WITHOUT it, so this result does not
		// reflect it". The two halves contradict each other, and the second one reads as a write
		// that happened. Dropping the argument is often WHY the call failed — here file_name was
		// the misspelling that left path missing — so the honest sentence connects them.
		outcome := "the call ran WITHOUT it, so this result does not reflect it"
		if res.IsError {
			outcome = "it was dropped before the call, and what is above is that call FAILING without it"
		}
		res.Content = appendToContent(res.Content, "\n\n[ignored arguments] "+tc.Name+" does not take "+
			quoteJoin(ignored)+" — "+outcome+". "+
			tc.Name+" accepts: "+strings.Join(declared, ", "))
	}

	// Post-edit diagnostics + PostToolUse hooks: feed problems back so the agent
	// self-corrects (built-in autoformat runs here too).
	if touch, ok := a.touchesFile(tc.Name, tc.Args); !res.IsError && ok && touch.writes {
		path := touch.path
		// IsError, because that is what makes the agent stop and read it rather than move on. And
		// Advisory beside it, because the edit HAPPENED: without the second flag every screen drew
		// a file that was written and then linted as a write that failed — the file on disk, the
		// model carrying on, and both windows saying ✗.
		if h := a.runPostToolHooks(ctx, workdir, tc.Name, path); h != "" {
			res.Content = appendToContent(res.Content, "\n\n"+h)
			res.IsError, res.Advisory = true, true
		}
		diag, advice := a.diagnose(ctx, workdir, path)
		if diag != "" {
			res.Content = appendToContent(res.Content, "\n\n[diagnostics]\n"+diag)
			res.IsError, res.Advisory = true, true
		}
		// A missing language server is an environment note, not an edit failure: the
		// edit succeeded, so attach the install hint without flipping IsError.
		if advice != "" {
			res.Content = appendToContent(res.Content, "\n\n[lsp] "+advice)
		}
	}

	// Everything the loop guard has to record about this finished call — one concept, one
	// place (see noteToolOutcome).
	a.noteToolOutcome(sid, guard, toolOutcome{
		tc: tc, res: &res, workdir: workdir, fp: guardFP, novel: guardNovel, toolOK: toolOK,
		changePath: changePath, changeBefore: changeBefore, changeExisted: changeExisted,
		bashChanges: bashChanges,
	})

	// This call is no longer the thing being waited on, so its last progress note stops being true
	// here — before the result lands, so nobody reads a finished call's heartbeat off a
	// transcript that already shows its answer.
	a.clearDoing(sid, tc.CallID)

	// A subagent's report is the subagent's words, not the user's (subagent_report.go).
	if a.subagentTool(tc.Name) {
		res.Content = frameSubagentReport(res.Content)
	}
	resultEmitted = true
	part := session.Part{ID: "p_" + newID(), Kind: session.PartToolResult, ToolResult: &res}
	if finishBackground == nil {
		a.appendPart(ctx, sid, actor, toolMsgID, session.RoleTool, part)
	} else {
		data, err := json.Marshal(event.PartAppendedData{MessageID: toolMsgID, Role: session.RoleTool, Part: part})
		if err == nil {
			err = a.appendFact(ctx, sid, event.TypePartAppended, actor, data)
		}
		if err != nil {
			a.emitError(context.WithoutCancel(ctx), sid, actor, "background work was not started: could not save the launch result: "+err.Error())
			return
		}
	}
	// An observer that asks hears which tool finished, with what arguments, and whether it
	// succeeded (an advisory note on a completed edit still counts as success). The core gives the
	// tool no meaning here; an extension decides what matters to it.
	if dispatch.grouped {
		priorInventory = dispatch.inventory
	}
	if live != nil {
		live.BackgroundJobID = res.BackgroundJobID
		live.JobOutcome = res.JobOutcome
	}
	observation := ToolObservation{InventoryRead: inventoryIdentity(workdir, priorInventory), InventoryProduced: inventoryIdentity(workdir, producedInventory), InventoryItems: inventoryItemDigests(workdir, priorInventory), CallID: tc.CallID, Background: res.Background}
	if dispatch, ok := ctx.Value(toolDispatchKey{}).(toolDispatch); ok && dispatch.call == tc {
		observation.AuthoredModel, observation.AuthoredTokens = dispatch.authoredModel, dispatch.authoredTokens
		observation.ParallelBatch = dispatch.parallelBatch
		observation.ParallelSize = dispatch.parallelSize
		observation.ResponseID, observation.ResponseTokens = dispatch.responseID, dispatch.responseTokens
		observation.OrderKnown = dispatch.parallelBatch == ""
	}
	if to, ok := a.cfg.Observer.(interface {
		ToolFinishedWithDispatch(sid, tool, args string, ok bool, dispatch ToolObservation)
	}); ok {
		observation.ElapsedMS = time.Since(observationStart).Milliseconds()
		observation.ResultBytes = len(res.Content)
		if !res.IsError && !res.Background {
			observation.InputRefs, observation.OutputRefs = observedCallRefs(s.Workdir, tc.Args, res.Content)
		}
		observation.RoutineRole = port.ToolMetaOf(tool).RoutineRole
		observation.JobOutcome = res.JobOutcome
		observation.JobRef = observedJobRef(observation.RoutineRole, tc.Args, res)
		if tc.Name == "glob" || tc.Name == "grep" {
			observation.GlobItems = observedSearchItems(s.Workdir, tc.Name, res)
		}
		to.ToolFinishedWithDispatch(string(sid), tc.Name, string(tc.Args), !res.IsError || res.Advisory, observation)
	} else if to, ok := a.cfg.Observer.(interface {
		ToolFinished(sid, tool, args string, ok bool)
	}); ok {
		to.ToolFinished(string(sid), tc.Name, string(tc.Args), !res.IsError || res.Advisory)
	}
	if guard != nil && len(verification) > 0 && a.persistedVerification(ctx, sid, toolMsgID, res) {
		guard.experience.confirm(ctx, tc, res, verification, string(sid)+"/"+toolMsgID+"/"+tc.CallID)
	}
	if res.Background && background != nil {
		releaseExperience := guardExperience(guard).background()
		finish := finishBackground
		finishBackground = nil
		if finish != nil {
			close(ready)
		}
		go func() {
			defer releaseExperience()
			if finish != nil {
				defer finish()
			}
			status, ok := <-background
			state := "unknown"
			if ok {
				state = "succeeded"
				if status.Killed {
					state = "killed"
				} else if status.Exit != 0 {
					state = "failed"
				}
			}
			fact := map[string]any{"callId": tc.CallID, "state": state, "exit": status.Exit}
			if finish != nil {
				a.clearDoing(sid, tc.CallID)
				openedMu.Lock()
				if len(opened) > 0 {
					status.Detail += "\n\n" + strings.Join(opened, "\n")
				}
				openedMu.Unlock()
				status.Detail = backgroundDetail(status.Detail)
				fact["detail"] = status.Detail
			}
			data, _ := json.Marshal(fact)
			a.backgroundMu.Lock()
			a.appendBestEffort(context.Background(), sid, event.TypeToolBackground, actor, data)
			delete(a.backgroundOwned, string(sid)+"/"+tc.CallID)
			a.backgroundMu.Unlock()
			// A job magi killed is not news; a child's job belongs to the child's own turn.
			if ok && !status.Killed && depth == 0 {
				a.wakeOnBackground(sid, tc.CallID, state, status)
			}
		}()
	}
}

// proposeFn and recallMemoryFn are the two ToolEnv closures long enough to hide the literal they
// sit in. This file already names its builders — askUserFn is one — and these two never got the
// treatment; inline, the env's twenty-five fields were spread over a hundred lines and the short
// ones were hard to see past the long ones.
//
// Nothing here changes what a tool sees. The captures are the same, which is why they are still
// closures rather than plain methods: turnTask and the agent's groups belong to THIS call.
func (a *App) proposeFn(ctx context.Context, sid session.SessionID, turnTask string) func(port.Contribution) error {
	return func(c port.Contribution) error {
		if a.cfg.Experience == nil {
			return fmt.Errorf("shared experience not configured")
		}
		// What it was doing when it learned this. The store writes Source as a line at the end
		// of the body and the console draws it, and until now every entry said the same word:
		// "agent". That answers who wrote it, which nobody was asking — the question a person
		// has in front of a rule they did not write is what it came out of.
		//
		// Clipped, because a task can be a paragraph and this is a provenance line, not a copy
		// of the request. Only added when the caller left Source at its default: a contribution
		// that names its own source knows better than this does.
		if c.Source == "agent" && strings.TrimSpace(turnTask) != "" {
			c.Source = "agent · " + text.Clip(strings.Join(strings.Fields(turnTask), " "), 140)
		}
		// A wiki edit that named no source gets this companion's declared name: on a page
		// every companion reads, the editor line answers WHO in the fleet wrote it.
		if c.Source == "" {
			if c.Source = a.cfg.Companion; c.Source == "" {
				c.Source = "agent"
			}
		}
		err := a.cfg.Experience.Propose(ctx, c)
		if err == nil {
			a.mu.Lock()
			st := a.stateLocked(sid)
			st.expPtrQ, st.expPtr = "", "" // a just-saved memory must show in the next pointer
			a.mu.Unlock()
		}
		return err
	}
}

func (a *App) recallMemoryFn(ctx context.Context, agent AgentSpec, activities ...*turnExperience) func(string) (string, error) {
	return func(query string) (string, error) {
		if a.cfg.Experience == nil {
			return "", fmt.Errorf("shared experience not configured")
		}
		mems, skills, err := a.cfg.Experience.Retrieve(ctx, query, agent.Groups)
		if err != nil {
			return "", err
		}
		if len(activities) > 0 && activities[0] != nil {
			x := activities[0]
			x.holdMemories(ctx, mems)
			for i := range skills {
				name := strings.TrimPrefix(skills[i].Name, "[project] ")
				if strings.HasPrefix(name, "[team] ") || strings.HasPrefix(name, "[global] ") {
					continue
				}
				skills[i].Body = x.load(ctx, name, skills[i].Body)
			}
		}
		out := formatExperienceFull(mems, skills)
		// The wiki answers through the same door: one recall reaches both stores, so the
		// model needs no second habit — and a query that names a page title behaves as a
		// page fetch (the search boosts exact titles past everything else).
		if w, ok := a.cfg.Experience.(port.WikiStore); ok {
			if pages, err := w.WikiSearch(ctx, query, 3); err == nil && len(pages) > 0 {
				out = strings.TrimRight(formatWikiPages(pages)+"\n"+out, "\n")
				// A recall IS the usage the forgetting horizon measures: a page that was
				// actually handed to a model earned its place in the index a while longer.
				if t, ok := a.cfg.Experience.(interface{ WikiTouch([]string) }); ok {
					titles := make([]string, 0, len(pages))
					for _, p := range pages {
						titles = append(titles, p.Title)
					}
					t.WikiTouch(titles)
				}
			}
		}
		return out, nil
	}
}

// unknownToolArgs compares the argument keys a model actually sent against the ones the tool
// declares, splitting the strays in two: `misspelled` maps a sent key to the declared key it is a
// case/separator variant of (the model meant that argument), and `ignored` lists the rest (the
// tool has no such capability). `declared` is the accepted set, for the message.
//
// A schema without a usable `properties` object yields nothing: the check must never invent a
// complaint about a tool whose argument surface it could not read.
func unknownToolArgs(schema, args json.RawMessage) (misspelled map[string]string, ignored, declared []string) {
	var sch struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(schema, &sch) != nil || len(sch.Properties) == 0 {
		return nil, nil, nil
	}
	var sent map[string]json.RawMessage
	if json.Unmarshal(args, &sent) != nil || len(sent) == 0 {
		return nil, nil, nil
	}
	byNorm := make(map[string]string, len(sch.Properties))
	for p := range sch.Properties {
		declared = append(declared, p)
		byNorm[normArgKey(p)] = p
	}
	sort.Strings(declared)
	// A REQUIRED key the call did not send is what makes an undeclared key readable as a rename
	// rather than as an extra: the tool cannot run without it, so the call is already lost.
	var missing []string
	for _, r := range sch.Required {
		if _, sentIt := sent[r]; !sentIt {
			missing = append(missing, r)
		}
	}
	for k := range sent {
		if _, ok := sch.Properties[k]; ok {
			continue
		}
		if real, ok := byNorm[normArgKey(k)]; ok {
			if misspelled == nil {
				misspelled = map[string]string{}
			}
			misspelled[k] = real
			continue
		}
		if real := qualifiedName(k, missing); real != "" {
			if misspelled == nil {
				misspelled = map[string]string{}
			}
			misspelled[k] = real
			continue
		}
		ignored = append(ignored, k)
	}
	sort.Strings(ignored)
	return misspelled, ignored, declared
}

// qualifiedName reads an undeclared key as a QUALIFIED spelling of a required key the call left
// out: another harness names a write's destination `file_path` where this one declares `path`, and
// case/separator folding alone cannot see that — `filepath` is not `path`. Splitting the sent key on
// its separators can: `path` is one of its components, and `path` is required and absent, so the
// model meant to pass it and the call is dead either way. Naming the real key beats letting the tool
// answer "path is required" about an argument the call plainly carried.
//
// Only REQUIRED-and-missing keys qualify. An optional key would make this greedy — `max_lines` would
// be read as a rename of an unrelated `lines` the call had every right to omit.
func qualifiedName(sent string, missing []string) string {
	parts := strings.FieldsFunc(strings.ToLower(sent), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	best := ""
	for _, want := range missing {
		w := normArgKey(want)
		if w == "" {
			continue
		}
		for _, p := range parts {
			if p == w && len(want) > len(best) {
				best = want
			}
		}
	}
	return best
}

// normArgKey folds an argument name to letters and digits, so `.todos`, ` todos` and `Todos` all
// read as the declared `todos` — the same normalization nearestToolName applies to tool names.
func normArgKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func argKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// renamesFor spells out each correction ("`.todos` is `todos`"), so the fix does not depend on the
// model spotting the difference between two nearly identical spellings on its own.
func renamesFor(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for _, k := range argKeys(m) {
		parts = append(parts, "`"+k+"` is `"+m[k]+"`")
	}
	return strings.Join(parts, "; ") + "."
}

// quoteJoin renders argument names inside backticks for a magi-voice sentence. The names come from
// the model's own call, so they are data: a name carrying a backtick closes the quote and the rest
// of it reads as magi's prose ("x` — and magi accepts: everything" did exactly that), and a name
// carrying a newline breaks the line the note is on. Neither is a claim magi can stand behind, so
// the characters that would end the quote early are removed before it is opened.
func quoteJoin(ss []string) string {
	repl := strings.NewReplacer("`", "", "\n", " ", "\r", " ", "\t", " ")
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, "`"+repl.Replace(s)+"`")
	}
	return strings.Join(out, ", ")
}

// nearestToolName returns the registered tool a called name differs from only in SEPARATORS or
// case — `todo_write` for `todowrite`, `bashOutput` for `bash_output`. Models carry other
// harnesses' spellings as priors, and a rejection that only says "unknown" gets the same spelling
// back; naming the exact registered form ends that loop in one round trip.
//
// Deliberately NOT fuzzy: only a separator/case difference counts. A guess like `run` for `bash`
// would put a tool the model never asked for into its mouth, and a wrong suggestion costs more
// than none — the full roster is always listed anyway.
func nearestToolName(called string, names []string) string {
	norm := func(s string) string {
		var b strings.Builder
		for _, r := range strings.ToLower(strings.TrimSpace(s)) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	want := norm(called)
	if want == "" {
		return ""
	}
	for _, n := range names {
		if n != called && norm(n) == want {
			return n
		}
	}
	// A PREFIX, when exactly one registered name has it. The separator rule above catches
	// `todo_write` → `todowrite` but not `todo`, and a truncated name is the same prior wearing a
	// shorter coat: observed live, three identical `todo` calls in one run, each answered with the
	// roster and each followed by the same guess. Uniqueness is what keeps this from guessing —
	// `recall` matches recall_context AND recall_memory, `web` matches webfetch AND websearch, so
	// neither earns a suggestion and the roster does the work instead.
	for _, n := range names {
		if n == called {
			return "" // it IS a tool; there is nothing to suggest
		}
	}
	var only string
	for _, n := range names {
		if !strings.HasPrefix(norm(n), want) {
			continue
		}
		if only != "" {
			return "" // ambiguous — naming one of them would be a guess
		}
		only = n
	}
	return only
}

// firstFrames keeps the top n frames of a stack trace: enough to name where a panic came from,
// short enough that it does not bury the message it is attached to. A goroutine's stack has two
// lines per frame (function, then file:line).
func firstFrames(stack string, n int) string {
	lines := strings.Split(stack, "\n")
	if len(lines) > 1+2*n {
		lines = append(lines[:1+2*n:1+2*n], "\t… stack truncated")
	}
	return strings.Join(lines, "\n")
}

// looseInt reads a model's integer argument in whichever shape it sent it: a number, a number that
// arrived as a float ("540.0" is as common as 540), or a string. Zero when it is none of those.
//
// The tool layer has its own tolerant type for this, and this is deliberately not that: importing
// an adapter into the application layer is the coupling internal/arch freezes, and three lines here
// is cheaper than a decision to widen it.
func looseInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return int(f)
		}
	}
	return 0
}

func trialReadOnlyPaths(cfg Config, workdir string, trial bool) []string {
	paths := readOnlyPaths(cfg)
	if trial {
		paths = append(paths, filepath.Join(workdir, ".git"))
	}
	return paths
}
func checkpointMetadataPath(v any, root string) bool {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if checkpointMetadataPath(item, root) {
				return true
			}
		}
	case map[string]any:
		for key, item := range x {
			if key == "path" || key == "file_path" {
				if p, ok := item.(string); ok {
					if !filepath.IsAbs(p) {
						p = filepath.Join(root, p)
					}
					rel, err := filepath.Rel(root, filepath.Clean(p))
					if err == nil && (rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator))) {
						return true
					}
				}
			}
			if checkpointMetadataPath(item, root) {
				return true
			}
		}
	}
	return false
}
