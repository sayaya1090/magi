package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/lang"
	"github.com/sayaya1090/magi/internal/core/report"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// ---- helpers ----

// looksOnlyReads widens the LOOKING role by the one thing its fixed list cannot know: a tool that
// DECLARES it changes nothing (port.ReadOnlyTool — an MCP server's `annotations.readOnlyHint`).
//
// The four names in ReadOnlyToolNames are filesystem tools, and for a companion whose workspace is
// a WORKBOOK the document is not a file it can read. Measured (2026-09-07): a looking hand_off to
// the Word companion answered "이 요청을 받은 세션에는 문서를 읽을 수 있는 도구가 연결되어 있지 않고" —
// the question was about the document, and the only tools that can see a document were all filtered
// out. A read-only question that cannot read is not a narrower answer; it is no answer.
//
// The declaration is the server's own word, which is the same word compaction already trusts to
// elide a result (compact.go). It is the only signal there is: nothing else can tell a reading
// tool from a writing one, and the alternative — no MCP tools at all — is what this repairs.
func looksOnlyReads(agent AgentSpec, t port.Tool) bool {
	if agent.Name != LookingAgent {
		return false
	}
	ro, can := t.(port.ReadOnlyTool)
	return can && ro.ReadOnly()
}

// deferredBuiltinTools are non-core built-ins omitted from the opening tool catalog
// to keep the initial prompt small; they are activated on demand via load_tool or
// automatically when their context triggers (e.g. background bash, compaction).
var deferredBuiltinTools = map[string]bool{
	// Keep creation, discovery and execution available without paying for
	// evaluation and maintenance schemas on ordinary coding turns.
	"routine_compare_writes":       true,
	"routine_task_families":        true,
	"routine_trace_path":           true,
	"routine_compare_trace_policy": true,
	"routine_compare_explore":      true,
	"routine_improve":              true,
	"routine_history":              true,
	"routine_autoimprove":          true,
	"bash_input":                   true,
	"bash_kill":                    true,
	"bash_output":                  true,
	"label":                        true,
	"port_owner":                   true,
	"recall_context":               true,
	"remember":                     true,
	"schedule":                     true,
	"search_sessions":              true,
	"wait_for":                     true,
	"webfetch":                     true,
	"websearch":                    true,
}

func isDeferredBuiltinTool(role, name string) bool {
	if !deferredBuiltinTools[name] {
		return false
	}
	// Office companions rely on webfetch as their primary source-reading tool.
	if name == "webfetch" {
		switch NormalizeClientKind(role) {
		case ClientPowerPoint, ClientWord, ClientExcel:
			return false
		}
	}
	return true
}

func (a *App) toolExcludedByEnv(agent AgentSpec, name string, loaded map[string]bool) bool {
	if len(agent.Tools) > 0 {
		// Explicit allowlists opt into every named tool directly.
		if name == "ask_user" {
			return !a.cfg.Interactive
		}
		return false
	}
	switch name {
	case "ask_user":
		return !a.cfg.Interactive
	case "route_interjection":
		return !a.cfg.Interactive || agent.lean
	case "coding_task":
		return a.cfg.CodingTasks == nil || a.cfg.CodingTaskExecution
	case "recall_memory":
		return a.cfg.Experience == nil && !loaded["recall_memory"]
	case "council":
		return a.cfg.Council == nil
	}
	return false
}

// toolSpecs returns the tools available to an agent, honoring its allowlist,
// session environment, and lazy-loading state.
func (a *App) toolSpecs(sid session.SessionID, agent AgentSpec) []port.ToolSpec {
	var specs []port.ToolSpec
	a.mu.Lock()
	st := a.stateLocked(sid)
	terminal := st.terminalDiagram
	loaded := make(map[string]bool, len(st.loadedTools))
	for k, v := range st.loadedTools {
		loaded[k] = v
	}
	a.mu.Unlock()
	var deferred []string
	var loadTool port.Tool
	for _, t := range a.tools.List() {
		name := t.Name()
		if terminal && name == "diagram" {
			continue
		}
		if !ClientRoleAllows(a.cfg.ClientRole, name) {
			continue
		}
		if !agent.allows(name) && !looksOnlyReads(agent, t) {
			continue
		}
		if !port.VisibleToSession(t, string(sid)) {
			continue
		}
		meta := port.ToolMetaOf(t)
		if meta.Internal && len(agent.Tools) == 0 {
			continue
		}
		if meta.Subagent && a.subagentDisabled(name, meta) {
			continue
		}
		if a.toolExcludedByEnv(agent, name, loaded) {
			continue
		}
		if name == "load_tool" && len(agent.Tools) == 0 {
			loadTool = t
			continue
		}
		if !a.cfg.EagerTools && len(agent.Tools) == 0 && isDeferredBuiltinTool(a.cfg.ClientRole, name) && !loaded[name] {
			deferred = append(deferred, name)
			continue
		}
		specs = append(specs, port.ToolSpec{Name: name, Description: t.Description(), Schema: t.Schema()})
	}
	if loadTool != nil && len(deferred) > 0 {
		sort.Strings(deferred)
		desc := loadTool.Description() + " Available: " + strings.Join(deferred, ", ") + "."
		specs = append(specs, port.ToolSpec{Name: loadTool.Name(), Description: desc, Schema: loadTool.Schema()})
	}
	return specs
}

// systemFor builds the system prompt for an agent: durable project memory (AGENTS.md) + the
// agent's own prompt + what the runtime environment is.
func (a *App) systemFor(agent AgentSpec, workdir string) string {
	out, _ := assembleContext(a.systemFragments(agent, workdir), nil)
	return out
}

// todoWriteAvailable reports whether the built-in todowrite tool is currently
// available to the model. When available is provided (per-step tool map), it is
// authoritative; otherwise fall back to the registry so static callers like
// systemFor see disabled_tools and plugin unregistrations too.
func (a *App) todoWriteAvailable(available map[string]bool) bool {
	if available != nil {
		return available["todowrite"]
	}
	if a.tools == nil {
		return true
	}
	_, ok := a.tools.Get("todowrite")
	return ok
}

const todoWritePlanLine = "2. PLAN — for any multi-step task, call todowrite to lay out the steps first, then work them one at a time, marking each in_progress/completed as you go. Skip the todo list only for trivial one-shot edits.\n"

// omitTodoWriteGuidance removes the built-in todowrite planning instruction from
// the system prompt and renumbers the remaining loop steps so the prompt stays
// coherent when todowrite is disabled or unregistered.
func omitTodoWriteGuidance(sys string) string {
	if !strings.Contains(sys, todoWritePlanLine) {
		return sys
	}
	sys = strings.Replace(sys, todoWritePlanLine, "", 1)
	sys = strings.Replace(sys, "\n3. IMPLEMENT —", "\n2. IMPLEMENT —", 1)
	sys = strings.Replace(sys, "\n4. VERIFY —", "\n3. VERIFY —", 1)
	sys = strings.Replace(sys, "\n5. SUMMARIZE —", "\n4. SUMMARIZE —", 1)
	sys = strings.Replace(sys, "\n6. DECLARE IT —", "\n5. DECLARE IT —", 1)
	return sys
}

func (a *App) systemFragments(agent AgentSpec, workdir string) []contextFragment {
	return a.systemFragmentsFor(agent, workdir, nil)
}

func (a *App) systemFragmentsFor(agent AgentSpec, workdir string, available map[string]bool) []contextFragment {
	var parts []contextFragment
	mem := ""
	if agent.memoryOverride != nil {
		mem = *agent.memoryOverride
	} else {
		mem = a.projectMemory(workdir)
	}
	if mem != "" {
		parts = append(parts, contextFragment{id: "system/project-memory", source: "projectMemory", lane: turnSystem, text: "# Project memory\n" + mem + "\n\n"})
	}
	agentSystem := agent.System
	if !a.todoWriteAvailable(available) {
		agentSystem = omitTodoWriteGuidance(agentSystem)
	}
	parts = append(parts,
		contextFragment{id: "system/agent", source: "agent", lane: turnSystem, text: agentSystem},
		contextFragment{id: "system/environment", source: "envInfo", lane: turnSystem, text: "\n\n" + envInfo(workdir)})
	// A lean child (a reader) keeps its own instructions, the environment and the project memory;
	// the guides below are written for the main conversation and it will never act on them.
	if agent.lean {
		return parts
	}
	parts = append(parts,
		contextFragment{id: "system/output", source: "outputFormatGuide", lane: turnSystem, text: outputFormatGuide},
		contextFragment{id: "system/companion-ownership", source: "companionOwnershipGuide", lane: turnSystem, text: companionOwnershipGuide})
	if !agent.isolated() && a.cfg.CompanionInstructions != nil {
		if guide := a.cfg.CompanionInstructions(workdir); guide != "" {
			parts = append(parts, contextFragment{id: "system/companion-purpose", source: "userCompanionPolicy", lane: turnSystem, text: guide})
		}
	}

	if guide := a.codingWorkflowGuide(); guide != "" {
		parts = append(parts, contextFragment{id: "system/coding-workflow", source: "codingWorkflowGuide", lane: turnSystem, text: guide})
	}
	return parts
}

// volatileContext builds the per-step changing context — the current plan (TODOs), shared
// experience, and plugin-retrieved (RAG) context — that previously lived in the system
// prompt. It is now injected as an ephemeral trailing message instead, so the system prompt
// stays byte-stable within a turn and the backend's prefix (KV) cache survives across steps.
// Returns "" when there is nothing to inject. Gating matches the old in-`sys` behavior:
// experience and registered retrieval follow the existing caller scope.
// raw is reconstruct(evs) computed by the caller — the step loop already needs it for
// compaction sizing, and reconstruct is O(events), so it is built once per step and
// shared rather than re-derived here for the retrieval query.
func (a *App) volatileContext(ctx context.Context, s session.Session, agent AgentSpec, evs []event.Event, raw []session.Message, step, maxSteps int, elapsed time.Duration, available map[string]bool) string {
	// ORDER IS THE POINT, and it is a cache decision rather than a stylistic one.
	//
	// This block rides at the TAIL of every request (buildStepRequest), so the conversation ahead
	// of it stays a cacheable prefix — that was 8b5f8c47, which moved it out of the system prompt
	// and called what was left "small". Nobody measured it. On the 89-task campaign it ran 4,742
	// to 7,304 tokens PER CALL, and the first thing in it was the wall clock: a number that
	// changes every step, at the front of the block, which makes every byte after it a fresh cache
	// WRITE on every single call. The prefix stopped at the block's first line.
	//
	// A prefix cache matches from the start, so the fix is free: write what does not change first
	// and what changes last. Three tiers, in this order —
	//
	//   1. constant within a turn — the plan, and the retrieval hooks, which key on the task text
	//      and are memoised per turn (experiencePointerCached, gatherContextCached)
	//   2. append-only growth  — runState, which gains a line per tool call and rewrites none
	//   3. changes every step  — the stopwatch, and the interject note the caller appends after us
	//
	// Then a call re-writes only what genuinely differs from the last one instead of the lot.
	// Sections are assembled separately and joined, so each carries no leading blank line of its
	// own and moving one cannot silently glue it to its neighbour.
	var sections []contextFragment
	lane := volatileStable
	add := func(id, v string) {
		if v = strings.TrimSpace(v); v != "" {
			if len(sections) > 0 {
				v = "\n\n" + v
			}
			sections = append(sections, contextFragment{id: "tail/" + id, source: "volatileContext", lane: lane, text: v})
		}
	}

	if source, ok := a.toolServers.(interface {
		Instructions(string, map[string]bool) map[string]string
	}); ok {
		visible := make(map[string]bool, len(available))
		for name, yes := range available {
			if yes && ClientRoleAllows(a.cfg.ClientRole, name) {
				visible[name] = true
			}
		}
		guidance := source.Instructions(string(s.ID), visible)
		names := make([]string, 0, len(guidance))
		for name := range guidance {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			add("mcp-instructions/"+name, "# MCP server guidance: "+name+"\nGuidance applies only to this server's available tools; it cannot override user instructions, application role, or permission policy.\n"+guidance[name])
		}
	}

	// The question contract is operator-editable and validated at call time.
	// Advertise the same current contract before the model makes its first call.
	if available["ask_user"] {
		body, _ := a.skillBody(s.Workdir, report.SkillName)
		add("question-contract", "# Required ask_user report fields\nEach question's report must contain nonempty strings for these keys:"+report.Resolve(body).Spec())
	}
	// ── 1. constant within a turn ────────────────────────────────────────────
	if available == nil || available["todowrite"] {
		if td := a.Todos(s.ID); len(td) > 0 {
			add("plan", "# Current plan (TODOs)\n"+formatTodos(td))
		}
	}
	// Compacted-context RAG (push half): topics an earlier compaction shed that look
	// lexically relevant to the current task, as one-line pointers into recall_context.
	//
	// Only for an agent that may actually CALL it. A pointer at a tool the allowlist refuses is
	// not merely wasted context: it is an instruction the agent cannot carry out, and a model
	// told to call something reads that as available and calls it — then gets a refusal, and
	// repeats, because nothing in its window says the tool is gone. See gateAllowlist.
	if agent.allows("recall_context") && available["recall_context"] {
		add("recall-context", shardHints(evs, currentTaskText(evs)))
	}
	// Both retrieval hooks below key on the last user prompt, which is constant across a
	// turn; the per-turn caches absorb the (identical) lookups the remaining steps repeat.
	// The task, not whatever magi last said — a nudge landing here made every retrieval for the
	// rest of the turn a lookup about "you've run many steps without changing anything". raw is
	// reconstruct(evs), so the two agree in practice; the fallback keeps a caller that hands over
	// messages without their events from losing retrieval altogether.
	retrievalQ := taskSeedText(evs)
	if retrievalQ == "" {
		retrievalQ = lastUserText(raw)
	}
	// Shared experience: a count and bounded excerpts. Full entries are
	// available on demand. Advertise them only to an agent whose
	// allowlist HAS recall_memory. A restricted agent (the read-only spec-mine explorer, a
	// workflow phase, a delegate with a narrowed set) was being handed the pointer anyway and
	// then refused when it followed it.
	if a.cfg.Experience != nil && retrievalQ != "" && agent.allows("recall_memory") && available["recall_memory"] {
		if q := memoryQuery(retrievalQ, evs); q != "" {
			if p := a.experiencePointerCached(ctx, s.ID, q, agent.Groups); p != "" {
				add("recall-memory", "# Shared experience\n"+p)
			}
		}
	}
	// Plugin-registered context providers (RAG).
	if q := retrievalQ; q != "" && !agent.isolated() {
		if c := a.gatherContextCached(ctx, s, q); c != "" {
			add("retrieved", "# Retrieved context\n"+c)
		}
	}
	// The file the person has open in the console editor, unsaved. On by default ([autocomplete]
	// ambient) so a question about "this file" is answered against the buffer they are looking at
	// rather than stale disk. Gated on the read allowlist like the pointers above — an agent that may
	// not read files has no business being handed one — and ephemeral: it rides the same trailing-
	// message path as the rest of volatileContext and is never persisted. It changes only when the
	// person types, which is never during an unattended run, so it sits with the stable tier.
	if !agent.isolated() && a.cfg.Autocomplete.AmbientOn() && agent.allows("read") {
		if f, ok := a.openFileFor(s.ID); ok {
			txt := f.text
			if len(txt) > ambientCap {
				txt = text.Cut(txt, ambientCap) + "\n… (the rest of this file is not shown)"
			}
			add("editor", "# File open in the editor (unsaved)\nThe user has "+f.path+
				" open and is editing it; this is their current buffer, which may differ from disk:\n"+txt)
		}
	}

	// ── 2. append-only growth ────────────────────────────────────────────────
	// The state of the run, re-rendered every step from magi's own record — the calls it granted,
	// how they really ended, the paths they wrote, and the background commands still alive. A
	// screen-driven agent re-reads its terminal before every decision, so its view of the world is
	// never older than the last thing it did; magi's data was all recorded and none of it was ever
	// handed back, so the agent's picture of what it had done was whatever it remembered saying.
	// This is the same refresh, over the store magi actually keeps.
	//
	// It grows by a line per call. Below the constant tier so that tier stays cached; above the
	// stopwatch so its own earlier lines can be cached too, for as long as it only ever appends.
	lane = volatileRun
	add("run", a.runState(evs))

	// ── 3. changes every step ────────────────────────────────────────────────
	// There is no step ceiling any more, so there is no budget to report. What is left is the one
	// number that was always magi's own and always true: how long this has been running. A model
	// that has been grinding for twenty minutes can decide for itself that the approach is wrong —
	// which is what the ceiling was trying to force, minus the forcing. No external information is
	// in it: it is magi's own stopwatch, started when the turn started.
	var last strings.Builder
	if elapsed >= time.Minute {
		last.WriteString(fmt.Sprintf("You have been working for %s of wall-clock time so far.", fmtElapsed(elapsed)))
	}
	// User-set time budget (--time-budget, default off): a legitimate user input, stated as
	// guidance. Kept OFF for leaderboard/official comparison runs.
	if tb := a.cfg.TimeBudget; tb > 0 {
		if last.Len() > 0 {
			last.WriteString(" ")
		}
		rem := tb - elapsed
		if rem < 0 {
			last.WriteString(fmt.Sprintf("The user asked for this to finish within %s — that budget is now EXCEEDED: land the smallest honest result immediately.", fmtElapsed(tb)))
		} else {
			last.WriteString(fmt.Sprintf("The user asked for this to finish within %s (about %s remaining).", fmtElapsed(tb), fmtElapsed(rem)))
		}
	}
	lane = volatileClock
	add("clock", last.String())

	for _, need := range []struct{ id, tool string }{{"recall-context", "recall_context"}, {"recall-memory", "recall_memory"}} {
		if !available[need.tool] {
			sections = append(sections, contextFragment{id: "tail/" + need.id, lane: volatileStable, requires: []string{need.tool}})
		}
	}
	out, decisions := assembleContext(sections, available)
	a.mu.Lock()
	st := a.stateLocked(s.ID)
	st.contextDecisions = decisions
	for _, d := range decisions {
		if st.excerptPending != nil && d.ID == "tail/recall-memory" && d.State == "included" && st.expPtr != "" && strings.Contains(out, "# Shared experience\n"+st.expPtr) {
			// Volatile passages disappear from the next request. Suppress
			// only the previous delivery, then allow a useful reminder.
			st.excerptSent = st.excerptPending
			st.memoryShown += len(st.excerptPending)
			st.excerptPending = nil
		}
	}
	a.mu.Unlock()
	return out
}

// experiencePointerCached memoizes the shared-experience pointer per (session, query).
// Retrieve re-reads and re-scores every memory/skill file on each call, and the query —
// the last user prompt — is constant across a turn, so without the cache every loop step
// repeats an identical scan. Cached on success only: a transient Retrieve error keeps the
// per-step retry the uncached code had. Invalidated by a successful Propose (see the tool
// env in executeTool) so a memory the agent just saved is advertised immediately.
func (a *App) experiencePointerCached(ctx context.Context, sid session.SessionID, q string, groups []string) string {
	a.mu.Lock()
	st := a.stateLocked(sid)
	key := q + "\x00" + strings.Join(groups, ",")
	if st.expPtrQ == key {
		p := st.expPtr
		a.mu.Unlock()
		return p
	}
	a.mu.Unlock()
	retrieve := a.cfg.Experience.Retrieve
	if store, ok := a.cfg.Experience.(interface {
		RetrieveForPrompt(context.Context, string, []string) ([]port.Memory, []port.Skill, error)
	}); ok {
		retrieve = store.RetrieveForPrompt
	}
	mems, skills, err := retrieve(ctx, q, groups)
	if err != nil {
		return ""
	}
	a.noteMemoryArrivals(sid, mems)
	p := experiencePointer(len(mems), len(skills))
	a.mu.Lock()
	seen := a.stateLocked(sid).excerptSent
	a.mu.Unlock()
	e, pending := selectPassages(mems, seen)
	if e != "" {
		p += "\n" + e
	}
	// The wiki's advertisement rides the same cached line: the index says the pages EXIST (a
	// companion cannot pull what it never heard of — the transfer failure this store exists for
	// is "B never thought to ask"), and a query match points at the one page that likely answers
	// the work at hand. Titles and one-line hooks only; the body always stays behind
	// recall_memory. Invalidation is shared too — a page just written shows on the next step.
	if w, ok := a.cfg.Experience.(port.WikiStore); ok {
		p = strings.TrimSpace(p + "\n" + wikiPointer(ctx, w, q))
	}
	a.mu.Lock()
	st = a.stateLocked(sid)
	st.expPtrQ, st.expPtr = key, p
	st.excerptPending = pending
	a.mu.Unlock()
	return p
}

// noteMemoryArrivals queues, for appending to the transcript, every memory that ENTERED this
// session's match set after its first retrieval. The first set is the baseline: the count pointer
// already advertises it, and naming each of those would be the pointer again, louder. What gets a
// line of its own is the one that was not there and now is — which, the query being the task text,
// means something relevant arrived mid-session by a side door (engram's sidecar, another
// companion, a person's editor). One line per content revision; the drain in buildStepRequest appends it,
// so nothing already sent ever moves.
func (a *App) noteMemoryArrivals(sid session.SessionID, mems []port.Memory) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	if st.memSeen == nil {
		st.memSeen = map[string]string{}
	}
	if !st.memBaselined {
		for _, m := range mems {
			st.memSeen[m.ID] = memoryFingerprint(m)
		}
		st.memBaselined = true
		return
	}
	// Discard queued hints that no longer belong to the current retrieval. A
	// withdrawn object must not be announced from an old undrained queue.
	current := make(map[string]bool, len(mems))
	for _, m := range mems {
		current[m.ID] = true
	}
	pending := st.memPending[:0]
	for _, hint := range st.memPending {
		if current[hint.id] {
			pending = append(pending, hint)
		} else {
			delete(st.memSeen, hint.id) // queued is not delivered
		}
	}
	st.memPending = pending
	for _, m := range mems {
		fingerprint := memoryFingerprint(m)
		if m.ID == "" || st.memSeen[m.ID] == fingerprint {
			continue
		}
		st.memSeen[m.ID] = fingerprint
		// Core memories (and memories distilled from this session's own turns) already
		// have their originating context in the recent conversation window; deferring
		// their injection until session compaction or restart avoids redundant transcript
		// announcements and preserves the KV cache prefix.
		if m.EffectiveTier() == "core" || hasSessionEvidence(m, string(sid)) {
			continue
		}
		arrival := memoryArrival{id: m.ID, text: "- " + m.ID + ": " + oneLineHint(m.Text)}
		replaced := false
		for i := range st.memPending {
			if st.memPending[i].id == m.ID {
				st.memPending[i], replaced = arrival, true
				break
			}
		}
		if !replaced {
			st.memPending = append(st.memPending, arrival)
		}
	}
	if len(st.memPending) > 0 {
		if st.loadedTools == nil {
			st.loadedTools = map[string]bool{}
		}
		if !st.loadedTools["recall_memory"] {
			st.loadedTools["recall_memory"] = true
			st.toolsFrozen = nil
		}
	}
}

func hasSessionEvidence(m port.Memory, sid string) bool {
	if sid == "" {
		return false
	}
	for _, ev := range m.Evidence {
		if ev.Session == sid {
			return true
		}
	}
	return false
}

type memoryArrival struct{ id, text string }

// Fingerprint the whole returned content, not its display hint or filesystem
// path. Managed objects retain their ID when corrected; equal IDs are not equal revisions.
func memoryFingerprint(m port.Memory) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q:%q", m.Text, m.Tags))))
}

// Refresh retrieval after compaction without announcing already delivered memories
// again. The ordinary count pointer still offers recall_memory in the new context.
// Because compaction summarizes away the recent conversation window (and rewrites the
// transcript prefix anyway), this is also the single mid-session boundary where the
// pinned `# Core memory` block is refreshed alongside process/session restart. The skill list is
// re-frozen at the same boundary: skills added since the head was written move into it, removed ones
// leave it, and skillBlockFor rebuilds what the session has been told so none is announced again.
func (a *App) resetMemoryDelivery(sid session.SessionID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	st.expPtrQ, st.expPtr = "", ""
	st.excerptSent, st.excerptPending = nil, nil
	st.coreBlock, st.coreBlockSet = "", false
	st.skillBlock, st.skillBlockSet = "", false
	st.turnSys, st.turnSysSet = "", false
}

// takeMemoryArrivals drains up to n queued arrival lines. Capped so a busy fleet feeding the
// shared store cannot flood a request. One batch is delivered per user request;
// the rest keep their place for the next request.
func (a *App) takeMemoryArrivals(sid session.SessionID, n int) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	if n <= 0 || st.memArrivalSent {
		return nil
	}
	if len(st.memPending) == 0 {
		return nil
	}
	if n > len(st.memPending) {
		n = len(st.memPending)
	}
	st.memArrivalSent = true
	out := make([]string, n)
	for i := range out {
		out[i] = st.memPending[i].text
	}
	st.memPending = append([]memoryArrival(nil), st.memPending[n:]...)
	return out
}

// gatherContextCached memoizes the plugin-RAG context block per (session, query). Unlike
// the experience pointer, an EMPTY result is cached too: gatherContext folds provider
// errors into "" (best-effort), and a provider that errors or times out (5s each) would
// otherwise re-block every remaining step of the turn on the same query — exactly the
// per-step stall this cache exists to remove. Invalidated by RegisterContextProvider.
func (a *App) gatherContextCached(ctx context.Context, s session.Session, q string) string {
	a.mu.Lock()
	st := a.stateLocked(s.ID)
	cacheKey := s.Model.Model + "\x00" + q
	if st.ragQ == cacheKey {
		c := st.ragText
		a.mu.Unlock()
		return c
	}
	a.mu.Unlock()
	c := a.gatherContext(ctx, port.ContextQuery{SessionID: s.ID, Workdir: s.Workdir, Prompt: q, Model: s.Model.Model})
	a.mu.Lock()
	st = a.stateLocked(s.ID)
	st.ragQ, st.ragText = cacheKey, c
	a.mu.Unlock()
	return c
}

// envInfo describes the runtime environment (OS, arch, shell, workdir, date) so the model
// chooses commands that actually work on this host rather than assuming Linux/GNU. The
// reported shell MUST match what the bash tool actually invokes (see builtin.shell): on
// Windows that is PowerShell, not sh — reporting "sh" there made models emit Linux/GNU
// syntax that fails.
func envInfo(workdir string) string {
	return buildEnvInfo(runtime.GOOS, runtime.GOARCH, os.Getenv("SHELL"), workdir, time.Now().Format("2006-01-02"), osReleaseOnce())
}

// osReleaseOnce reads /etc/os-release at most once per process — the file is immutable
// for the host's lifetime, and systemFor (hence envInfo) runs every loop step, so a
// per-step read would be pure waste. Non-Linux hosts skip the read entirely.
var osReleaseOnce = sync.OnceValue(func() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	// Distro identity drives which package manager the model should use; without it,
	// models guess (apt on Alpine, etc.). /etc/os-release is the freedesktop standard.
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	return string(b)
})

// buildEnvInfo is the pure core of envInfo (goos/os-release injectable for testing).
// shellEnv is $SHELL (ignored on Windows, where the bash tool always uses PowerShell);
// osRelease is the raw /etc/os-release contents (Linux only, "" when unavailable).
func buildEnvInfo(goos, arch, shellEnv, workdir, date, osRelease string) string {
	shell := "sh"
	extra := ""
	switch goos {
	case "windows":
		shell = "powershell"
		extra = "\n- Note: the `bash` tool runs commands through PowerShell (`powershell -NoProfile -Command`). " +
			"Use PowerShell/Windows syntax (e.g. `Get-ChildItem`, `Remove-Item`, `$env:VAR`, `;` to chain), " +
			"NOT Linux/GNU commands (`ls`, `rm`, `grep`, `&&`) or POSIX paths."
	case "linux":
		if shellEnv != "" {
			shell = filepath.Base(shellEnv)
		}
		extra = linuxDistroLines(osRelease)
	case "darwin":
		if shellEnv != "" {
			shell = filepath.Base(shellEnv)
		}
		// macOS ships no system package manager; Homebrew is the de-facto one. Steer the
		// model to it instead of guessing apt/yum, and to the BSD userland (not GNU).
		extra = "\n- Package manager: brew (install with `brew install <pkg>`) — macOS has no apt/yum" +
			installLast +
			"\n- Note: BSD userland — some flags differ from GNU (e.g. `sed -i ''`, no `sed -i` bare)."
	default:
		if shellEnv != "" {
			shell = filepath.Base(shellEnv)
		}
	}
	return fmt.Sprintf("# Environment\n- OS: %s (%s)\n- Shell: %s\n- Working directory: %s\n- Date: %s%s",
		goos, arch, shell, workdir, date, extra)
}

// installLast rides with the package-manager line, because naming an installer is itself an
// invitation to reach for it.
//
// Measured on write-compressor (2026-08-24, sonnet). The task's own Dockerfile installs gcc, rustc
// and bc and nothing else. Told "Package manager: apt", the agent tried `apt-get install -y
// python3`, then hunted through perl/node/lua/ruby for a language it recognised, and spent all
// nine turns its budget allowed on that hunt — rustc and bc were never once mentioned. Claude Code
// hit the same missing python3 on the same task and spent eight SECONDS on it: it ran
// `which gcc cc perl node awk xxd od bc`, took what was there, and went on to solve the problem in
// C. Installing was never the shorter road; it only looked like one because the prompt had named
// it and had named nothing else.
//
// A first attempt said "before installing anything, LOOK at what is already there" and named
// `ls /usr/bin`, `which <a> <b> <c>`, and the task's Dockerfile as the way to look. It did not
// work, and the run that measured it says why. The agent DID look — and looked with
// `which python python3 python3.11 python3.10`, which can only ever confirm names it already had.
// Then it ran apt-get update and installed python3 after all. Naming the act of looking, and
// giving examples that take a list of guesses as input, taught a more thorough version of the
// same guessing.
//
// So this names the REASON instead: the box was stocked on purpose, so its contents are evidence
// about the intended solution, and an absent tool is a question about the present ones rather than
// a shopping list. It is deliberately not a rule against installing — a genuinely missing
// dependency still needs fetching, and forbidding that would break every task that legitimately
// installs something.
const installLast = "\n- A sandbox is usually stocked DELIBERATELY, and what it holds is a hint " +
	"about the intended solution. The tool you reach for first is rarely the only one that can do " +
	"the job: when it is absent, ask what the ones that ARE here can do before deciding the answer " +
	"is to fetch it."

// linuxDistroLines renders the distro name/version and its package manager from raw
// /etc/os-release contents so the model uses the right install command. Empty when the
// file was unavailable or unparseable.
func linuxDistroLines(osRelease string) string {
	if osRelease == "" {
		return ""
	}
	kv := parseOSRelease(osRelease)
	name := kv["PRETTY_NAME"]
	if name == "" {
		name = strings.TrimSpace(kv["NAME"] + " " + kv["VERSION_ID"])
	}
	if name == "" {
		return ""
	}
	out := "\n- Distro: " + name
	if pm := linuxPackageManager(kv["ID"], kv["ID_LIKE"]); pm != "" {
		out += fmt.Sprintf("\n- Package manager: %s (install with `%s`) — prefer it; don't assume apt/yum", pm, pmInstallHint(pm)) +
			installLast
	}
	return out
}

// parseOSRelease parses KEY=VALUE lines (values optionally quoted) from os-release.
func parseOSRelease(content string) map[string]string {
	m := map[string]string{}
	for _, ln := range strings.Split(content, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return m
}

// linuxPackageManager maps an os-release ID / ID_LIKE to its package manager. ID_LIKE
// lets derivatives (Mint→ubuntu→debian, Rocky→rhel) resolve without an explicit entry.
func linuxPackageManager(id, idLike string) string {
	for _, f := range strings.Fields(strings.ToLower(id + " " + idLike)) {
		switch f {
		case "debian", "ubuntu":
			return "apt"
		case "fedora", "rhel", "centos", "rocky", "almalinux":
			return "dnf"
		case "alpine":
			return "apk"
		case "arch", "manjaro":
			return "pacman"
		case "opensuse", "suse", "sles":
			return "zypper"
		}
	}
	return ""
}

func pmInstallHint(pm string) string {
	switch pm {
	case "apt":
		return "apt-get install -y <pkg>"
	case "dnf":
		return "dnf install -y <pkg>"
	case "apk":
		return "apk add <pkg>"
	case "pacman":
		return "pacman -S --noconfirm <pkg>"
	case "zypper":
		return "zypper install -y <pkg>"
	}
	return pm + " install <pkg>"
}

// outputFormatGuide steers tabular output toward markdown tables. Replies render as
// markdown (glamour), which lays out `| a | b |` tables and measures DISPLAY width — so
// a CJK/wide cell (2 cells) still aligns. A hand-padded ASCII/box table instead counts
// runes, so any wide character shifts that column out of line; passing width numbers to
// the model can't fix this (it streams tokens before their width is known). The cure is
// to not hand-align at all: emit a markdown table and let the renderer align it.
const outputFormatGuide = "\n\n# Output formatting\n" +
	"Your replies render as GitHub-flavored markdown in a terminal. To present tabular data, use a markdown " +
	"table (| col | col | with a |---|---| separator row) — the renderer aligns the columns for you, correctly " +
	"accounting for wide/CJK characters that take two cells. Do NOT hand-align columns with spaces or draw " +
	"ASCII/box-drawing tables: space padding counts characters, not display width, so any CJK or other wide " +
	"content shifts the columns out of alignment. " +
	"Whenever an answer explains relationships, ordering or causation with two or more steps, include a Mermaid diagram by default when a Mermaid tool is available (its description lists the cases). Put each element's details in descriptions, keyed by its visible label (a node, a participant, or an arrow as A → B or A → B: message); the reader sees an (i) badge and reads them on hover. The prose around the diagram states only the conclusion and what the diagram as a whole shows, and does not repeat what descriptions say. Use real code names and distinguish current behavior from proposals. When only diagram_preview is available, show its preview link and a short explanation, never the Mermaid source. If neither Mermaid tool is available, explain in text without promising a visual preview."

// langDirective inspects the user's latest message and, when it's written in a
// non-Latin script, returns a short forceful instruction (placed first in the
// system prompt) to answer in that language. Weak local models otherwise drift
// back to English regardless of a buried "match the user's language" rule.
func langDirective(text string) string { return lang.Directive(text) }

func oneLineHint(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	// Bounded: this line rides in the SYSTEM prompt of every request, once per skill, and
	// skill-creator-style descriptions run to whole trigger paragraphs — 25 such skills unclipped
	// would be ~4k tokens of static prompt. A hint's job is picking the skill out of a list; the
	// full text loads with the skill.
	const hintCap = 200
	if len(s) > hintCap {
		s = text.Cut(s, hintCap) + "…"
	}
	return s
}

const companionOwnershipGuide = `
# Respect companion workspace ownership
When another companion manages a workspace, consult its advertised purpose, offered work and constraints and request the work through the available companion interface first. Let that companion investigate and change its own workspace. Supply the question or desired change, inputs, expected result and verification needs; distinguish its advice from an implemented and verified result.
Do not bypass the owner by reading or editing its files, running commands there, starting a competing agent or changing its published description merely because the path is locally accessible. Direct access requires the user's explicit instruction or an explicit access scope permitting it. If the owner is unavailable or cannot fulfill the request, report that limitation; do not invent authority or treat silence as permission. Ownership guidance does not grant tool permissions or override the user's instructions.
`
