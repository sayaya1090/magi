package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestRoutineGrepLoopAndRequestLocalRecall(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	for _, size := range []int{2, 4} {
		r.fire("user_message", "text", "인보이스 대사 자료 조사")
		var rows []string
		for i := range size {
			rows = append(rows, fmt.Sprintf("old/%d.txt:1:hit", i), fmt.Sprintf("old/%d.txt:2:hit", i))
		}
		raw, _ := json.Marshal(rows)
		r.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "glob_items", observedSearchItems(r.s.Workdir, "grep", session.ToolResult{Content: raw}))
		for i := range size {
			r.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "args", fmt.Sprintf(`{"path":"old/%d.txt"}`, i))
		}
		r.fire("turn_finished")
	}
	hints := r.a.routineHints(r.sid, r.s.Workdir, "새로운 인보이스 대사 요청", 1)
	if !strings.Contains(hints, ".routine") || !strings.Contains(hints, "grep") {
		t.Fatalf("hints: %s log: %s", hints, r.logs.text())
	}
	if other := r.a.routineHints(r.sid, r.s.Workdir, "다른 주제", 2); other != hints {
		t.Fatal(other)
	}
	if strings.Contains(r.a.skillBlockFor(r.sid, r.s.Workdir), ".routine:") {
		t.Fatal("frozen generated skill")
	}
	for _, s := range r.a.availableSkills(r.s.Workdir) {
		if !routineSkillFile(s) || !strings.Contains(s.Description, "grep") {
			continue
		}
		r.put(t, "reports/a.txt", []byte("hit\nhit\nunique-a"))
		r.put(t, "reports/b.txt", []byte("hit\nunique-b"))
		r.put(t, "reports/c.txt", []byte("unrelated"))
		args := map[string]any{"name": strings.TrimSuffix(s.Name, ".routine"), "args": map[string]any{"search": map[string]string{"path": "reports", "pattern": "hit"}}}
		out, asks, bad := r.call(t, "grep-loop", "run_routine", args, "allow")
		if bad || len(asks) == 0 || strings.Count(out, "unique-a") != 1 || !strings.Contains(out, "unique-b") || strings.Contains(out, "unrelated") {
			t.Fatalf("grep output %s, approvals %d", out, len(asks))
		}
		return
	}
	t.Fatal("missing skill")
}

func TestRoutineCodeModeLearnsLiteralSlotsAndReplays(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	for i, file := range []string{"first.txt", "second.txt"} {
		r.fire("user_message", "text", "invoice reconciliation")
		r.put(t, file, []byte("row"))
		src := fmt.Sprintf(`local target = %q
local total = 0
for i = 1,2 do
 local row = assert(call_tool("read", {path=target}))
 total = total + #row
end
print("total",total)`, file)
		out, _, bad := r.call(t, fmt.Sprint("code", i), "dummy_plug", map[string]any{"script": src}, "allow")
		if bad {
			t.Fatal(out)
		}
		r.fire("turn_finished")
	}
	files, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/code-*/routine.md"))
	if len(files) != 1 {
		t.Fatalf("expected one generalized procedure: %v %s", files, r.logs.text())
	}
	raw, _ := os.ReadFile(files[0])
	if strings.Contains(string(raw), "first.txt") || strings.Contains(string(raw), "second.txt") {
		t.Fatal("copied literal")
	}
	r.put(t, "fresh.txt", []byte("more rows"))
	args := map[string]any{"name": filepath.Base(filepath.Dir(files[0])), "args": map[string]string{"target": "fresh.txt"}}
	out, asks, bad := r.call(t, "fresh", "run_routine", args, "allow")
	if bad || len(asks) == 0 || !strings.Contains(out, "total") {
		t.Fatalf("%s, approvals %d", out, len(asks))
	}
}

func TestRoutineOnlyActualImpressionsCount(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.put(t, ".magi/routines/later/routine.md", routineDoc("reconcile outstanding invoices"))
	for range 21 {
		r.fire("user_message", "text", "unrelated")
	}
	for range 3 {
		recordImpression(r, "later", 7)
	}
	r.fire("tool_finished", "tool", "skill", "ok", "true", "args", `{"name":"later.routine"}`)
	r.fire("idle")
	if err := r.command(t, "routine-stats"); err != nil || !strings.Contains(r.logs.text(), "later eligible=1 shown=1 loaded=1") {
		t.Fatal(err, r.logs.text())
	}
}

func TestRoutineLearnsTransitiveResultGraph(t *testing.T) {
	var past []port.SessionSteps
	for _, id := range []string{"one", "two"} {
		var steps []port.ChildStep
		for i, path := range []string{"seed-" + id, "middle-" + id, "end-" + id} {
			raw, _ := json.Marshal(map[string]string{"path": path})
			output := []string{"middle-" + id, "end-" + id, "ok"}[i]
			steps = append(steps, port.ChildStep{Name: "read", Args: raw, Turn: 1, CallOrder: 2*i + 1, ResultOrder: 2*i + 2, ResponseID: fmt.Sprint(i), Output: output})
		}
		// An unrelated completed lookup does not break the data dependency.
		for i := 1; i < len(steps); i++ {
			steps[i].CallOrder += 2
			steps[i].ResultOrder += 2
		}
		gap := port.ChildStep{Name: "list", Args: json.RawMessage(`{"path":"docs"}`), Turn: 1, CallOrder: 3, ResultOrder: 4, ResponseID: "extra", Output: "unrelated"}
		steps = append(steps[:1], append([]port.ChildStep{gap}, steps[1:]...)...)
		past = append(past, port.SessionSteps{Session: id, Steps: steps})
	}
	r := newRoutineRigWithHistory(t, t.TempDir(), past, nil)
	r.fire("idle")
	files, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/flow-*/routine.md"))
	if len(files) != 1 {
		t.Fatalf("graph: %v logs=%s", files, r.logs.text())
	}
	raw, _ := os.ReadFile(files[0])
	if strings.Contains(string(raw), "-one") || strings.Contains(string(raw), "-two") {
		t.Fatal("retained observed data")
	}
	name := filepath.Base(filepath.Dir(files[0]))
	tool := &fakeTool{name: "read", answer: func(a map[string]any) string {
		return map[string]string{"new-start": "new-middle", "new-middle": "new-end", "new-end": "found"}[a["path"].(string)]
	}}
	r.a.tools.Register(tool)
	out, _, bad := r.call(t, "chain", "run_routine", map[string]any{"name": name, "args": map[string]any{"start": map[string]string{"path": "new-start"}}}, "allow")
	calls := tool.calls()
	if bad || !strings.Contains(out, "found") || strings.Contains(out, "new-middle") || len(calls) != 3 {
		t.Fatalf("transitive replay: %q %v", out, calls)
	}
}

func TestRoutineSkillPersistsUntilNextTurn(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.put(t, ".magi/routines/reconcile/routine.md", routineDoc("reconcile outstanding invoices"))
	r.fire("user_message", "text", "reconcile outstanding invoices")
	ctx := context.Background()
	if err := r.a.appendPrompt(ctx, command.SubmitPrompt{SessionID: r.sid, Parts: []session.Part{{Kind: session.PartText, Text: "other topic"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "cli"}}); err != nil {
		t.Fatal(err)
	}
	evs, err := r.a.store.Read(ctx, r.sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	tc := turnCtx{s: r.s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	check := func(step int, want bool) {
		t.Helper()
		req, _ := r.a.buildStepRequest(ctx, tc, evs, step, 0)
		b, _ := json.Marshal(req.Messages)
		if strings.Contains(string(b), "reconcile.routine") {
			t.Fatal("routine leaked into transcript")
		}
		if strings.Contains(req.System, "reconcile.routine:") != want {
			t.Fatalf("step %d trial=%t, want hint %t", step, tc.agent.Trial, want)
		}
	}
	check(0, true)
	if err := os.Remove(filepath.Join(r.s.Workdir, ".magi/skills/reconcile.routine.md")); err != nil {
		t.Fatal(err)
	}
	check(1, true)
	r.a.resetTurnPrompt(r.sid)
	check(0, false)
	r.fire("user_message", "text", "other topic")
	r.a.resetTurnPrompt(r.sid)
	check(0, true)
	r.a.resetTurnPrompt(r.sid)
	tc.depth = 1
	check(0, false)
	tc.depth = 0
	r.a.resetTurnPrompt(r.sid)
	tc.agent.Trial = true
	check(0, false)
	r.a.resetTurnPrompt(r.sid)
	tc.agent = AgentSpec{Name: "reader", Tools: []string{"skill", "read"}}
	check(0, false)
}

func TestRoutineComparedOnlyWithinRequestAndModel(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	direct := func() {
		r.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "one", "args", `{"pattern":"needle","path":"docs"}`)
		r.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "two", "args", `{"path":"docs/file"}`)
	}
	for range 2 {
		r.fire("user_message", "text", "compare monthly balances")
		direct()
		r.fire("turn_finished")
	}
	paths, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/auto-*/routine.md"))
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	name := filepath.Base(filepath.Dir(paths[0]))
	for i, model := range []string{"first", "other", "first"} {
		r.fire("user_message", "text", "compare monthly balances")
		recordImpression(r, name, i)
		if i == 0 {
			direct()
		} else {
			r.fire("tool_finished", "tool", "run_routine", "ok", "true", "args", fmt.Sprintf(`{"name":%q}`, name))
		}
		r.fire("turn_finished", "outcome", "verified", "model", model, "tokens", fmt.Sprint(500-i*100), "elapsed_ms", "20")
		if err := r.command(t, "routine-stats"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(r.logs.text(), "paired") && i < 2 {
			t.Fatal(r.logs.text())
		}
	}
	if !strings.Contains(r.logs.text(), "200 tokens") {
		t.Fatal(r.logs.text())
	}
}

type routineVectorCache struct{ warm bool }

func (*routineVectorCache) Peekable() bool  { return true }
func (*routineVectorCache) Available() bool { return true }
func (c *routineVectorCache) Warm([]string) { c.warm = true }
func (c *routineVectorCache) Peek(texts []string) ([][]float32, bool) {
	vectors := make([][]float32, len(texts))
	if !c.warm {
		return vectors, false
	}
	vectors[0] = []float32{1, 0}
	for i, text := range texts[1:] {
		vectors[i+1] = []float32{0, 1}
		if strings.Contains(text, "ledger") {
			vectors[i+1] = vectors[0]
		}
	}
	return vectors, true
}

func TestRoutineSemanticWarmupAndShortFollowupIsolation(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.put(t, ".magi/routines/books/routine.md", routineDoc("ledger data"))
	r.fire("user_message", "text", "회계 자료")
	cache := &routineVectorCache{}
	r.a.cfg.RoutineVectors = cache
	hints := func() string { return r.a.routineHints(r.sid, r.s.Workdir, "회계 자료", 1) }
	if !strings.Contains(hints(), "books.routine") || cache.warm {
		t.Fatal("uncapped list must skip embedding")
	}
	r.put(t, ".magi/routines/aaa/routine.md", routineDoc("other purpose"))
	r.fire("user_message", "text", "회계 자료")
	r.a.cfg.MaxPromptSkills = 1
	if strings.Contains(hints(), "books.routine") || !cache.warm {
		t.Fatal("cold lookup")
	}
	if !strings.Contains(hints(), "books.routine") {
		t.Fatal("semantic lookup failed")
	}
	r.a.cfg.RoutineVectors = nil
	for i := 0; i < 3; i++ {
		r.fire("user_message", "text", "unrelated")
		for j := 0; j < 3; j++ {
			r.fire("tool_finished", "tool", "bash", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("%d-%d", i, j), "args", fmt.Sprintf(`{"command":"sample -x needle src/item%d.txt"}`, i*3+j))
		}
		r.fire("turn_finished")
	}
	if got := r.a.routineHints(r.sid, r.s.Workdir, "계속", 2); !strings.Contains(got, "write-") {
		t.Fatalf("no repeat: %s %s", got, r.logs.text())
	}
	if got := r.a.routineHints("other", r.s.Workdir, "계속", 2); strings.Contains(got, "write-") {
		t.Fatal(got)
	}
	r.fire("user_message", "text", "다른 작업")
	r.fire("turn_finished")
	if got := r.a.routineHints(r.sid, r.s.Workdir, "계속", 3); strings.Contains(got, "write-") {
		t.Fatal(got)
	}
}

func TestRoutineManagementSchemasLoadOnDemand(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	agent := AgentSpec{Name: "main"}
	before := r.a.sessionToolSpecs(r.sid, agent)
	names := contextToolNames(before)
	if !names["load_tool"] || !names["run_routine"] || !names["dummy_plug"] || !names["routine_catalog"] || names["routine_improve"] {
		t.Fatal(names)
	}
	loaded := []string{"routine_compare_writes", "routine_compare_explore", "routine_compare_trace_policy", "routine_autoimprove", "routine_improve", "routine_task_families", "routine_history", "routine_trace_path"}
	if _, err := r.a.loadDeferredTools(r.sid, agent, loaded, ""); err != nil {
		t.Fatal(err)
	}
	after := r.a.sessionToolSpecs(r.sid, agent)
	for _, name := range loaded {
		if !contextToolNames(after)[name] {
			t.Fatal(name)
		}
	}
	x, _ := json.Marshal(before)
	y, _ := json.Marshal(after)
	t.Logf("opening tool catalog %d bytes, after loading routine management %d bytes", len(x), len(y))
}

func TestRoutineLearnedProcedureApprovalStaysInWorkspace(t *testing.T) {
	data := t.TempDir()
	a, b := newRoutineRig(t, data, routineFile), newRoutineRig(t, data, routineFile)
	if a.s.Workdir == b.s.Workdir {
		t.Fatal("need distinct workspaces")
	}
	for _, r := range []*routineRig{a, b} {
		r.put(t, ".magi/routines/code-sample/routine.md", routineDoc("inspect rows"))
	}
	args := map[string]any{"name": "code-sample"}
	if out, asks, bad := a.call(t, "first", "run_routine", args, "allow"); bad || len(asks) != 1 {
		t.Fatal(out, asks)
	}
	if out, asks, bad := b.call(t, "second", "run_routine", args, "deny"); !bad || len(asks) != 1 {
		t.Fatal(out, asks)
	}
	if out, asks, bad := a.call(t, "again", "run_routine", args, "deny"); bad || len(asks) != 0 {
		t.Fatal(out, asks)
	}
}

func TestRoutinePassiveVisibilityDoesNotRetireSkills(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	for _, name := range []string{"aaa", "bbb", "ccc", "ddd", "zzz"} {
		r.put(t, ".magi/routines/"+name+"/routine.md", routineDoc("check "+name+" entries"))
	}
	r.fire("user_message", "text", "unrelated")
	for i := range 21 {
		r.fire("routine_impressions", "request", fmt.Sprint(i), "eligible", "", "shown", "zzz=45")
	}
	r.fire("idle")
	all := r.a.routineHints(r.sid, r.s.Workdir, "unrelated", 1)
	if strings.Count(all, ".routine:") != 5 || strings.Contains(all, "source:") {
		t.Fatal(all)
	}
	if out, _, failed := r.call(t, "use", "run_routine", map[string]any{"name": "zzz"}, "allow"); failed {
		t.Fatal(out)
	}
	r.fire("turn_finished")
	r.a.cfg.MaxPromptSkills = 1
	if h := r.a.routineHints(r.sid, r.s.Workdir, "unrelated", 2); !strings.Contains(h, "zzz.routine:") || strings.Contains(h, "aaa.routine:") {
		t.Fatal(h)
	}
	if h := r.a.routineHints(r.sid, r.s.Workdir, "bbb.routine", 3); !strings.Contains(h, "bbb.routine:") {
		t.Fatal(h)
	}
}

func TestRoutineComposesOverlappingPaths(t *testing.T) {
	var past []port.SessionSteps
	for _, id := range []string{"east", "west"} {
		var steps []port.ChildStep
		for i := 0; i < 7; i++ {
			args, _ := json.Marshal(map[string]string{"path": fmt.Sprintf("stage%d-%s", i, id)})
			steps = append(steps, port.ChildStep{Name: "read", Args: args, Turn: 1, ResponseID: fmt.Sprint(i), CallOrder: 2*i + 1, ResultOrder: 2*i + 2, Output: fmt.Sprintf("stage%d-%s", i+1, id)})
		}
		past = append(past, port.SessionSteps{Session: id, Steps: steps})
	}
	r := newRoutineRigWithHistory(t, t.TempDir(), past, nil)
	r.fire("idle")
	files, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/flow-*/routine.md"))
	for _, file := range files {
		body, _ := os.ReadFile(file)
		if !strings.Contains(string(body), "Combines flow-") || !strings.Contains(string(body), "Follow 7 linked calls") {
			continue
		}
		name := filepath.Base(filepath.Dir(file))
		r.fire("user_message", "text", "continue")
		r.a.cfg.MaxPromptSkills = 1
		if hints := r.a.routineHints(r.sid, r.s.Workdir, "unrelated", 1); !strings.Contains(hints, name+".routine:") {
			t.Fatal(hints)
		}
		tool := &fakeTool{name: "read", answer: func(args map[string]any) string {
			var i int
			fmt.Sscanf(args["path"].(string), "stage%d-new", &i)
			return fmt.Sprintf("stage%d-new", i+1)
		}}
		r.a.tools.Register(tool)
		out, _, bad := r.call(t, "long", "run_routine", map[string]any{"name": name, "args": map[string]any{"start": map[string]string{"path": "stage0-new"}}}, "allow")
		calls := tool.calls()
		if bad || len(calls) != 7 || !strings.Contains(out, "stage7-new") || strings.Contains(out, "stage3-new") {
			t.Fatal(out, calls)
		}
		return
	}
	t.Fatal(files, r.logs.text())
}

func TestRoutineWeightedCostCanReverseTokenVerdict(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	direct := func() {
		for _, tool := range []string{"grep", "read"} {
			r.fire("tool_finished", "tool", tool, "ok", "true", "order_known", "true", "response_id", tool, "args", `{"path":"docs","pattern":"needle"}`)
		}
	}
	for range 2 {
		r.fire("user_message", "text", "same balance report")
		direct()
		r.fire("turn_finished")
	}
	paths, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/auto-*/routine.md"))
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	name := filepath.Base(filepath.Dir(paths[0]))
	for i := 0; i < 6; i++ {
		r.fire("user_message", "text", "same balance report")
		recordImpression(r, name, i)
		if i%2 == 0 {
			// Displayed direct execution with a long cached input.
			direct()
		} else {
			r.fire("tool_finished", "tool", "run_routine", "ok", "true", "args", fmt.Sprintf(`{"name":%q}`, name))
		}
		r.fire("turn_finished", "outcome", "verified", "model", "m", "elapsed_ms", "2", "tokens", []string{"1000", "500"}[i%2], "input_tokens", []string{"1000", "400"}[i%2], "cached_tokens", []string{"1000", "0"}[i%2], "output_tokens", []string{"0", "100"}[i%2], "cache_reported", "true")
	}
	if err := r.command(t, "routine-stats"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.logs.text(), "estimated_net_input_tokens=-840.0 priced_pairs=3") {
		t.Fatal(r.logs.text())
	}
	r.fire("idle")
	if strings.Contains(routineIndex(t, r, "next"), "- "+name+":") {
		t.Fatal("negative net still listed")
	}
}
