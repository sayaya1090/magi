package lua

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"

	"github.com/sayaya1090/magi/internal/atomicfile"
	"github.com/sayaya1090/magi/internal/port"
	"github.com/sayaya1090/magi/internal/prompt"
)

// installBridge installs the sandboxed `magi.*` API into the plugin's state.
// All host capabilities are reached only through this table; bridge functions
// enforce the manifest's permission grant.
func installBridge(p *plugin) {
	L := p.L
	t := L.NewTable()

	L.SetField(t, "judge_candidates", L.NewFunction(bridgeJudgeCandidates))
	L.SetField(t, "register_judge", L.NewFunction(p.bridgeRegisterJudge))
	L.SetField(t, "register_tool", L.NewFunction(p.bridgeRegisterTool))
	L.SetField(t, "unregister_tool", L.NewFunction(p.bridgeUnregisterTool))
	L.SetField(t, "register_mcp", L.NewFunction(p.bridgeRegisterMCP))
	L.SetField(t, "register_context_provider", L.NewFunction(p.bridgeRegisterContextProvider))
	L.SetField(t, "register_compaction_advisor", L.NewFunction(p.bridgeRegisterCompactionAdvisor))
	L.SetField(t, "register_command", L.NewFunction(p.bridgeRegisterCommand))
	L.SetField(t, "register_doctor_probes", L.NewFunction(p.bridgeRegisterDoctorProbes))
	L.SetField(t, "register_slot", L.NewFunction(p.bridgeRegisterSlot))
	L.SetField(t, "notify_slot_change", L.NewFunction(p.bridgeNotifySlotChange))
	L.SetField(t, "set_llm_headers", L.NewFunction(p.bridgeSetLLMHeaders))
	L.SetField(t, "on", L.NewFunction(p.bridgeOn))
	L.SetField(t, "analyze", L.NewFunction(p.bridgeAnalyze))
	L.SetField(t, "analyze_async", L.NewFunction(p.bridgeAnalyzeAsync))
	L.SetField(t, "reader_scope", L.NewFunction(p.bridgeReaderScope))
	L.SetField(t, "in_child_session", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LBool(p.env.ChildSession))
		return 1
	}))
	L.SetField(t, "checkpoint", L.NewFunction(p.bridgeCheckpoint))
	L.SetField(t, "checkpoint_available", L.NewFunction(func(L *lua.LState) int { L.Push(lua.LBool(p.env.Checkpoint != nil)); return 1 }))
	L.SetField(t, "analyze_measured", L.NewFunction(p.bridgeAnalyzeMeasured))
	L.SetField(t, "spawn", L.NewFunction(p.bridgeSpawn))
	L.SetField(t, "spawn_all", L.NewFunction(p.bridgeSpawnAll))
	L.SetField(t, "child_steps", L.NewFunction(p.bridgeChildSteps))
	L.SetField(t, "turn_steps", L.NewFunction(p.bridgeTurnSteps))
	L.SetField(t, "recent_tool_steps", L.NewFunction(p.bridgeRecentToolSteps))
	L.SetField(t, "run_script", L.NewFunction(p.bridgeRunScript))
	scriptFeatures := L.NewTable()
	scriptFeatures.RawSetString("job_binding", lua.LTrue)
	scriptFeatures.RawSetString("file_fixture", lua.LTrue)
	scriptFeatures.RawSetString("explore_read_scope", lua.LTrue)
	scriptFeatures.RawSetString("explore_request_limit", lua.LTrue)
	L.SetField(t, "script_features", scriptFeatures)
	L.SetField(t, "approve", L.NewFunction(p.bridgeApprove))
	L.SetField(t, "bind_shell_operand", L.NewFunction(bindShellOperand))
	L.SetField(t, "shell_file_operations", L.NewFunction(shellFileOperations))
	L.SetField(t, "shell_shape", L.NewFunction(bridgeShellShape))
	L.SetField(t, "sha256", L.NewFunction(func(L *lua.LState) int {
		sum := sha256.Sum256([]byte(L.CheckString(1)))
		L.Push(lua.LString(hex.EncodeToString(sum[:])))
		return 1
	}))
	L.SetField(t, "progress", L.NewFunction(p.bridgeProgress))
	L.SetField(t, "session_id", L.NewFunction(p.bridgeSessionID))
	// The conversation a slash command was typed in, while that command runs; "" otherwise.
	L.SetField(t, "command_session", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString(p.commandSession))
		return 1
	}))
	L.SetField(t, "council_enabled", L.NewFunction(p.bridgeCouncilEnabled))
	L.SetField(t, "register_declaration_gate", L.NewFunction(p.bridgeRegisterDeclarationGate))
	L.SetField(t, "restore_child", L.NewFunction(p.bridgeRestoreChild))
	L.SetField(t, "merge_child", L.NewFunction(p.bridgeMergeChild))
	L.SetField(t, "json_decode", L.NewFunction(p.bridgeJSONDecode))
	L.SetField(t, "json_encode", L.NewFunction(p.bridgeJSONEncode))
	L.SetField(t, "propose_experience", L.NewFunction(p.bridgeProposeExperience))
	L.SetField(t, "apply_experience", L.NewFunction(p.bridgeApplyExperience))
	L.SetField(t, "search_experience", L.NewFunction(p.bridgeSearchExperience))
	L.SetField(t, "notify", L.NewFunction(p.bridgeNotify))
	L.SetField(t, "finish", L.NewFunction(p.bridgeFinish))
	L.SetField(t, "remove_file", L.NewFunction(p.bridgeRemoveFile))
	L.SetField(t, "ask", L.NewFunction(p.bridgeAsk))
	L.SetField(t, "log", L.NewFunction(p.bridgeLog))
	L.SetField(t, "read_file", L.NewFunction(p.bridgeReadFile))
	L.SetField(t, "scoped_line_exists", L.NewFunction(p.bridgeScopedLineExists))
	L.SetField(t, "with_explore_comparison", L.NewFunction(p.bridgeExploreComparison))
	L.SetField(t, "write_file", L.NewFunction(p.bridgeWriteFile))
	L.SetField(t, "routine_root", L.NewFunction(p.bridgeRoutineRoot))
	L.SetField(t, "repo_read_file", L.NewFunction(p.bridgeRepoReadFile))
	L.SetField(t, "repo_write_file", L.NewFunction(p.bridgeRepoWriteFile))
	L.SetField(t, "repo_list_files", L.NewFunction(p.bridgeRepoListFiles))
	L.SetField(t, "repo_remove_file", L.NewFunction(p.bridgeRepoRemoveFile))
	L.SetField(t, "repository_id", L.NewFunction(p.bridgeRepositoryID))
	L.SetField(t, "script_template", L.NewFunction(p.bridgeScriptTemplate))
	L.SetField(t, "workdir", L.NewFunction(p.bridgeWorkdir))
	L.SetField(t, "list_files", L.NewFunction(p.bridgeListFiles))
	L.SetField(t, "model", L.NewFunction(p.bridgeModel))
	L.SetField(t, "set_model", L.NewFunction(p.bridgeSetModel))
	L.SetField(t, "set_context_window", L.NewFunction(p.bridgeSetContextWindow))
	L.SetField(t, "set_user_label", L.NewFunction(p.bridgeSetUserLabel))
	L.SetField(t, "clear_transcript", L.NewFunction(p.bridgeClearTranscript))
	L.SetField(t, "reload_config", L.NewFunction(p.bridgeReloadConfig))
	L.SetField(t, "platform", L.NewFunction(p.bridgePlatform))
	L.SetField(t, "time", L.NewFunction(p.bridgeTime))
	L.SetField(t, "sleep", L.NewFunction(func(L *lua.LState) int {
		// Bounded by the call in flight: this holds the plugin's lock, so it must not outlive a cancel.
		timer := time.NewTimer(time.Duration(float64(L.CheckNumber(1)) * float64(time.Second)))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-p.spawnCtx().Done():
		}
		return 0
	}))
	L.SetField(t, "nonce", L.NewFunction(p.bridgeNonce))
	L.SetField(t, "in_test", L.NewFunction(func(L *lua.LState) int {
		inTest := flag.Lookup("test.v") != nil || os.Getenv("GO_TEST") != "" || os.Getenv("MAGI_TEST") != ""
		L.Push(lua.LBool(inTest))
		return 1
	}))
	// Gated capabilities — enforced against the plugin's exec:/net: permissions.
	L.SetField(t, "exec", L.NewFunction(p.bridgeExec))
	L.SetField(t, "pipe", L.NewFunction(p.bridgePipe))
	L.SetField(t, "open_url", L.NewFunction(p.bridgeOpenURL))
	L.SetField(t, "http", L.NewFunction(p.bridgeHTTP))
	L.SetField(t, "serve", L.NewFunction(p.bridgeServe))
	L.SetField(t, "set_base_url", L.NewFunction(p.bridgeSetBaseURL))
	L.SetField(t, "embedding_runtime", L.NewFunction(bridgeEmbeddingRuntime))
	L.SetField(t, "set_embed_endpoint", L.NewFunction(p.bridgeSetEmbedEndpoint))
	// Plugin custom settings: read [plugins.<name>], persist own values.
	L.SetField(t, "store_get", L.NewFunction(p.bridgeStoreGet))
	L.SetField(t, "store_set", L.NewFunction(p.bridgeStoreSet))
	L.SetField(t, "store_update", L.NewFunction(p.bridgeStoreUpdate))
	L.SetField(t, "store_prune_fields", L.NewFunction(p.bridgeStorePruneFields))
	L.SetField(t, "store_compare_exchange", L.NewFunction(p.bridgeStoreCompareExchange))
	// User config.toml access (dotted keys), gated by config:read/write permissions.
	L.SetField(t, "get_config_key", L.NewFunction(p.bridgeGetConfigKey))
	L.SetField(t, "set_config_key", L.NewFunction(p.bridgeSetConfigKey))

	L.SetGlobal("magi", t)
	// Redirect print to the host log so plugins can't corrupt the TUI stdout.
	L.SetGlobal("print", L.NewFunction(p.bridgeLog))
}

// requireCap denies a bridge call whose capability the manifest did not declare
// (SPEC F-PLUGIN: capabilities are gated at the bridge). Raises a Lua error (which
// aborts the offending call) when the capability is absent.
func (p *plugin) requireCap(L *lua.LState, cap string) {
	if !p.caps[cap] {
		L.RaiseError("capability %q not declared in plugin.toml (add it to capabilities=[...])", cap)
	}
}

// magi.register_tool{name=, description=, schema=, execute=function(args) ... end}
func (p *plugin) bridgeRegisterTool(L *lua.LState) int {
	p.requireCap(L, "tool")
	spec := L.CheckTable(1)

	name := spec.RawGetString("name").String()
	if name == "" || spec.RawGetString("name") == lua.LNil {
		L.RaiseError("register_tool: 'name' is required")
		return 0
	}
	desc := ""
	if d := spec.RawGetString("description"); d != lua.LNil {
		desc = d.String()
	}
	fn, _ := spec.RawGetString("execute").(*lua.LFunction)
	// prepare/finish instead of execute: a tool that runs one child is staged so the child runs
	// with the plugin's Lua state released (luatool_staged.go) — two calls then really run at once.
	prepare, _ := spec.RawGetString("prepare").(*lua.LFunction)
	finish, _ := spec.RawGetString("finish").(*lua.LFunction)
	if fn == nil && prepare == nil {
		L.RaiseError("register_tool: 'execute' (or 'prepare') must be a function")
		return 0
	}
	if prepare != nil {
		p.requireCap(L, "spawn")
	}

	var schema json.RawMessage
	switch s := spec.RawGetString("schema").(type) {
	case lua.LString:
		schema = json.RawMessage(string(s))
	case *lua.LTable:
		b, _ := json.Marshal(luaToGo(s))
		schema = b
	default:
		schema = json.RawMessage(`{"type":"object"}`)
	}

	// Declared, never inferred: a tool is a subagent because the plugin says so, belongs to the
	// group the plugin names, and is internal when the plugin wants it off the main agent's list.
	// Guessing any of this from the name would be a second source of truth.
	meta := port.ToolMetadata{
		Subagent: lua.LVAsBool(spec.RawGetString("subagent")),
		Internal: lua.LVAsBool(spec.RawGetString("internal")),
		// A subagent whose children only look. Two of those can run at once; the host checks each
		// spawn against the claim rather than believing it.
		ReadOnlyChildren: lua.LVAsBool(spec.RawGetString("readonly_children")),
		// A subagent whose writing children each get their own checkout. Two of those can also
		// run at once; the host applies the isolation where the workspace is decided.
		IsolatedChildren: lua.LVAsBool(spec.RawGetString("isolated_children")),
	}
	// enabled=false ships it switched off. Absent means on, which is what every tool has always
	// been — only a tool that says otherwise starts unticked.
	if v := spec.RawGetString("enabled"); v != lua.LNil && !lua.LVAsBool(v) {
		meta.DefaultOff = true
	}
	if g := spec.RawGetString("group"); g != lua.LNil {
		meta.Group = g.String()
	}
	p.tools = append(p.tools, &luaTool{
		plugin: p, name: name, description: desc, schema: schema, fn: fn, meta: meta,
		prepare: prepare, finish: finish, background: spec.RawGetString("background") == lua.LTrue,
	})
	return 0
}

// magi.unregister_tool(name) removes a tool from the host registry (case-insensitive).
// Requires the tool capability. Protected governance tools (council) are refused.
// Calls during plugin load are staged until Host.Load commits so a failing entry
// script never leaves the registry half-mutated; calls after load take effect
// immediately on the shared ToolSink.
func (p *plugin) bridgeUnregisterTool(L *lua.LState) int {
	p.requireCap(L, "tool")
	name := strings.TrimSpace(L.CheckString(1))
	if name == "" {
		L.RaiseError("unregister_tool: 'name' is required")
		return 0
	}
	if pluginUnregisterDenied(name) {
		L.RaiseError("unregister_tool: tool %q is protected and cannot be unregistered by a plugin", name)
		return 0
	}
	if len(p.tools) > 0 {
		kept := p.tools[:0]
		for _, t := range p.tools {
			if !strings.EqualFold(t.Name(), name) {
				kept = append(kept, t)
			}
		}
		p.tools = kept
	}
	if !p.loaded {
		p.unregistered = append(p.unregistered, name)
		return 0
	}
	if p.host != nil && p.host.sink != nil {
		p.host.sink.Unregister(name)
	}
	return 0
}

// magi.spawn{system=, prompt=, model=, provider=, tools={…}, max_steps=, timeout=, review=, workspace=, groups=}
//
// Runs a child agent to completion and returns its text (plus session_id, steps, err). The host
// bounds it; this only carries what the plugin asked for.
//
// It is reachable only from inside a TOOL call — the Spawn hook lives on ToolEnv, and p.env holds
// the env of the call in flight (luatool.go swaps it in for the duration). Called from an event
// handler or a context provider there is no env, and saying so is better than spawning against a
// stale one.
// spawnSpecFrom reads the fields magi.spawn and magi.spawn_all share. One reader, because two
// would drift and the drift would be silent — a field honoured on one path and dropped on the
// other reads as the host ignoring what the plugin asked for.
func (p *plugin) spawnSpecFrom(L *lua.LState, spec *lua.LTable) port.SpawnSpec {
	str := func(key string) string {
		if v := spec.RawGetString(key); v != lua.LNil {
			return v.String()
		}
		return ""
	}
	num := func(key string) int {
		if v, ok := spec.RawGetString(key).(lua.LNumber); ok {
			return int(v)
		}
		return 0
	}
	sp := port.SpawnSpec{
		CheckpointBranch: str("checkpoint_branch"),
		VerifyPath:       str("verify_path"),
		Trial:            lua.LVAsBool(spec.RawGetString("trial")),
		System:           str("system"),
		Prompt:           str("prompt"),
		Model:            str("model"),
		Provider:         str("provider"),
		MaxSteps:         num("max_steps"),
		Lean:             lua.LVAsBool(spec.RawGetString("lean")),
		Workspace:        str("workspace"), // "clone" = its own checkout; empty shares the parent's
	}
	if secs := num("timeout"); secs > 0 {
		sp.Timeout = time.Duration(secs) * time.Second
	}
	// review(round, text, steps, session_id) -> nil | "why it is not done yet"
	//
	// The child asks the plugin the way the main agent asks the council. It runs on THIS goroutine,
	// inside the tool call that is already holding the plugin's lock, so it must not take that lock
	// again — it is called straight, not through another bridge entry.
	if fn, ok := spec.RawGetString("review").(*lua.LFunction); ok {
		sp.Review = func(round int, text string, steps int, sessionID string) (string, error) {
			if err := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true},
				lua.LNumber(round), lua.LString(text), lua.LNumber(steps), lua.LString(sessionID)); err != nil {
				return "", err
			}
			ret := L.Get(-1)
			L.Pop(1)
			if ret == lua.LNil || ret == lua.LFalse {
				return "", nil // accepted
			}
			return ret.String(), nil
		}
	}
	if gt, ok := spec.RawGetString("groups").(*lua.LTable); ok {
		gt.ForEach(func(_, v lua.LValue) {
			if g := strings.TrimSpace(v.String()); g != "" {
				sp.Groups = append(sp.Groups, g)
			}
		})
	}
	if tt, ok := spec.RawGetString("tools").(*lua.LTable); ok {
		tt.ForEach(func(_, v lua.LValue) {
			if s := strings.TrimSpace(v.String()); s != "" {
				sp.Tools = append(sp.Tools, s)
			}
		})
	}
	// The CALL's ctx, not a fresh one: cancelling the parent turn has to reach the child. Passing
	// context.Background() here is what made Ctrl-C look dead for as long as the child's own bound.
	return sp
}

// spawnCtx is the in-flight tool call's context. Spawn is reachable only from inside a tool call,
// so callCtx is set whenever this is reached; the fallback is here so a future caller that forgets
// to set it gets a working context rather than a nil-ctx panic deep in the run loop.
func (p *plugin) spawnCtx() context.Context {
	if p.callCtx != nil {
		return p.callCtx
	}
	return context.Background()
}

func (p *plugin) bridgeSpawn(L *lua.LState) int {
	p.requireCap(L, "spawn") // it runs a whole agent — must be declared in the manifest
	if p.env.Spawn == nil {
		return fail(L, "spawn: only available inside a tool call")
	}
	sp := p.spawnSpecFrom(L, L.CheckTable(1))
	res, err := p.env.Spawn(p.spawnCtx(), sp)
	if err != nil {
		return fail(L, "spawn: "+err.Error())
	}
	L.Push(spawnResultTable(L, res))
	return 1
}

// spawnResultTable is what a child's run looks like to Lua: magi.spawn returns it, and a staged
// tool's finish receives it.
func spawnResultTable(L *lua.LState, res port.SpawnResult) *lua.LTable {
	out := L.NewTable()
	L.SetField(out, "text", lua.LString(res.Text))
	L.SetField(out, "metrics", structuredToLua(L, res.Metrics))
	L.SetField(out, "verification", structuredToLua(L, res.Verification))
	L.SetField(out, "trial", lua.LBool(res.Trial))
	L.SetField(out, "snapshot", lua.LString(res.Snapshot))
	L.SetField(out, "model", lua.LString(res.Model))
	L.SetField(out, "provider", lua.LString(res.Provider))
	L.SetField(out, "session_id", lua.LString(res.SessionID))
	// Where the child worked. Empty when it shared the parent's directory; otherwise its own
	// checkout, which the caller takes what it wants from — magi does not merge it back.
	L.SetField(out, "workspace", lua.LString(res.Workspace))
	L.SetField(out, "branch", lua.LString(res.Branch))
	L.SetField(out, "base_commit", lua.LString(res.BaseCommit))
	L.SetField(out, "head_commit", lua.LString(res.HeadCommit))
	L.SetField(out, "steps", lua.LNumber(res.Steps))
	// The child's failure is reported, not swallowed: a plugin told nothing would read silence as
	// success.
	L.SetField(out, "err", lua.LString(res.Err))
	return out
}

// magi.child_steps(session_id) -> { {name=, args=, failed=, output=, output_bytes=}, … }
//
// What a child ACTUALLY DID, one entry per tool it ran, in order. The child's final message is its
// own account of its work; this is the work. A loop that decides whether to run another round needs
// to tell "ran the build, it failed" from "never ran the build", and both children end with a
// sentence that reads the same.
//
// output carries the raw result for a FAILED call and is empty for one that succeeded — the failing
// stderr is what the next round cannot reconstruct, and the succeeding output is the bulk of the
// bytes. output_bytes is set either way.
//
// Same gate as spawn: a tool call only, and only for children this call spawned.
func (p *plugin) bridgeChildSteps(L *lua.LState) int {
	p.requireCap(L, "spawn")
	if p.env.ChildSteps == nil {
		return fail(L, "child_steps: only available inside a tool call")
	}
	sid := strings.TrimSpace(L.CheckString(1))
	if sid == "" {
		return fail(L, "child_steps: session id is required")
	}
	steps, err := p.env.ChildSteps(p.spawnCtx(), sid)
	if err != nil {
		return fail(L, "child_steps: "+err.Error())
	}
	L.Push(stepsTable(L, steps))
	return 1
}

// stepsTable renders tool steps for Lua: {name=, args=(decoded), failed=, output=, output_bytes=}.
func stepsTable(L *lua.LState, steps []port.ChildStep) *lua.LTable {
	out := L.NewTable()
	for _, st := range steps {
		row := L.NewTable()
		L.SetField(row, "name", lua.LString(st.Name))
		// The arguments as the child sent them, decoded into a Lua table so a plugin can read a
		// field instead of parsing JSON in Lua. Undecodable args are handed over as the raw string
		// rather than dropped — a plugin seeing nothing would read it as "called with no args".
		var args any
		if json.Unmarshal(st.Args, &args) == nil {
			L.SetField(row, "args", goToLua(L, args))
		} else if len(st.Args) > 0 {
			L.SetField(row, "args", lua.LString(string(st.Args)))
		}
		L.SetField(row, "failed", lua.LBool(st.Failed))
		L.SetField(row, "pending", lua.LBool(st.Pending))
		if st.ApprovalBoundary {
			L.SetField(row, "approval_boundary", lua.LTrue)
		}
		if st.ReadOnly {
			L.SetField(row, "read_only", lua.LTrue)
		}
		L.SetField(row, "output", lua.LString(st.Output))
		L.SetField(row, "output_bytes", lua.LNumber(st.OutputBytes))
		if st.ResponseID != "" {
			L.SetField(row, "response", lua.LString(st.ResponseID))
			L.SetField(row, "call_order", lua.LNumber(st.CallOrder))
			L.SetField(row, "result_order", lua.LNumber(st.ResultOrder))
		}
		if st.Turn > 0 {
			L.SetField(row, "turn", lua.LNumber(st.Turn))
		}
		out.Append(row)
	}
	return out
}

// magi.council_enabled() -> bool — whether a council judges completion declarations here.
func (p *plugin) bridgeCouncilEnabled(L *lua.LState) int {
	L.Push(lua.LBool(p.host != nil && p.host.runtime.CouncilEnabled))
	return 1
}

// magi.register_declaration_gate{ check = function() return nil | "why not" end }
// The check runs when the agent declares the turn complete, BEFORE any council convenes,
// with magi.turn_steps() answering for the turn. A string refuses the declaration and is
// shown to the agent verbatim; nil lets it through. This is how a plugin door such as
// landing keeps its gates when the council owns the door (one door, not two).
func (p *plugin) bridgeRegisterDeclarationGate(L *lua.LState) int {
	p.requireCap(L, "tool")
	spec := L.CheckTable(1)
	fn, ok := spec.RawGetString("check").(*lua.LFunction)
	if !ok {
		L.RaiseError("register_declaration_gate: 'check' must be a function")
		return 0
	}
	p.gates = append(p.gates, fn)
	return 0
}

// magi.turn_steps() -> {{name=, args=, failed=, output=, output_bytes=}, ...}
// The tool calls of the turn this tool call belongs to, oldest first, the running one
// excluded. Only inside a tool call: a door that judges the turn (landing's `land`) reads
// what the turn did from the log, not from the agent's account of it.
func (p *plugin) bridgeTurnSteps(L *lua.LState) int {
	if p.env.TurnSteps == nil {
		return fail(L, "turn_steps: only available inside a tool call")
	}
	steps, err := p.env.TurnSteps(p.spawnCtx())
	if err != nil {
		return fail(L, "turn_steps: "+err.Error())
	}
	L.Push(stepsTable(L, steps))
	return 1
}

// magi.recent_tool_steps(sessions) -> { {session=, steps={ {name=, args=, failed=, output=, turn=}, … }}, … }
//
// The past tool calls of this plugin's own workspace, newest session first, for a background review
// (an idle hook) that learns from earlier work. Results come as the turn readers clip them. Needs the
// "history" capability; the host reads only the workspace it runs in.
func (p *plugin) bridgeRecentToolSteps(L *lua.LState) int {
	p.requireCap(L, "history")
	if p.host == nil || p.host.recentSteps == nil || p.host.runtime.Workdir == "" {
		return fail(L, "recent_tool_steps: unavailable in this host")
	}
	got, err := p.host.recentSteps(p.spawnCtx(), p.host.runtime.Workdir, L.OptInt(1, 4))
	if err != nil {
		return fail(L, "recent_tool_steps: "+err.Error())
	}
	out := L.NewTable()
	for _, s := range got {
		row := L.NewTable()
		L.SetField(row, "session", lua.LString(s.Session))
		L.SetField(row, "steps", stepsTable(L, s.Steps))
		out.Append(row)
	}
	L.Push(out)
	return 1
}

// magi.restore_child(session_id) -> { {path=, restored=, how=, reason=}, … }
//
// Puts back the files a child changed, so the next round of a loop starts from where the child
// found things. Best-effort, and every path is reported either way — a loop told only "done" would
// build its next round on a tree it believes is clean.
//
// It is NOT automatic. A failed attempt's leavings are sometimes the evidence the next round needs,
// and whether to keep them is the loop author's call, not the host's.
//
// Same gate as spawn and child_steps: a tool call only, and only for children this call spawned.
func (p *plugin) bridgeRestoreChild(L *lua.LState) int {
	p.requireCap(L, "spawn")
	if p.env.RestoreChild == nil {
		return fail(L, "restore_child: only available inside a tool call")
	}
	sid := strings.TrimSpace(L.CheckString(1))
	if sid == "" {
		return fail(L, "restore_child: session id is required")
	}
	paths, err := p.env.RestoreChild(p.spawnCtx(), sid)
	if err != nil {
		return fail(L, "restore_child: "+err.Error())
	}
	out := L.NewTable()
	for _, r := range paths {
		row := L.NewTable()
		L.SetField(row, "path", lua.LString(r.Path))
		L.SetField(row, "restored", lua.LBool(r.Restored))
		L.SetField(row, "how", lua.LString(r.How))
		L.SetField(row, "reason", lua.LString(r.Reason))
		out.Append(row)
	}
	L.Push(out)
	return 1
}

// magi.merge_child(session_id) -> true | nil, reason
//
// Applies a child's work onto the parent's tree, for a child spawned with workspace="clone". It is
// the commit range the child produced — the parent's own uncommitted changes sit below the baseline
// and do not come home wearing the child's name — applied with git's own three-way merge, so a real
// conflict arrives as conflict markers rather than as a silent overwrite. Nothing is committed in
// the parent: what lands is a working-tree change for a human to read.
//
// Never automatic, and same gate as the rest: this tool call's own children only.
func (p *plugin) bridgeMergeChild(L *lua.LState) int {
	p.requireCap(L, "spawn")
	if p.env.MergeChild == nil {
		return fail(L, "merge_child: only available inside a tool call")
	}
	sid := strings.TrimSpace(L.CheckString(1))
	if sid == "" {
		return fail(L, "merge_child: session id is required")
	}
	if err := p.env.MergeChild(p.spawnCtx(), sid); err != nil {
		return fail(L, "merge_child: "+err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}

// magi.spawn_all{ {…}, {…}, … } -> { {text=,session_id=,…}, … }
//
// Several children at once, in the order given back. Each entry takes the same fields magi.spawn
// does, EXCEPT review — see below.
//
// # Why a second function instead of making spawn concurrent
//
// A tool call holds the plugin's lock for its whole duration, because the Lua state is not
// concurrency-safe (luatool.go). Releasing it around a spawn would let a second tool call swap the
// per-call env out from under the first, and the two restores would then unwind in the wrong
// order — a hazard for the one thing the lock exists to prevent.
//
// So Lua is entered ONCE and left once, and the concurrency happens entirely in Go where nothing
// is shared: each child is its own session, its own run guard, its own scratch. The per-call step
// budget and the ownership set the sequential path already keeps are behind a mutex, so they hold
// across children without change.
//
// # No review here, and that is deliberate
//
// review re-enters Lua. Several children finishing at once would call it from several goroutines
// into one interpreter, which is exactly what the lock forbids. Serialising the callbacks would
// work and would also mean a child sits idle waiting for its turn to be judged — so the honest
// shape is: run them in parallel, read the footprints afterwards, and decide then.
//
// # Use it with workspace="clone"
//
// Two children writing one tree is not something to undo afterwards. This does not enforce that —
// a plugin may have good reason to run several READERS over the shared tree — but a parallel
// writer without its own checkout is the collision the isolation was built for.
// writingTools are the ones that change the tree. Named here rather than asked of the registry
// because this is a question about a spec, which is a list of names and nothing else — the child
// that would hold those tools does not exist yet.
var writingTools = map[string]bool{"write": true, "edit": true, "multiedit": true, "bash": true}

// refuseSharedWrites rejects a batch where more than one child could write the same tree.
//
// spawn_all runs its children at the same time, and a child with no workspace of its own works in
// the PARENT's directory. Two of those editing one file is a lost update nobody reports: each
// child's own account says it made its change, both are telling the truth about what they wrote,
// and one of the writes is gone. The parent's guard is no help either — it captures a file before
// and after on the assumption that one thing at a time touches it.
//
// Read-only children sharing the tree are fine and useful, which is why this asks what the child
// can DO rather than refusing the shared workspace outright. Refused rather than serialised: a
// caller who asked for parallel children and silently got sequential ones would be measuring the
// wrong thing, and the fix is one word (workspace="clone") in the spec they already wrote.
func refuseSharedWrites(specs []port.SpawnSpec) error {
	writers := 0
	for _, sp := range specs {
		if sp.Workspace == "clone" {
			continue // its own checkout: nothing to collide with
		}
		for _, t := range sp.Tools {
			if writingTools[t] {
				writers++
				break
			}
		}
	}
	if writers > 1 {
		return fmt.Errorf("spawn_all: %d children would write the PARENT's directory at the same "+
			"time, and one of their edits would be lost with both reporting success — give each "+
			"of them workspace=\"clone\" (read-only children may share the tree)", writers)
	}
	return nil
}

func (p *plugin) bridgeSpawnAll(L *lua.LState) int {
	p.requireCap(L, "spawn")
	if p.env.Spawn == nil {
		return fail(L, "spawn_all: only available inside a tool call")
	}
	list := L.CheckTable(1)
	var specs []port.SpawnSpec
	var perr string
	list.ForEach(func(_, v lua.LValue) {
		tbl, ok := v.(*lua.LTable)
		if !ok {
			perr = "spawn_all: every entry must be a table of the same fields magi.spawn takes"
			return
		}
		if tbl.RawGetString("review") != lua.LNil {
			// Say why rather than ignoring it: a caller whose judge silently never ran would read
			// every child's own account as though something had checked it.
			perr = "spawn_all: `review` cannot run here — it re-enters Lua and several children " +
				"finish at once. Read magi.child_steps afterwards and decide then."
			return
		}
		specs = append(specs, p.spawnSpecFrom(L, tbl))
	})
	if perr != "" {
		return fail(L, perr)
	}
	if len(specs) == 0 {
		return fail(L, "spawn_all: no children given")
	}
	if err := refuseSharedWrites(specs); err != nil {
		return fail(L, err.Error())
	}

	ctx := p.spawnCtx()
	results := make([]port.SpawnResult, len(specs))
	errs := make([]error, len(specs))
	var wg sync.WaitGroup
	for i := range specs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = p.env.Spawn(ctx, specs[i])
		}(i)
	}
	wg.Wait()

	out := L.NewTable()
	for i, r := range results {
		row := L.NewTable()
		L.SetField(row, "text", lua.LString(r.Text))
		L.SetField(row, "metrics", structuredToLua(L, r.Metrics))
		L.SetField(row, "verification", structuredToLua(L, r.Verification))
		L.SetField(row, "trial", lua.LBool(r.Trial))
		L.SetField(row, "snapshot", lua.LString(r.Snapshot))
		L.SetField(row, "model", lua.LString(r.Model))
		L.SetField(row, "provider", lua.LString(r.Provider))
		L.SetField(row, "session_id", lua.LString(r.SessionID))
		L.SetField(row, "steps", lua.LNumber(r.Steps))
		L.SetField(row, "workspace", lua.LString(r.Workspace))
		L.SetField(row, "branch", lua.LString(r.Branch))
		L.SetField(row, "base_commit", lua.LString(r.BaseCommit))
		L.SetField(row, "head_commit", lua.LString(r.HeadCommit))
		// One child failing does not fail the batch: the others did real work and the caller has
		// to be able to keep it. Each row says for itself how it ended.
		e := r.Err
		if errs[i] != nil {
			e = errs[i].Error()
		}
		L.SetField(row, "err", lua.LString(e))
		out.Append(row)
	}
	L.Push(out)
	return 1
}

// magi.register_mcp{name=, url=, headers={} | function}
func (p *plugin) bridgeRegisterMCP(L *lua.LState) int {
	p.requireCap(L, "mcp")
	if p.host == nil || p.host.mcpMgr == nil {
		L.RaiseError("register_mcp: MCP manager not available")
		return 0
	}

	spec := L.CheckTable(1)

	name := spec.RawGetString("name").String()
	if name == "" {
		L.RaiseError("register_mcp: 'name' is required")
		return 0
	}

	url := spec.RawGetString("url").String()
	if url == "" {
		L.RaiseError("register_mcp: 'url' is required")
		return 0
	}

	ctx := context.Background()
	switch hv := spec.RawGetString("headers").(type) {
	case *lua.LFunction:
		// Dynamic headers: the function is re-invoked on EVERY request so values
		// like magi.time()/magi.model() reflect request time, not setup time.
		fn := hv
		headersFn := func() map[string]string { return p.callHeaderFn(fn) }
		if err := p.host.mcpMgr.AddHTTPDynamic(ctx, name, url, headersFn); err != nil {
			L.RaiseError("register_mcp: %v", err)
			return 0
		}
	default:
		// Static headers table (or none).
		headers := map[string]string{}
		if tbl, ok := hv.(*lua.LTable); ok {
			tbl.ForEach(func(k, v lua.LValue) {
				if ks, ok := k.(lua.LString); ok {
					if vs, ok := v.(lua.LString); ok {
						headers[string(ks)] = string(vs)
					}
				}
			})
		}
		if err := p.host.mcpMgr.AddHTTP(ctx, name, url, headers); err != nil {
			L.RaiseError("register_mcp: %v", err)
			return 0
		}
	}

	p.logf(fmt.Sprintf("Registered MCP server: %s at %s", name, url))
	return 0
}

// knownEvents are the lifecycle points the host fires (magi.on validates
// against these so a typo'd event name is caught at registration).
var knownEvents = map[string]bool{
	"inventory_routine": true, // synchronous planner, called on the installed dummy plug
	"startup":           true, // after plugins load, before the first turn (UI ready)
	"shutdown":          true, // on exit
	"session_start":     true, // a new top-level session was created
	// Observation events (payload table arg; fired asynchronously off the turn
	// path, best-effort): conversation milestones for observer-style plugins.
	"routine_impressions": true,
	"user_message":        true, // {session=, text=} — a genuine user prompt was submitted
	"turn_finished":       true, // {session=, text=} — a top-level turn ended (text = final assistant answer)
	"context_compacted":   true, // {session=, summary=} — conversation context was compacted into a summary
	"tool_finished":       true, // {session, tool, args, ok, call_id, parallel_batch, parallel_size, order_known, background}
	"idle":                true, // {idle_seconds=} — no user prompt and no turn in flight for the idle period (default 30m), once per quiet period
}

// magi.on(event, fn) — register a lifecycle handler the host calls at `event`.
func (p *plugin) bridgeOn(L *lua.LState) int {
	event := L.CheckString(1)
	if !knownEvents[event] {
		L.RaiseError("on: unknown event %q (known: startup, shutdown, session_start, user_message, turn_finished, context_compacted, idle)", event)
		return 0
	}
	if event == "idle" && p.host != nil {
		p.host.ensureIdleWatch()
	}
	fn, ok := L.Get(2).(*lua.LFunction)
	if !ok {
		L.RaiseError("on: second argument must be a function")
		return 0
	}
	if p.hooks == nil {
		p.hooks = map[string][]*lua.LFunction{}
	}
	p.hooks[event] = append(p.hooks[event], fn)
	return 0
}

// magi.ask{title=, fields={ {name=,type=,label=,options={},default=}, … }} →
// answers table. Interactive prompt rendered by the host; errors when no terminal
// is available (headless) so the plugin can fall back.
func (p *plugin) bridgeAsk(L *lua.LState) int {
	if p.host == nil || p.host.prompter == nil {
		return fail(L, "ask: no interactive prompt available")
	}
	spec := L.CheckTable(1)
	s := prompt.Spec{Title: spec.RawGetString("title").String()}
	if ft, ok := spec.RawGetString("fields").(*lua.LTable); ok {
		// A missing Lua key returns LNil, whose .String() is the literal "nil" — which
		// would slip past prompt.go's empty-label fallback and render "› nil". Normalize
		// absent values to "" so the fallback (label == "" → Name) works.
		str := func(v lua.LValue) string {
			if v == lua.LNil {
				return ""
			}
			return v.String()
		}
		ft.ForEach(func(_, fv lua.LValue) {
			ftbl, ok := fv.(*lua.LTable)
			if !ok {
				return
			}
			f := prompt.Field{
				Name:    str(ftbl.RawGetString("name")),
				Type:    str(ftbl.RawGetString("type")),
				Label:   str(ftbl.RawGetString("label")),
				Default: str(ftbl.RawGetString("default")),
			}
			if opts, ok := ftbl.RawGetString("options").(*lua.LTable); ok {
				opts.ForEach(func(_, ov lua.LValue) {
					if os, ok := ov.(lua.LString); ok {
						f.Options = append(f.Options, string(os))
					}
				})
			}
			s.Fields = append(s.Fields, f)
		})
	}
	ans, err := p.host.prompter.Ask(s)
	if err != nil {
		return fail(L, "ask: "+err.Error())
	}
	out := L.NewTable()
	for k, v := range ans {
		L.SetField(out, k, goToLua(L, v))
	}
	L.Push(out)
	return 1
}

// magi.set_llm_headers(table | function) — inject custom headers into LLM
// backend requests. A table is static; a function is re-invoked per request so
// values like a rotating SSO token reflect request time.
func (p *plugin) bridgeSetLLMHeaders(L *lua.LState) int {
	if p.host == nil || p.host.llmReg == nil {
		L.RaiseError("set_llm_headers: LLM header registry not available")
		return 0
	}
	switch v := L.Get(1).(type) {
	case *lua.LFunction:
		fn := v
		p.host.llmReg.AddLLMHeaders(func() map[string]string { return p.callHeaderFn(fn) })
	case *lua.LTable:
		static := map[string]string{}
		v.ForEach(func(k, val lua.LValue) {
			if ks, ok := k.(lua.LString); ok {
				if vs, ok := val.(lua.LString); ok {
					static[string(ks)] = string(vs)
				}
			}
		})
		p.host.llmReg.AddLLMHeaders(func() map[string]string { return static })
	default:
		L.RaiseError("set_llm_headers: argument must be a table or function")
		return 0
	}
	p.logf("[" + p.name + "] set custom LLM headers")
	return 0
}

// callHeaderFn invokes a plugin's dynamic-headers Lua function under the plugin
// lock (gopher-lua states are not concurrency-safe) and returns the resulting
// string→string map. Errors and non-table results yield no headers.
func (p *plugin) callHeaderFn(fn *lua.LFunction) map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	L := p.L
	if L == nil {
		return nil // plugin unloaded
	}
	if err := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}); err != nil {
		p.logf(fmt.Sprintf("register_mcp: headers function error: %v", err))
		return nil
	}
	result := L.Get(-1)
	L.Pop(1)
	out := map[string]string{}
	if tbl, ok := result.(*lua.LTable); ok {
		tbl.ForEach(func(k, v lua.LValue) {
			if ks, ok := k.(lua.LString); ok {
				if vs, ok := v.(lua.LString); ok {
					out[string(ks)] = string(vs)
				}
			}
		})
	}
	return out
}

// magi.register_context_provider{name=, provide=function(query)}
func (p *plugin) bridgeRegisterContextProvider(L *lua.LState) int {
	p.requireCap(L, "context-provider")
	if p.host == nil || p.host.contextReg == nil {
		L.RaiseError("register_context_provider: context provider registry not available")
		return 0
	}

	spec := L.CheckTable(1)

	name := spec.RawGetString("name").String()
	if name == "" {
		L.RaiseError("register_context_provider: 'name' is required")
		return 0
	}

	fn, ok := spec.RawGetString("provide").(*lua.LFunction)
	if !ok {
		L.RaiseError("register_context_provider: 'provide' must be a function")
		return 0
	}

	provider := &luaContextProvider{
		plugin: p,
		name:   name,
		fn:     fn,
	}

	p.host.contextReg.RegisterContextProvider(provider)
	p.logf(fmt.Sprintf("Registered context provider: %s", name))
	return 0
}

// magi.register_compaction_advisor{name=, advise=function(query) return text end}
// query = {session_id=, workdir=}. The returned text is handed to the summariser when the core
// folds older context or condenses the running brief; the core does not interpret it.
func (p *plugin) bridgeRegisterCompactionAdvisor(L *lua.LState) int {
	p.requireCap(L, "context-provider")
	var reg CompactionAdvisorRegistry
	if p.host != nil {
		reg, _ = p.host.contextReg.(CompactionAdvisorRegistry)
	}
	if reg == nil {
		// Advice is optional: a host that takes none (magi -doctor, an embedding without compaction)
		// must still load the plugin.
		p.logf("register_compaction_advisor: this host takes no compaction advisors; skipped")
		return 0
	}
	spec := L.CheckTable(1)
	name := spec.RawGetString("name").String()
	if name == "" || spec.RawGetString("name") == lua.LNil {
		L.RaiseError("register_compaction_advisor: 'name' is required")
		return 0
	}
	fn, ok := spec.RawGetString("advise").(*lua.LFunction)
	if !ok {
		L.RaiseError("register_compaction_advisor: 'advise' must be a function")
		return 0
	}
	reg.RegisterCompactionAdvisor(&luaCompactionAdvisor{plugin: p, name: name, fn: fn})
	p.logf(fmt.Sprintf("Registered compaction advisor: %s", name))
	return 0
}

// magi.register_command{name=, description=, execute=function(args) ... end}
// Registers a TUI slash command (name "login" → /login). execute receives the
// whitespace-split tokens after the command as an array; return a non-empty
// string to signal an error, or nil for success.
func (p *plugin) bridgeRegisterCommand(L *lua.LState) int {
	p.requireCap(L, "command")
	spec := L.CheckTable(1)

	name := spec.RawGetString("name").String()
	if name == "" || spec.RawGetString("name") == lua.LNil {
		L.RaiseError("register_command: 'name' is required")
		return 0
	}
	desc := ""
	if d := spec.RawGetString("description"); d != lua.LNil {
		desc = d.String()
	}
	fn, ok := spec.RawGetString("execute").(*lua.LFunction)
	if !ok {
		L.RaiseError("register_command: 'execute' must be a function")
		return 0
	}

	p.commands = append(p.commands, &luaCommand{
		plugin: p, name: strings.TrimPrefix(name, "/"), description: desc, fn: fn,
	})
	p.logf(fmt.Sprintf("Registered command: /%s", strings.TrimPrefix(name, "/")))
	return 0
}

// magi.register_doctor_probes{name = function() return status, detail end, ...}
// Registers one or more environment checks that `magi -doctor` runs and folds into
// its report — e.g. an SSO plugin verifying its cached token. Each value is a
// function returning (status, detail) where status is ok|warn|fail|info. Gated on
// the "doctor" capability. Probes are collected at load time, so -doctor can gather
// them without firing plugin startup handlers (no interactive auth during a check).
func (p *plugin) bridgeRegisterDoctorProbes(L *lua.LState) int {
	p.requireCap(L, "doctor")
	spec := L.CheckTable(1)
	n := 0
	spec.ForEach(func(k, v lua.LValue) {
		name, ok := k.(lua.LString)
		if !ok || string(name) == "" {
			return
		}
		fn, ok := v.(*lua.LFunction)
		if !ok {
			return
		}
		p.probes = append(p.probes, &luaDoctorProbe{plugin: p, name: string(name), fn: fn})
		n++
	})
	if n == 0 {
		L.RaiseError("register_doctor_probes: expected a table of {name = function}")
		return 0
	}
	p.logf(fmt.Sprintf("Registered %d doctor probe(s)", n))
	return 0
}

// magi.register_slot{ target = "knowledge", title = "...", description = "...", query = function() ... end, execute = function(action_id) ... end }
func (p *plugin) bridgeRegisterSlot(L *lua.LState) int {
	spec := L.CheckTable(1)

	target := spec.RawGetString("target").String()
	if target == "" || spec.RawGetString("target") == lua.LNil {
		L.RaiseError("register_slot: 'target' is required")
		return 0
	}

	title := spec.RawGetString("title").String()
	if title == "" || spec.RawGetString("title") == lua.LNil {
		title = p.name
	}

	desc := ""
	if d := spec.RawGetString("description"); d != lua.LNil {
		desc = d.String()
	}

	var queryFn *lua.LFunction
	if q, ok := spec.RawGetString("query").(*lua.LFunction); ok {
		queryFn = q
	}

	var execFn *lua.LFunction
	if ex, ok := spec.RawGetString("execute").(*lua.LFunction); ok {
		execFn = ex
	}

	id := p.name
	if rawID := spec.RawGetString("id"); rawID != lua.LNil && rawID.String() != "" {
		id = rawID.String()
	}

	p.slots = append(p.slots, &luaSlot{
		plugin:      p,
		id:          id,
		target:      target,
		title:       title,
		description: desc,
		queryFn:     queryFn,
		executeFn:   execFn,
	})
	p.logf(fmt.Sprintf("Registered UI slot target=%q id=%q", target, id))
	return 0
}

func (p *plugin) bridgeNotifySlotChange(L *lua.LState) int {
	target := L.OptString(1, "")
	if p.host != nil && p.host.slotChangeNotifier != nil {
		p.host.slotChangeNotifier(target, p.name)
	}
	return 0
}

func (p *plugin) bridgeLog(L *lua.LState) int {
	line := "[" + p.name + "] " + L.ToString(1)
	if p.capture != nil {
		if p.capture.Len() > 0 {
			p.capture.WriteByte('\n')
		}
		p.capture.WriteString(line)
	}
	if p.logf != nil {
		p.logf(line)
	}
	return 0
}

func (p *plugin) bridgeWorkdir(L *lua.LState) int {
	L.Push(lua.LString(p.env.Workdir))
	return 1
}

// magi.model() -> string
func (p *plugin) bridgeModel(L *lua.LState) int {
	if p.host != nil {
		L.Push(lua.LString(p.host.runtimeModel()))
	} else {
		L.Push(lua.LString(""))
	}
	return 1
}

// magi.set_model(model) -> true | (nil, err)
// Changes the current session's active model at runtime (and persists it, like the
// /route editor). Gated on config:write:model since it writes the top-level `model`
// key; a plugin always holds write over its own [plugins.<name>] section but must be
// granted config:write:model to steer the session model.
func (p *plugin) bridgeSetModel(L *lua.LState) int {
	if p.host == nil || p.host.modelReg == nil {
		return fail(L, "set_model: model registry not available")
	}
	model := strings.TrimSpace(L.CheckString(1))
	if model == "" {
		return fail(L, "set_model: model must be a non-empty string")
	}
	if !p.perms.allowConfigWrite("model") {
		return fail(L, "permission denied: config:write:model")
	}
	if err := p.host.modelReg.SetModel(model); err != nil {
		return fail(L, "set_model: "+err.Error())
	}
	p.host.setRuntimeModel(model) // keep magi.model() in sync
	p.logf("[" + p.name + "] set session model: " + model)
	L.Push(lua.LTrue)
	return 1
}

// magi.set_context_window(tokens[, model]) -> true | (nil, err)
// Overrides the context window (in tokens) magi uses for a model — e.g. a plugin that
// learns the real window from an in-house model API the built-in backend prober can't
// reach, then pushes it so the footer gauge and ratio-based auto-compaction use the true
// size. tokens <= 0 sets the window to unlimited/unknown. An omitted or empty model
// targets the session's current model (the common case). The override blocks a later lazy
// backend probe from clobbering it; it is a runtime value, so a plugin re-applies it (e.g.
// on session_start) rather than relying on persistence. Gated on config:write:model — same
// grant as set_model, since it writes model metadata.
func (p *plugin) bridgeSetContextWindow(L *lua.LState) int {
	if p.host == nil || p.host.modelReg == nil {
		return fail(L, "set_context_window: model registry not available")
	}
	tokens := L.CheckInt(1)
	model := strings.TrimSpace(L.OptString(2, ""))
	if !p.perms.allowConfigWrite("model") {
		return fail(L, "permission denied: config:write:model")
	}
	if err := p.host.modelReg.SetContextWindow(model, tokens); err != nil {
		return fail(L, "set_context_window: "+err.Error())
	}
	target := model
	if target == "" {
		target = "session model"
	}
	p.logf(fmt.Sprintf("[%s] set context window: %s = %d", p.name, target, tokens))
	L.Push(lua.LTrue)
	return 1
}

// magi.set_user_label(name) -> true | (nil, err)
// Sets the display name shown for the user in the transcript (replacing the default
// "you") — e.g. an SSO plugin injecting the authenticated username. Gated on the
// "ui" capability (a UI-touching primitive class), like register_command's
// "command" cap. An empty name is rejected so a failed lookup can't blank the label.
func (p *plugin) bridgeSetUserLabel(L *lua.LState) int {
	p.requireCap(L, "ui")
	if p.host == nil || p.host.userReg == nil {
		return fail(L, "set_user_label: user label registry not available")
	}
	label := strings.TrimSpace(L.CheckString(1))
	if label == "" {
		return fail(L, "set_user_label: name must be a non-empty string")
	}
	p.host.userReg.SetUserLabel(label)
	p.logf("[" + p.name + "] set user label: " + label)
	L.Push(lua.LTrue)
	return 1
}

// magi.reload_config() -> true | (nil, err)
// Re-reads the user's config.toml and applies what can take effect live — currently
// the session model. A parse error is returned as (nil, err) and the running session
// keeps its settings (so a corrupt edit can't silently blank the model). Other
// settings (routing, base URLs, plugin reloads) still require a restart. Gated on
// config:write:model since it can change the session model.
func (p *plugin) bridgeReloadConfig(L *lua.LState) int {
	if p.host == nil || p.host.configPath == "" {
		return fail(L, "reload_config: config path not available")
	}
	if !p.perms.allowConfigWrite("model") {
		return fail(L, "permission denied: config:write:model")
	}
	v, ok, err := readConfigKey(p.host.configPath, "model")
	if err != nil {
		return fail(L, "reload_config: cannot parse config: "+err.Error())
	}
	if ok {
		if s, isStr := v.(string); isStr {
			if s = strings.TrimSpace(s); s != "" {
				if p.host.modelReg != nil {
					if err := p.host.modelReg.SetModel(s); err != nil {
						return fail(L, "reload_config: "+err.Error())
					}
				}
				p.host.setRuntimeModel(s)
			}
		}
	}
	p.host.pushUIEffect("reload_config")
	p.logf("[" + p.name + "] reload config")
	L.Push(lua.LTrue)
	return 1
}

// magi.clear_transcript() -> true
// Queues a UI effect that clears the visible transcript back to the splash screen
// (the on-disk session is untouched). A plugin's /logout command uses this to return
// the user to a clean start. UI-only, so it needs no capability grant.
func (p *plugin) bridgeClearTranscript(L *lua.LState) int {
	if p.host == nil {
		return fail(L, "clear_transcript: unavailable")
	}
	p.host.pushUIEffect("clear_transcript")
	p.logf("[" + p.name + "] clear transcript")
	L.Push(lua.LTrue)
	return 1
}

// magi.platform() -> string
func (p *plugin) bridgePlatform(L *lua.LState) int {
	if p.host != nil && p.host.runtime.Platform != "" {
		L.Push(lua.LString(p.host.runtime.Platform))
	} else {
		L.Push(lua.LString(runtime.GOOS))
	}
	return 1
}

// magi.time() -> string (ISO8601)
func (p *plugin) bridgeTime(L *lua.LState) int {
	now := time.Now().UTC()
	if L.OptString(1, "") == "unix" {
		L.Push(lua.LNumber(now.Unix()))
	} else {
		L.Push(lua.LString(now.Format(time.RFC3339)))
	}
	return 1
}

// magi.nonce(nbytes?) -> hex string of nbytes random bytes (default 16 → 32 hex chars).
// Cryptographically random (crypto/rand). Lua's math.random is deterministically seeded
// in the sandbox (os is removed, so it can't seed from the clock), so plugins MUST use
// this — not math.random — for OAuth/PKCE state, CSRF tokens, request IDs, etc.
func (p *plugin) bridgeNonce(L *lua.LState) int {
	n := 16
	if v := L.Get(1); v != lua.LNil {
		n = int(lua.LVAsNumber(v))
	}
	if n < 1 {
		n = 16
	}
	if n > 256 {
		n = 256
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fail(L, "nonce: "+err.Error())
	}
	L.Push(lua.LString(hex.EncodeToString(b)))
	return 1
}

// magi.read_file(path) -> content | (nil, error)
func (p *plugin) bridgeReadFile(L *lua.LState) int {
	rel := L.CheckString(1)
	abs, ok := p.resolve(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSRead(rel) {
		return fail(L, "permission denied: fs:read "+rel)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return fail(L, err.Error())
	}
	L.Push(lua.LString(string(b)))
	return 1
}

type exploreCitationRootKey struct{}

func (p *plugin) bridgeExploreComparison(L *lua.LState) int {
	p.requireCap(L, "call_tools")
	fn := L.CheckFunction(1)
	if p.env.ExploreComparison == nil {
		return fail(L, "explore comparison requires an active tool call")
	}
	var callbackErr error
	err := p.env.ExploreComparison(p.spawnCtx(), func(ctx context.Context, source port.ExploreComparison) {
		previous := p.callCtx
		p.callCtx = context.WithValue(ctx, exploreCitationRootKey{}, source.Root)
		defer func() { p.callCtx = previous }()
		callbackErr = L.CallByParam(lua.P{Fn: fn, NRet: 2, Protect: true},
			lua.LString(source.Revision), lua.LString(source.Tree))
	})
	if err != nil {
		return fail(L, err.Error())
	}
	if callbackErr != nil {
		return fail(L, callbackErr.Error())
	}
	return 2
}

// magi.scoped_line_exists(directory, path, number) validates a citation without returning file content.
func (p *plugin) bridgeScopedLineExists(L *lua.LState) int {
	dir, path, line := L.CheckString(1), L.CheckString(2), L.CheckInt(3)
	valid := func() bool {
		if line < 1 || p.env.Workdir == "" || !filepath.IsLocal(dir) || filepath.Clean(dir) == "." ||
			!filepath.IsLocal(path) || !p.perms.allowFSRead(filepath.ToSlash(filepath.Join(dir, path))) {
			return false
		}
		workdir := p.env.Workdir
		if root, ok := p.spawnCtx().Value(exploreCitationRootKey{}).(string); ok {
			workdir = root
		}
		workspace, err := os.OpenRoot(workdir)
		if err != nil {
			return false
		}
		defer workspace.Close()
		root, err := workspace.OpenRoot(dir)
		if err != nil {
			return false
		}
		defer root.Close()
		info, err := root.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		file, err := root.Open(path)
		if err != nil {
			return false
		}
		defer file.Close()
		const maxCitationBytes = 1 << 20
		body, err := io.ReadAll(io.LimitReader(file, maxCitationBytes+1))
		if err != nil || len(body) == 0 || len(body) > maxCitationBytes {
			return false
		}
		lines := bytes.Count(body, []byte{'\n'})
		if body[len(body)-1] != '\n' {
			lines++
		}
		return line <= lines
	}
	L.Push(lua.LBool(valid()))
	return 1
}

// magi.list_files(dir) -> {names…} | (nil, error)
//
// Names only, one level, no recursion — the missing half of fs:read. A plugin could already read
// any file under its grant but could not learn what was there, so every plugin that needed to know
// kept its own ledger of what it had written and consulted THAT instead of the directory. engram's
// skill index is one: skills written by a person, or by another companion, were on disk and
// invisible to it, so it re-learned them under new names. A ledger that cannot see what it claims
// to describe is the failure this removes.
//
// It widens no grant. The check is allowFSRead, the same one read_file makes, and a name is
// strictly less than the contents this plugin may already fetch. A directory outside the grant
// answers "permission denied" rather than an empty list — "nothing there" and "not allowed to
// look" are different answers and a caller that cannot tell them apart will act on the wrong one.
//
// Directories come back with a trailing "/", so a caller can tell a skill folder from a loose file
// without a second call it has no API for.
func (p *plugin) bridgeListFiles(L *lua.LState) int {
	rel := L.CheckString(1)
	abs, ok := p.resolve(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSRead(rel) {
		return fail(L, "permission denied: fs:read "+rel)
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return fail(L, err.Error())
	}
	out := L.NewTable()
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out.Append(lua.LString(name))
	}
	L.Push(out)
	return 1
}

// magi.write_file(path, content[, create_only]) -> true | (nil, error)
func (p *plugin) bridgeWriteFile(L *lua.LState) int {
	rel := L.CheckString(1)
	content := L.CheckString(2)
	abs, ok := p.resolve(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSWrite(rel) {
		return fail(L, "permission denied: fs:write "+rel)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return fail(L, err.Error())
	}
	write := atomicfile.Write
	if L.OptBool(3, false) {
		write = atomicfile.Create
	}
	if err := write(abs, []byte(content), 0o644); err != nil {
		return fail(L, err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}

// resolve maps a plugin-supplied path to an absolute path inside the session
// workdir, rejecting escapes.
func (p *plugin) resolve(rel string) (string, bool) {
	base := filepath.Clean(p.env.Workdir)
	if base == "" || base == "." {
		return "", false
	}
	var abs string
	if filepath.IsAbs(rel) {
		abs = filepath.Clean(rel)
	} else {
		abs = filepath.Clean(filepath.Join(base, rel))
	}
	r, err := filepath.Rel(base, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	// Lexical containment is not enough: a symlink INSIDE the workdir pointing out of it — common in
	// a cloned/untrusted repo — is lexically clean, but os.ReadFile/os.WriteFile/os.RemoveAll follow
	// it out. Resolve the real path (the link itself if it exists, else its deepest existing
	// ancestor for a not-yet-created write) and re-check against the resolved base — real path vs
	// real path, the guard the builtin file tools already use.
	target := abs
	if _, lerr := os.Lstat(abs); lerr != nil {
		target = filepath.Dir(abs)
	}
	if realBase, e1 := filepath.EvalSymlinks(base); e1 == nil {
		if realTarget, e2 := filepath.EvalSymlinks(target); e2 == nil {
			if rr, rerr := filepath.Rel(realBase, realTarget); rerr != nil || rr == ".." ||
				strings.HasPrefix(rr, ".."+string(filepath.Separator)) {
				return "", false
			}
		}
	}
	return abs, true
}

func fail(L *lua.LState, msg string) int {
	L.Push(lua.LNil)
	L.Push(lua.LString(msg))
	return 2
}

// analyzeTimeout bounds one magi.analyze sidecar call. Generous: observer
// plugins run analysis off the turn path (the host's event worker), so a slow
// local model hurts only later observations, never the conversation. Sized for
// long answers: Engram reflections wrote 10-15k output tokens at ~120 tokens/s
// (76-110 s), and under the old 2-minute bound every longer one was cut at
// exactly 2m0s, so the reflection inbox and the dream queue never drained
// (2026-11-23). Six minutes holds about twice the longest one that finished.
const analyzeTimeout = 6 * time.Minute

// magi.analyze{system=, text=, model=?} → raw response text. A one-shot,
// tool-free LLM call for observation-style plugins (lesson/skill extraction).
// It cannot see the session, register tools, or mutate anything — it is a pure
// text→text sidecar on the configured backend.
func (p *plugin) bridgeAnalyze(L *lua.LState) int {
	return p.analyze(L, false)
}

func (p *plugin) bridgeAnalyzeMeasured(L *lua.LState) int {
	return p.analyze(L, true)
}

func (p *plugin) analyze(L *lua.LState, measured bool) int {
	p.requireCap(L, "analyze") // it spends LLM tokens — must be declared in the manifest
	if p.host == nil || p.host.analyzer == nil {
		return fail(L, "analyze: no analyzer available")
	}
	request := readAnalyzeRequest(L.CheckTable(1))
	if strings.TrimSpace(request.text) == "" {
		return fail(L, "analyze: text is required")
	}
	ctx, cancel := context.WithTimeout(p.spawnCtx(), analyzeTimeout)
	defer cancel()
	out, metrics, err := p.runAnalysis(ctx, request)
	if measured {
		result := L.NewTable()
		L.SetField(result, "text", lua.LString(out))
		L.SetField(result, "metrics", structuredToLua(L, metrics))
		if err != nil {
			L.SetField(result, "error", lua.LString(err.Error()))
		}
		L.Push(result)
		return 1
	}
	if err != nil {
		return fail(L, "analyze: "+err.Error())
	}
	L.Push(lua.LString(out))
	return 1
}

type analyzeRequest struct {
	system, text, model, label string
	maxOutputTokens            int
}

func readAnalyzeRequest(spec *lua.LTable) analyzeRequest {
	str := func(key string) string {
		if value := spec.RawGetString(key); value != lua.LNil {
			return value.String()
		}
		return ""
	}
	return analyzeRequest{system: str("system"), text: str("text"), model: str("model"), label: str("label")}
}

func (p *plugin) runAnalysis(ctx context.Context, request analyzeRequest) (out string, metrics port.RunMetrics, err error) {
	started := time.Now()
	if analyzer, ok := p.host.analyzer.(interface {
		AnalyzeLimited(context.Context, string, string, string, int) (string, port.RunMetrics, error)
	}); ok && request.maxOutputTokens > 0 {
		out, metrics, err = analyzer.AnalyzeLimited(ctx, request.system, request.text, request.model, request.maxOutputTokens)
	} else if analyzer, ok := p.host.analyzer.(MeasuredAnalyzer); ok {
		out, metrics, err = analyzer.AnalyzeMeasured(ctx, request.system, request.text, request.model)
	} else {
		out, err = p.host.analyzer.Analyze(ctx, request.system, request.text, request.model)
		metrics = port.RunMetrics{Calls: 1, ElapsedMS: time.Since(started).Milliseconds()}
	}
	if p.host.onAnalyze != nil {
		p.host.onAnalyze(AnalyzeUsage{Plugin: p.name, Label: request.label, Metrics: metrics, Err: err})
	}
	return
}

// analyze_async runs one sidecar request per plugin outside the Lua lock.
func (p *plugin) bridgeAnalyzeAsync(L *lua.LState) int {
	p.requireCap(L, "analyze")
	spec := L.CheckTable(1)
	request, callback := readAnalyzeRequest(spec), L.CheckFunction(2)
	if limit, ok := spec.RawGetString("max_output_tokens").(lua.LNumber); ok && limit > 0 {
		request.maxOutputTokens = min(512, int(limit))
	}
	if p.host == nil || p.host.analyzer == nil {
		return fail(L, "analyze: no analyzer available")
	}
	if strings.TrimSpace(request.text) == "" {
		return fail(L, "analyze: text is required")
	}
	if p.cancelAnalysis != nil {
		return fail(L, "analyze: another asynchronous request is active")
	}
	ctx, cancel := context.WithTimeout(p.spawnCtx(), analyzeTimeout)
	p.cancelAnalysis = cancel
	p.host.beginEvent()
	go func() {
		defer p.host.endEvent()
		defer cancel()
		out, metrics, err := p.runAnalysis(ctx, request)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.cancelAnalysis = nil
		if p.L == nil {
			return
		}
		result, problem := lua.LValue(lua.LString(out)), lua.LValue(lua.LNil)
		if err != nil {
			result, problem = lua.LNil, lua.LString("analyze: "+err.Error())
		}
		if err := p.L.CallByParam(lua.P{Fn: callback, NRet: 0, Protect: true}, result, problem, lua.LNumber(metrics.Input+metrics.Output)); err != nil {
			p.logf(fmt.Sprintf("[%s] analyze_async: %v", p.name, err))
		}
	}()
	L.Push(lua.LTrue)
	return 1
}

// magi.propose_experience{scope=?, memories={{text=,tags={..}},…}, skills={{name=,description=,body=},…}}
// → true (or nil, err). Writes a contribution immediately to the experience
// store (project by default). Managed corrections use apply_experience instead.
// Capability "experience".
func (p *plugin) bridgeProposeExperience(L *lua.LState) int {
	p.requireCap(L, "experience")
	if p.host == nil || p.host.experience == nil {
		return fail(L, "propose_experience: no experience store available")
	}
	spec := L.CheckTable(1)
	var c port.Contribution
	c.Source = "plugin:" + p.name
	if v := spec.RawGetString("scope"); v != lua.LNil {
		c.Scope = v.String()
	}
	if mt, ok := spec.RawGetString("memories").(*lua.LTable); ok {
		mt.ForEach(func(_, v lua.LValue) {
			t, ok := v.(*lua.LTable)
			if !ok {
				return
			}
			m := port.Memory{Text: t.RawGetString("text").String()}
			if tags, ok := t.RawGetString("tags").(*lua.LTable); ok {
				tags.ForEach(func(_, tv lua.LValue) { m.Tags = append(m.Tags, tv.String()) })
			}
			if strings.TrimSpace(m.Text) != "" && m.Text != "nil" {
				c.Memories = append(c.Memories, m)
			}
		})
	}
	if st, ok := spec.RawGetString("skills").(*lua.LTable); ok {
		st.ForEach(func(_, v lua.LValue) {
			t, ok := v.(*lua.LTable)
			if !ok {
				return
			}
			s := port.Skill{
				Name:        t.RawGetString("name").String(),
				Description: t.RawGetString("description").String(),
				Body:        t.RawGetString("body").String(),
			}
			if strings.TrimSpace(s.Name) != "" && s.Name != "nil" {
				c.Skills = append(c.Skills, s)
			}
		})
	}
	if len(c.Memories) == 0 && len(c.Skills) == 0 {
		return fail(L, "propose_experience: nothing to propose")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.host.experience.Propose(ctx, c); err != nil {
		return fail(L, "propose_experience: "+err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}

// magi.notify(session, text) → true (or nil, err). Appends a system note to the
// session transcript (rendered as a ⟳ note; the model sees it next turn) — the
// active-notification channel for observer plugins ("skill saved — reply N to
// undo"). Capability "notify": it injects text into the conversation.
func (p *plugin) bridgeNotify(L *lua.LState) int {
	p.requireCap(L, "notify")
	if p.host == nil || p.host.notify == nil {
		return fail(L, "notify: no notification channel available")
	}
	sid, text := L.CheckString(1), L.CheckString(2)
	if strings.TrimSpace(sid) == "" || strings.TrimSpace(text) == "" {
		return fail(L, "notify: session and text are required")
	}
	p.host.notify(sid, text)
	L.Push(lua.LTrue)
	return 1
}

// magi.finish([session]) → true (or nil, err). Ends the turn the calling tool runs in: the loop
// finishes after this step instead of waiting for the model's next step to carry no call.
//
// Only from inside a tool call, where the session is known (the argument may name it, and must
// match). Capability "notify" — it steers the conversation the way a note does. Live (Excel,
// 2026-09-07): with no such door, `land` answered "you may end here" and the model re-called it
// seven times, byte for byte, before the repeat guard stopped it.
func (p *plugin) bridgeFinish(L *lua.LState) int {
	p.requireCap(L, "notify")
	if p.host == nil || p.host.finish == nil {
		return fail(L, "finish: no turn to end from here (the host offers no finish door)")
	}
	sid := string(p.env.SessionID)
	if sid == "" {
		return fail(L, "finish: only available inside a tool call")
	}
	if want := strings.TrimSpace(L.OptString(1, "")); want != "" && want != sid {
		return fail(L, "finish: that is not the session this tool is running in")
	}
	p.host.finish(sid)
	L.Push(lua.LTrue)
	return 1
}

// magi.remove_file(rel, nonRecursive?) → true (or nil, err). Pass true to
// preserve non-empty directories when undoing generated files and related
// artifacts (e.g. engram retracting a just-saved skill). Same fs:write grant
// and workdir confinement as write_file.
func (p *plugin) bridgeRemoveFile(L *lua.LState) int {
	rel := L.CheckString(1)
	abs, ok := p.resolve(rel)
	if !ok {
		return failPath(L, rel)
	}
	if !p.perms.allowFSWrite(rel) {
		return fail(L, "permission denied: fs:write "+rel)
	}
	remove := os.RemoveAll
	if L.OptBool(2, false) {
		remove = os.Remove
	}
	if err := remove(abs); err != nil {
		return fail(L, err.Error())
	}
	L.Push(lua.LTrue)
	return 1
}

// magi.json_decode(s) → table (or nil, err). JSON decoding for plugins that
// parse structured sidecar output; the sandbox has no require/package, so a
// pure-Lua JSON library isn't an option.
func (p *plugin) bridgeJSONDecode(L *lua.LState) int {
	var v any
	if err := json.Unmarshal([]byte(L.CheckString(1)), &v); err != nil {
		return fail(L, "json_decode: "+err.Error())
	}
	L.Push(goToLua(L, v))
	return 1
}

func failPath(L *lua.LState, rel string) int {
	return fail(L, "invalid path (outside workdir): "+rel)
}

func (p *plugin) bridgeCheckpoint(L *lua.LState) int {
	p.requireCap(L, "spawn")
	if p.env.Checkpoint == nil {
		return fail(L, "checkpoint: not available in this context")
	}
	t := L.CheckTable(1)
	str := func(k string) string {
		v := t.RawGetString(k)
		if v == lua.LNil {
			return ""
		}
		return v.String()
	}
	r, err := p.env.Checkpoint(p.spawnCtx(), port.CheckpointRequest{Action: str("action"), Kind: str("kind"), Branch: str("branch"), Path: str("path")})
	if err != nil {
		return fail(L, err.Error())
	}
	L.Push(structuredToLua(L, r))
	return 1
}
