package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	luaplugin "github.com/sayaya1090/magi/internal/adapter/plugin/lua"
	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func runGitRepoCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

func initTempGitRepo(t *testing.T) (mainDir, wtA, wtB string) {
	t.Helper()
	mainDir = t.TempDir()
	runGitRepoCmd(t, mainDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(mainDir, "notes.txt"), []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "a.txt"), []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "b.txt"), []byte("beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitRepoCmd(t, mainDir, "add", ".")
	runGitRepoCmd(t, mainDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "init")
	wtA = filepath.Join(t.TempDir(), "wt-a")
	wtB = filepath.Join(t.TempDir(), "wt-b")
	runGitRepoCmd(t, mainDir, "worktree", "add", "-q", "-b", "branch-a", wtA)
	runGitRepoCmd(t, mainDir, "worktree", "add", "-q", "-b", "branch-b", wtB)
	return mainDir, wtA, wtB
}

func newRoutineRigInWorkdir(t *testing.T, dataDir, workdir string, settings ...string) *routineRig {
	t.Helper()
	plat := &scriptPlatform{}
	cfg := Config{Permission: "ask", Interactive: true, AnswerWait: 5 * time.Second, PluginDataDir: dataDir}
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := closeAfter(t, New(store, nil, builtin.Default(), bus.New(), plat, cfg))
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	logs := &logBuf{}
	options := map[string]any{}
	for _, key := range settings {
		options[key] = true
	}
	host := luaplugin.NewHostWithConfig(luaplugin.HostConfig{
		PluginConfigs: map[string]map[string]any{"dummy-plug": options},
		ToolSink:      a.tools.(luaplugin.ToolSink),
		DataDir:       dataDir,
		Runtime:       luaplugin.RuntimeInfo{Workdir: s.Workdir},
		Logf:          logs.add,
		ContextReg:    a,
		Notify:        a.PluginNote,
	})
	if _, err := host.Load(ctx, filepath.Join("..", "..", "plugins", "dummy-plug")); err != nil {
		t.Fatal(err)
	}
	return &routineRig{a: a, sid: sid, s: s, host: host, logs: logs, dataDir: dataDir}
}

func catalogNames(t *testing.T, r *routineRig, query string) []string {
	t.Helper()
	out, _, failed := r.call(t, "cat-"+query, "routine_catalog", map[string]any{"query": query}, "allow")
	if failed {
		t.Fatalf("routine_catalog(%q) failed: %s", query, out)
	}
	var rows []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("decode catalog %q: %v", out, err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// Criterion 1: The same flow observed once in worktree A and once in worktree B
// of the same repository gets the same candidate & learned-routine verdict as
// two observations in a single path.
func TestWorktreeCrossObservationMatchesSinglePathVerdict(t *testing.T) {
	_, wtA, wtB := initTempGitRepo(t)
	data := t.TempDir()
	a := newRoutineRigInWorkdir(t, data, wtA, "suggest_on_request")
	b := newRoutineRigInWorkdir(t, data, wtB, "suggest_on_request")

	// 1) Read-only stretch (grep -> read): once in A, once in B.
	a.fire("user_message", "text", "인보이스 대사 자료 조사")
	a.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "r1", "args", `{"pattern":"alpha","path":"."}`)
	a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "r2", "args", `{"path":"a.txt"}`)
	a.fire("turn_finished")

	b.fire("user_message", "text", "인보이스 대사 자료 점검")
	b.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "r1", "args", `{"pattern":"beta","path":"."}`)
	b.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "r2", "args", `{"path":"b.txt"}`)
	b.fire("turn_finished")

	repoDir := port.RoutineRepoDir(data, wtB)
	if repoDir == "" {
		t.Fatal("missing repo dir for worktree B")
	}
	autoFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "auto-*", "routine.md"))
	if len(autoFiles) != 1 {
		t.Fatalf("expected 1 shared automatic reader routine from A+B, got %v (logs B=%s)", autoFiles, b.logs.text())
	}
	if err := b.command(t, "routine-candidates"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.logs.text(), "grep>read") {
		t.Fatalf("expected trace candidate grep>read from A+B, logs=%s", b.logs.text())
	}

	// 2) Write sequence (write -> read): once in A, once in B.
	a.fire("user_message", "text", "update report file")
	a.fire("tool_finished", "tool", "write", "ok", "true", "order_known", "true", "response_id", "w1", "args", `{"path":"out-a.txt","content":"one"}`)
	a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "w2", "args", `{"path":"out-a.txt"}`)
	a.fire("turn_finished")

	b.fire("user_message", "text", "update report file")
	b.fire("tool_finished", "tool", "write", "ok", "true", "order_known", "true", "response_id", "w1", "args", `{"path":"out-b.txt","content":"two"}`)
	b.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "w2", "args", `{"path":"out-b.txt"}`)
	b.fire("turn_finished")

	writeFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "write-*", "routine.md"))
	if len(writeFiles) == 0 {
		t.Fatalf("expected shared write routine from A+B, got none (logs B=%s)", b.logs.text())
	}

	// 3) Code-mode template (dummy_plug): once in A, once in B.
	codeSrc := func(target string) string {
		return fmt.Sprintf(`local target = %q
local total = 0
for i = 1,2 do
  local row = assert(call_tool("read", {path=target}))
  total = total + #row
end
print("total", total)`, target)
	}
	a.fire("user_message", "text", "invoice reconciliation")
	if out, _, bad := a.call(t, "code-a", "dummy_plug", map[string]any{"script": codeSrc("a.txt")}, "allow"); bad {
		t.Fatalf("dummy_plug in A: %s", out)
	}
	a.fire("turn_finished")

	b.fire("user_message", "text", "invoice reconciliation")
	if out, _, bad := b.call(t, "code-b", "dummy_plug", map[string]any{"script": codeSrc("b.txt")}, "allow"); bad {
		t.Fatalf("dummy_plug in B: %s", out)
	}
	b.fire("turn_finished")

	codeFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "code-*", "routine.md"))
	if len(codeFiles) != 1 {
		t.Fatalf("expected 1 shared code routine from A+B, got %v", codeFiles)
	}

	// 4) Cross-tool dependency graph recall (list -> collect -> reduce): once in A, once in B.
	if runtime.GOOS != "windows" {
		const graphPrompt = "inspect selected artifacts"
		observeGraph := func(r *routineRig, item, tail string) {
			inventory := fmt.Sprintf(`{"items":[%q,"unused"]}`, item)
			id := inventoryIdentity(r.s.Workdir, inventory)
			r.fire("user_message", "text", graphPrompt)
			r.fire("tool_finished", "tool", "list", "args", "{}", "ok", "true", "order_known", "true", "inventory_produced", id)
			args, _ := json.Marshal(map[string]string{"command": "collect -- " + item + " | reduce -- " + item + " | " + tail})
			r.fire("tool_finished", "tool", "bash", "args", string(args), "ok", "true", "order_known", "true",
				"inventory_read", id, "inventory_items", inventoryItemDigests(r.s.Workdir, inventory))
			r.fire("turn_finished")
		}
		observeGraph(a, "private-a", "summarize")
		observeGraph(b, "private-b", "archive")

		hints, err := b.a.contextProviders[0].Provide(context.Background(), port.ContextQuery{
			SessionID: b.sid, Workdir: b.s.Workdir, Prompt: graphPrompt,
		})
		if err != nil || len(hints) == 0 || !strings.Contains(hints[0].Text, "list → collect → reduce") {
			t.Fatalf("expected cross-worktree graph recall in B, got %+v (%v)", hints, err)
		}
		for _, leak := range []string{"private-a", "private-b", "summarize", "archive"} {
			if strings.Contains(hints[0].Text, leak) {
				t.Fatalf("graph recall leaked %q: %s", leak, hints[0].Text)
			}
		}
	}
}

// Criterion 2 & 4 (restart): After removing worktree A, worktree B (even after a
// fresh restart) can search routines, read definitions and skills, and never
// exposes missing-file entries or duplicate copies.
func TestWorktreeRemovalPreservesSearchDefinitionAndSkillsWithoutStaleOrDuplicateEntries(t *testing.T) {
	mainDir, wtA, wtB := initTempGitRepo(t)
	data := t.TempDir()

	a := newRoutineRigInWorkdir(t, data, wtA)
	// Learn a grep-loop routine and a code template in A.
	for _, size := range []int{2, 4} {
		a.fire("user_message", "text", "인보이스 대사 자료 조사")
		var rows []string
		for i := range size {
			rows = append(rows, fmt.Sprintf("old/%d.txt:1:hit", i))
		}
		raw, _ := json.Marshal(rows)
		a.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "glob_items", observedSearchItems(a.s.Workdir, "grep", session.ToolResult{Content: raw}))
		for i := range size {
			a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "args", fmt.Sprintf(`{"path":"old/%d.txt"}`, i))
		}
		a.fire("turn_finished")
	}
	// Also create a worktree-local routine ONLY in A and index it.
	a.put(t, ".magi/routines/local-only/routine.md", routineDoc("worktree A local routine"))
	a.fire("user_message", "text", "list local")
	if err := a.command(t, "routine-skills"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.logs.text(), "local-only") {
		t.Fatalf("expected local-only in A before removal: %s", a.logs.text())
	}

	repoDir := port.RoutineRepoDir(data, wtA)
	autoFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "auto-*", "routine.md"))
	if len(autoFiles) != 1 {
		t.Fatalf("expected 1 repo-shared auto routine, got %v", autoFiles)
	}
	sharedName := filepath.Base(filepath.Dir(autoFiles[0]))

	// Remove worktree A completely.
	runGitRepoCmd(t, mainDir, "worktree", "remove", "--force", wtA)
	if _, err := os.Stat(wtA); !os.IsNotExist(err) {
		t.Fatalf("worktree A still exists: %v", err)
	}

	// Restart on a brand-new App + Host over worktree B with the same dataDir.
	b := newRoutineRigInWorkdir(t, data, wtB)
	b.fire("user_message", "text", "새로운 인보이스 대사 요청")

	// Search via routine_catalog finds sharedName and never exposes local-only.
	names := catalogNames(t, b, "")
	if !containsStr(names, sharedName) {
		t.Fatalf("catalog in B missing %s after A removal: %v", sharedName, names)
	}
	if containsStr(names, "local-only") {
		t.Fatalf("catalog in B exposed removed worktree A routine: %v", names)
	}

	// Skill discovery & body & hints work in B using repo-shared skill and shared request hashes.
	hints := b.a.routineHints(b.sid, b.s.Workdir, "새로운 인보이스 대사 요청", 1)
	if !strings.Contains(hints, sharedName+".routine:") {
		t.Fatalf("routineHints in B missing %s: %s", sharedName, hints)
	}
	if strings.Contains(hints, "local-only") {
		t.Fatalf("routineHints in B exposed missing local-only: %s", hints)
	}
	body, ok := b.a.skillBody(b.s.Workdir, sharedName+".routine")
	if !ok || strings.Contains(body, "not found") || !strings.Contains(body, "run_routine") {
		t.Fatalf("skillBody in B failed for %s: %s", sharedName, body)
	}
	if err := b.command(t, "routine-stats"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.logs.text(), "local-only") {
		t.Fatalf("routine-stats in B exposed missing local-only: %s", b.logs.text())
	}

	// Run the shared routine in B (definition read from repo-shared store).
	b.put(t, "reports/x.txt", []byte("hit\nunique-x\n"))
	b.put(t, "reports/y.txt", []byte("hit\nunique-y\n"))
	out, asks, bad := b.call(t, "run-b", "run_routine", map[string]any{
		"name": sharedName,
		"args": map[string]any{"search": map[string]string{"path": "reports", "pattern": "hit"}},
	}, "allow")
	if bad || len(asks) != 1 || !strings.Contains(out, "unique-x") || !strings.Contains(out, "unique-y") {
		t.Fatalf("running shared routine in B failed: out=%q asks=%+v bad=%v", out, asks, bad)
	}

	// Deduplication: if B also has a worktree-local routine with the same name,
	// neither routine_catalog nor availableSkills exposes duplicates.
	b.put(t, ".magi/routines/"+sharedName+"/routine.md", routineDoc("worktree B override"))
	b.fire("user_message", "text", "dedup check")
	dupCount := 0
	for _, n := range catalogNames(t, b, sharedName) {
		if n == sharedName {
			dupCount++
		}
	}
	if dupCount != 1 {
		t.Fatalf("catalog exposed %d copies of %s, want 1", dupCount, sharedName)
	}
	skillCount := 0
	for _, s := range b.a.availableSkills(b.s.Workdir) {
		if s.Name == sharedName+".routine" {
			skillCount++
		}
	}
	if skillCount != 1 {
		t.Fatalf("availableSkills exposed %d copies of %s.routine, want 1", skillCount, sharedName)
	}
}

// Criterion 3 & 4 (restart): Shared learning evidence is separated from current
// worktree execution authority. Approvals, write receipts, raw arguments and
// secrets from worktree A are never inherited by worktree B.
func TestWorktreeSeparatesSharedLearningFromExecutionPermissionsAndSecrets(t *testing.T) {
	mainDir, wtA, wtB := initTempGitRepo(t)
	// Commit an authored routine so both worktrees have it.
	if err := os.MkdirAll(filepath.Join(mainDir, ".magi", "routines", "team-read"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, ".magi", "routines", "team-read", "routine.md"), routineDoc("team committed reader"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitRepoCmd(t, mainDir, "add", ".magi/routines/team-read/routine.md")
	runGitRepoCmd(t, mainDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "add team routine")
	wtC := filepath.Join(t.TempDir(), "wt-c")
	runGitRepoCmd(t, mainDir, "worktree", "add", "-q", "-b", "branch-c", wtC)
	runGitRepoCmd(t, wtA, "merge", "-q", "HEAD", "--ff-only")
	// Recreate wtA and wtB from latest HEAD so they contain team-read.
	runGitRepoCmd(t, mainDir, "worktree", "remove", "--force", wtA)
	runGitRepoCmd(t, mainDir, "worktree", "remove", "--force", wtB)
	runGitRepoCmd(t, mainDir, "worktree", "add", "-q", "-B", "branch-a", wtA)
	runGitRepoCmd(t, mainDir, "worktree", "add", "-q", "-B", "branch-b", wtB)

	data := t.TempDir()
	a := newRoutineRigInWorkdir(t, data, wtA, "auto_run_inventory")

	// 1) Approve authored routine in A.
	if out, asks, bad := a.call(t, "auth-a", "run_routine", map[string]any{"name": "team-read"}, "allow"); bad || len(asks) != 1 {
		t.Fatalf("approve team-read in A: out=%q asks=%+v bad=%v", out, asks, bad)
	}

	// 2) Learn and approve a code routine in A (with secret literals in args/prompt).
	for i, secretFile := range []string{"secret-arg-path-1.txt", "secret-arg-path-2.txt"} {
		a.put(t, secretFile, []byte("SECRET_TOKEN_ALPHA_999\n"))
		a.fire("user_message", "text", "SECRET_TOKEN_ALPHA_999 invoice check")
		src := fmt.Sprintf(`local target = %q
local total = 0
for i = 1,2 do
  local row = assert(call_tool("read", {path=target}))
  total = total + #row
end
print("total", total)`, secretFile)
		if out, _, bad := a.call(t, fmt.Sprintf("code-a-%d", i), "dummy_plug", map[string]any{"goal": "secret-goal-xyz", "script": src}, "allow"); bad {
			t.Fatalf("dummy_plug %d in A: %s", i, out)
		}
		a.fire("turn_finished")
	}
	repoDir := port.RoutineRepoDir(data, wtA)
	codeFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "code-*", "routine.md"))
	if len(codeFiles) != 1 {
		t.Fatalf("expected 1 code routine, got %v", codeFiles)
	}
	codeName := filepath.Base(filepath.Dir(codeFiles[0]))
	if out, asks, bad := a.call(t, "approve-code-a", "run_routine", map[string]any{"name": codeName, "args": map[string]string{"target": "notes.txt"}}, "allow"); bad || len(asks) != 1 {
		t.Fatalf("approve code routine in A: out=%q asks=%+v bad=%v", out, asks, bad)
	}

	// 3) Learn a write->read routine in A (creates write receipt for A).
	for i := range 2 {
		a.fire("user_message", "text", "secret-goal-xyz save file")
		a.fire("tool_finished", "tool", "write", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("w%d-1", i), "args", fmt.Sprintf(`{"path":"secret-arg-path-%d.txt","content":"SECRET_TOKEN_ALPHA_999"}`, i))
		a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("w%d-2", i), "args", fmt.Sprintf(`{"path":"secret-arg-path-%d.txt"}`, i))
		a.fire("turn_finished")
	}
	writeFiles, _ := filepath.Glob(filepath.Join(repoDir, "routines", "write-*", "routine.md"))
	if len(writeFiles) == 0 {
		t.Fatal("expected learned write routine in A")
	}
	writeName := filepath.Base(filepath.Dir(writeFiles[0]))

	// 4) Learn an inventory edge in A (creates inventory write receipt for A).
	if runtime.GOOS != "windows" {
		const inc = " | grep -E '^[-+]' | grep -v '^+++\\|^---'"
		for _, pair := range []struct {
			rev   string
			paths []string
		}{{
			"1111111", []string{"a.txt", "b.txt"},
		}, {
			"2222222", []string{"notes.txt"},
		}} {
			inv := fmt.Sprintf(`{"source":"inv-src","items":%s,"fields":{"revision":%q}}`, mustWorktreeJSON(t, pair.paths), pair.rev)
			cons := mustWorktreeJSON(t, map[string]string{"command": fmt.Sprintf("git show --format= %s -- %s%s", pair.rev, strings.Join(pair.paths, " "), inc)})
			a.host.InventoryRoutine(a.s.Workdir, inv, cons)
		}
		if plan := a.host.InventoryRoutine(a.s.Workdir, `{"source":"inv-src","items":["a.txt"],"fields":{"revision":"3333333"}}`, ""); plan == "" {
			t.Fatal("expected inventory plan in A")
		}
	}

	// Remove worktree A and open a fresh rig on worktree B.
	runGitRepoCmd(t, mainDir, "worktree", "remove", "--force", wtA)
	b := newRoutineRigInWorkdir(t, data, wtB, "auto_run_inventory")

	// Authored routine approval from A must NOT be inherited in B.
	if out, asks, bad := b.call(t, "auth-b", "run_routine", map[string]any{"name": "team-read"}, "deny"); !bad || len(asks) != 1 || !strings.Contains(out, "not approved") {
		t.Fatalf("team-read approval leaked from A to B: out=%q asks=%+v bad=%v", out, asks, bad)
	}
	// Code routine approval from A must NOT be inherited in B.
	if out, asks, bad := b.call(t, "code-b-deny", "run_routine", map[string]any{"name": codeName, "args": map[string]string{"target": "notes.txt"}}, "deny"); !bad || len(asks) != 1 || !strings.Contains(out, "not approved") {
		t.Fatalf("code routine approval leaked from A to B: out=%q asks=%+v bad=%v", out, asks, bad)
	}
	// Write receipt from A must NOT bypass routine approval in B.
	writeArgs := map[string]any{
		"name": writeName,
		"args": map[string]any{
			"step1": map[string]string{"path": "out-b.txt", "content": "hello"},
			"step2": map[string]string{"path": "out-b.txt"},
		},
	}
	if out, asks, bad := b.call(t, "write-b-deny", "run_routine", writeArgs, "deny"); !bad || len(asks) != 1 || asks[0].ID != "write-b-deny/approve" || !strings.Contains(out, "not approved") {
		t.Fatalf("write receipt leaked from A to B: out=%q asks=%+v bad=%v", out, asks, bad)
	}
	// Inventory auto-run write receipt from A must NOT auto-run in B.
	if runtime.GOOS != "windows" {
		if plan := b.host.InventoryRoutine(b.s.Workdir, `{"source":"inv-src","items":["a.txt"],"fields":{"revision":"4444444"}}`, ""); plan != "" {
			t.Fatalf("inventory write receipt leaked from A to B: plan=%s", plan)
		}
	}

	// Approve codeName in B, restart B, and verify B's approval persists while C still asks.
	if out, asks, bad := b.call(t, "code-b-allow", "run_routine", map[string]any{"name": codeName, "args": map[string]string{"target": "notes.txt"}}, "allow"); bad || len(asks) != 1 || !strings.Contains(out, "total") {
		t.Fatalf("approve code in B: out=%q asks=%+v bad=%v", out, asks, bad)
	}
	bRestarted := newRoutineRigInWorkdir(t, data, wtB)
	if out, asks, bad := bRestarted.call(t, "code-b-after-restart", "run_routine", map[string]any{"name": codeName, "args": map[string]string{"target": "notes.txt"}}, "deny"); bad || len(asks) != 0 || !strings.Contains(out, "total") {
		t.Fatalf("B approval did not persist after restart: out=%q asks=%+v bad=%v", out, asks, bad)
	}
	c := newRoutineRigInWorkdir(t, data, wtC)
	if out, asks, bad := c.call(t, "code-c-deny", "run_routine", map[string]any{"name": codeName, "args": map[string]string{"target": "notes.txt"}}, "deny"); !bad || len(asks) != 1 || !strings.Contains(out, "not approved") {
		t.Fatalf("B approval leaked to C: out=%q asks=%+v bad=%v", out, asks, bad)
	}

	// Secrets / raw arguments / raw scripts from A must NOT leak into repo-shared files or B.
	if err := b.command(t, "routine-trace"); err != nil {
		t.Fatal(err)
	}
	if err := b.command(t, "routine-candidates"); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET_TOKEN_ALPHA_999", "secret-arg-path-1.txt", "secret-arg-path-2.txt", "secret-goal-xyz"} {
		if strings.Contains(b.logs.text(), secret) {
			t.Fatalf("secret %q leaked into B logs: %s", secret, b.logs.text())
		}
		// Check every file under repo-shared directory and partition store.
		for _, dir := range []string{repoDir, filepath.Join(data, "plugin-data", "dummy-plug.json.d")} {
			_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				raw, rerr := os.ReadFile(path)
				if rerr == nil && strings.Contains(string(raw), secret) {
					t.Fatalf("secret %q leaked into shared file %s", secret, path)
				}
				return nil
			})
		}
	}
}

func mustWorktreeJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Criterion 4: Separate repositories and forged worktree pointers are strictly isolated.
func TestWorktreeSeparateRepoIsolationAndForgedBoundary(t *testing.T) {
	_, wt1A, _ := initTempGitRepo(t)
	_, wt2A, _ := initTempGitRepo(t)
	forged := t.TempDir()
	rawGit, err := os.ReadFile(filepath.Join(wt1A, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, ".git"), rawGit, 0o600); err != nil {
		t.Fatal(err)
	}

	data := t.TempDir()
	r1 := newRoutineRigInWorkdir(t, data, wt1A)
	r2 := newRoutineRigInWorkdir(t, data, wt2A)
	rForged := newRoutineRigInWorkdir(t, data, forged)

	// 1 observation in Repo 1 + 1 observation in Repo 2 must NOT combine into a routine or candidate.
	r1.fire("user_message", "text", "search files")
	r1.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "g1", "args", `{"pattern":"alpha","path":"."}`)
	r1.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "g2", "args", `{"path":"a.txt"}`)
	r1.fire("turn_finished")

	r2.fire("user_message", "text", "search files")
	r2.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "g1", "args", `{"pattern":"alpha","path":"."}`)
	r2.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "g2", "args", `{"path":"a.txt"}`)
	r2.fire("turn_finished")

	if names := catalogNames(t, r2, ""); len(names) != 0 {
		t.Fatalf("separate repos combined into routine: %v", names)
	}
	if err := r2.command(t, "routine-candidates"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r2.logs.text(), "grep>read") {
		t.Fatalf("separate repos combined into trace candidate: %s", r2.logs.text())
	}

	// Now complete learning in Repo 1 (2nd observation in Repo 1).
	r1.fire("user_message", "text", "search files")
	r1.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "g3", "args", `{"pattern":"beta","path":"."}`)
	r1.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "g4", "args", `{"path":"b.txt"}`)
	r1.fire("turn_finished")

	r1Names := catalogNames(t, r1, "")
	if len(r1Names) == 0 {
		t.Fatal("expected learned routine in repo 1")
	}
	// Neither Repo 2 nor the forged worktree may see Repo 1's routine or skill.
	if names := catalogNames(t, r2, ""); len(names) != 0 {
		t.Fatalf("repo 2 saw repo 1 routine: %v", names)
	}
	if names := catalogNames(t, rForged, ""); len(names) != 0 {
		t.Fatalf("forged worktree saw repo 1 routine: %v", names)
	}
	if h := r2.a.routineHints(r2.sid, r2.s.Workdir, "search files", 1); h != "" {
		t.Fatalf("repo 2 saw repo 1 skill hints: %s", h)
	}
	if h := rForged.a.routineHints(rForged.sid, rForged.s.Workdir, "search files", 1); h != "" {
		t.Fatalf("forged worktree saw repo 1 skill hints: %s", h)
	}
}

// Criterion 4: Concurrent updates from two worktrees of the same repository
// do not corrupt state or lose each other's learned routines/observations.
func TestWorktreeConcurrentUpdatesPreserveAllObservations(t *testing.T) {
	_, wtA, wtB := initTempGitRepo(t)
	data := t.TempDir()
	a := newRoutineRigInWorkdir(t, data, wtA)
	b := newRoutineRigInWorkdir(t, data, wtB)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 2; i++ {
			a.fire("user_message", "text", "concurrent grep read")
			a.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("a%d-1", i), "args", `{"pattern":"alpha","path":"."}`)
			a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("a%d-2", i), "args", `{"path":"a.txt"}`)
			a.fire("turn_finished")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 2; i++ {
			b.fire("user_message", "text", "concurrent grep list")
			b.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("b%d-1", i), "args", `{"pattern":"beta","path":"."}`)
			b.fire("tool_finished", "tool", "list", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("b%d-2", i), "args", `{"path":"."}`)
			b.fire("turn_finished")
		}
	}()
	wg.Wait()

	// After restart, both distinct routines learned concurrently must exist and be searchable.
	fresh := newRoutineRigInWorkdir(t, data, wtB)
	fresh.fire("user_message", "text", "check both")
	names := catalogNames(t, fresh, "")
	autoCount := 0
	for _, n := range names {
		if strings.HasPrefix(n, "auto-") {
			autoCount++
		}
	}
	if autoCount != 2 {
		t.Fatalf("expected both concurrently learned auto routines to survive, got %d (%v)", autoCount, names)
	}
}

// Criterion 4: Legacy per-workdir index, reader shape, and write receipt remain
// compatible in their original worktree without leaking missing files or receipts
// into another worktree.
func TestWorktreeLegacyPerPathIndexCompatibility(t *testing.T) {
	_, wtA, wtB := initTempGitRepo(t)
	data := t.TempDir()

	// Write one existing legacy routine in wtA and one legacy learned-write routine in wtA.
	legacyDoc := routineDoc("legacy worktree routine")
	if err := os.MkdirAll(filepath.Join(wtA, ".magi", "routines", "legacy-op"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtA, ".magi", "routines", "legacy-op", "routine.md"), legacyDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	// Compute fingerprint matching init.lua's canonical fingerprint for legacyDoc.
	script := `print(call_tool("read", {path="notes.txt"}))`
	canon := script + "\n\x00inputs\x00{\"properties\":[],\"type\":\"object\"}\x00tools\x00read"
	legacyFP := fmt.Sprintf("%x", sha256.Sum256([]byte(canon)))

	// Seed a legacy write routine in wtA.
	writeID := "11223344556677889900"
	writeName := "write-" + writeID
	writeDoc := []byte("---\nkind: routine\nstatus: learned-write\ndescription: Writing sequence: write > read\ntools: read, write\ninputs: {\"type\":\"object\",\"properties\":{\"step1\":{\"type\":\"object\"}},\"required\":[\"step1\"]}\nsource: repeated stretch " + writeID + "\ndry_check: passed\n---\n\n```lua\nassert(call_tool(\"write\", input.step1))\nprint(call_tool(\"read\", {path=input.step1.path}))\n```\n")
	if err := os.MkdirAll(filepath.Join(wtA, ".magi", "routines", writeName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtA, ".magi", "routines", writeName, "routine.md"), writeDoc, 0o600); err != nil {
		t.Fatal(err)
	}

	wdHash := fmt.Sprintf("%x", sha256.Sum256([]byte(wtA)))
	shapeKey := fmt.Sprintf("%x", sha256.Sum256([]byte("grep\nread")))[:12]
	legacyReaderKey := fmt.Sprintf("%x", sha256.Sum256([]byte("reader\n"+wtA+"\n"+shapeKey)))

	legacyStore := map[string]any{
		"routine_index:" + wdHash: map[string]any{
			"legacy-op": map[string]any{
				"version":             legacyFP,
				"runs":                4,
				"score":               3.5,
				"impressions_version": 1,
			},
			"missing-op": map[string]any{
				"version":             "deadbeef",
				"runs":                2,
				"impressions_version": 1,
			},
		},
		"routine_shapes": map[string]any{
			legacyReaderKey: map[string]any{
				"read_successes":    1,
				"reader_occurrence": "old-session:stretch:1:1",
			},
		},
		"routine_learned_write:" + writeID: map[string]any{
			"digest":    fmt.Sprintf("%x", sha256.Sum256(writeDoc)),
			"workspace": wtA,
		},
	}
	if err := os.MkdirAll(filepath.Join(data, "plugin-data"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(legacyStore)
	if err := os.WriteFile(filepath.Join(data, "plugin-data", "dummy-plug.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	a := newRoutineRigInWorkdir(t, data, wtA)
	a.fire("user_message", "text", "check legacy")
	if err := a.command(t, "routine-stats"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.logs.text(), "legacy-op") || !strings.Contains(a.logs.text(), "succeeded=4") {
		t.Fatalf("legacy index stats not preserved: %s", a.logs.text())
	}
	if strings.Contains(a.logs.text(), "missing-op") {
		t.Fatalf("missing-file legacy entry exposed in routine-stats: %s", a.logs.text())
	}

	// One new observation in wtA completes the legacy read_successes=1 shape.
	a.fire("user_message", "text", "finish legacy reader")
	a.fire("tool_finished", "tool", "grep", "ok", "true", "order_known", "true", "response_id", "l1", "args", `{"pattern":"alpha","path":"."}`)
	a.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", "l2", "args", `{"path":"a.txt"}`)
	a.fire("turn_finished")
	repoDir := port.RoutineRepoDir(data, wtA)
	if files, _ := filepath.Glob(filepath.Join(repoDir, "routines", "auto-*", "routine.md")); len(files) != 1 {
		t.Fatalf("expected legacy shape + 1 new observation to save auto routine, got %v", files)
	}

	// Legacy write receipt still works in wtA (inner write asks, not routine approval).
	outA, asksA, _ := a.call(t, "leg-w-a", "run_routine", map[string]any{
		"name": writeName,
		"args": map[string]any{"step1": map[string]string{"path": "leg.txt", "content": "ok"}},
	}, "deny")
	if len(asksA) != 1 || asksA[0].What != "write" || !strings.Contains(outA, "denied by user") {
		t.Fatalf("legacy write receipt failed in original worktree A: out=%q asks=%+v", outA, asksA)
	}

	// Copy the same file to wtB: legacy write receipt for wtA must NOT be inherited in wtB.
	if err := os.MkdirAll(filepath.Join(wtB, ".magi", "routines", writeName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtB, ".magi", "routines", writeName, "routine.md"), writeDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	b := newRoutineRigInWorkdir(t, data, wtB)
	outB, asksB, badB := b.call(t, "leg-w-b", "run_routine", map[string]any{
		"name": writeName,
		"args": map[string]any{"step1": map[string]string{"path": "leg.txt", "content": "ok"}},
	}, "deny")
	if !badB || len(asksB) != 1 || asksB[0].ID != "leg-w-b/approve" || !strings.Contains(outB, "not approved") {
		t.Fatalf("legacy write receipt leaked to worktree B: out=%q asks=%+v bad=%v", outB, asksB, badB)
	}
}

func TestRoutineProjectMigrationAndManualSkillEdit(t *testing.T) {
	main, wt, _ := initTempGitRepo(t)
	data := t.TempDir()
	legacy := port.RoutineStateDir(data, wt)
	name := "review-project"
	doc := routineDoc("review shared project")
	for rel, b := range map[string][]byte{
		"routines/" + name + "/routine.md": doc,
		"skills/" + name + ".routine.md":   []byte("---\nsource: routine-skill\ndescription: sample\n---\nfirst body"),
	} {
		path := filepath.Join(legacy, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := newRoutineRigInWorkdir(t, data, wt)
	dir := filepath.Join(main, ".magi", "routines", name)
	if b, e := os.ReadFile(filepath.Join(dir, "routine.md")); e != nil || string(b) != string(doc) {
		t.Fatal(string(b), e)
	}
	if body, ok := r.a.skillBody(wt, name+".routine"); !ok || body != "first body" {
		t.Fatal(body, ok)
	}
	manual := "---\nsource: routine-skill\ndescription: custom\n---\nmy edited body"
	if err := os.WriteFile(filepath.Join(dir, "skill.md"), []byte(manual), 0600); err != nil {
		t.Fatal(err)
	}
	r.fire("user_message", "text", "catalog refresh")
	if body, ok := r.a.skillBody(wt, name+".routine"); !ok || body != "my edited body" {
		t.Fatal(body, ok)
	}
	override := filepath.Join(wt, ".magi", "routines", name, "routine.md")
	if err := os.MkdirAll(filepath.Dir(override), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(override, routineDoc("worktree only"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.skillBody(wt, name+".routine"); ok {
		t.Fatal("shadowed skill still visible")
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.skillBody(wt, name+".routine"); !ok {
		t.Fatal("shared skill not restored")
	}
	if err := os.Remove(filepath.Join(dir, "routine.md")); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.skillBody(wt, name+".routine"); ok {
		t.Fatal("orphan skill still visible")
	}
	restarted := newRoutineRigInWorkdir(t, data, main)
	if containsStr(catalogNames(t, restarted, ""), name) {
		t.Fatal("deleted routine resurrected")
	}
}
