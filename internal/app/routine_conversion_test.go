package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func makeSynthEvents(t *testing.T, turns []struct {
	prompt string
	calls  []struct {
		tool   string
		args   map[string]any
		out    string
		failed bool
	}
}) []event.Event {
	t.Helper()
	var evs []event.Event
	var seq int64
	msgIdx, callIdx := 0, 0
	add := func(e event.Event) {
		seq++
		e.Seq = seq
		evs = append(evs, e)
	}
	for _, turn := range turns {
		msgIdx++
		pdata, _ := json.Marshal(event.PromptSubmittedData{
			MessageID: fmt.Sprintf("u_%d", msgIdx),
			Parts:     []session.Part{{ID: fmt.Sprintf("pu_%d", msgIdx), Kind: session.PartText, Text: turn.prompt}},
		})
		add(event.Event{Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser, ID: "user"}, Data: pdata})
		for _, c := range turn.calls {
			msgIdx++
			callIdx++
			mid := fmt.Sprintf("msg_%d", msgIdx)
			cid := fmt.Sprintf("call_%d", callIdx)
			rawArgs, _ := json.Marshal(c.args)
			cdata, _ := json.Marshal(event.PartAppendedData{
				MessageID: mid,
				Role:      session.RoleAssistant,
				Part: session.Part{
					ID:       "pc_" + cid,
					Kind:     session.PartToolCall,
					ToolCall: &session.ToolCall{CallID: cid, Name: c.tool, Args: rawArgs},
				},
			})
			add(event.Event{Type: event.TypePartAppended, Actor: event.Actor{Kind: event.ActorAgent, ID: "main"}, Data: cdata})
			outRaw, _ := json.Marshal(c.out)
			rdata, _ := json.Marshal(event.PartAppendedData{
				MessageID: "tool_" + cid,
				Role:      session.RoleTool,
				Part: session.Part{
					ID:         "pr_" + cid,
					Kind:       session.PartToolResult,
					ToolResult: &session.ToolResult{CallID: cid, Content: outRaw, IsError: c.failed},
				},
			})
			add(event.Event{Type: event.TypePartAppended, Actor: event.Actor{Kind: event.ActorAgent, ID: c.tool}, Data: rdata})
		}
	}
	return evs
}

func statsForRoutine(t *testing.T, r *routineRig, name string) (string, map[string]string) {
	t.Helper()
	if err := r.command(t, "routine-stats"); err != nil {
		t.Fatal(err)
	}
	var last string
	for _, line := range strings.Split(r.logs.text(), "\n") {
		trimmed := strings.TrimPrefix(strings.TrimSpace(line), "[dummy-plug] ")
		if strings.HasPrefix(trimmed, name+" ") {
			last = trimmed
		}
	}
	if last == "" {
		t.Fatalf("routine-stats missing %s:\n%s", name, r.logs.text())
	}
	return last, parseStatsKV(last)
}

type funnelObserver struct {
	recordingObserver
	r *routineRig
}

func (o *funnelObserver) RoutineImpressions(_, request, eligible, shown string) {
	o.r.fire("routine_impressions", "request", request, "eligible", eligible, "shown", shown)
}

func (o *funnelObserver) ToolFinished(_, tool, args string, ok bool) {
	// Mirror pluginObserver.ToolFinishedWithDispatch: enqueue asynchronously without
	// draining so inner calls from run_routine (which holds the plugin lock) cannot deadlock.
	o.r.host.FireEventWith("tool_finished", map[string]string{
		"session":     string(o.r.sid),
		"tool":        tool,
		"args":        args,
		"ok":          fmt.Sprint(ok),
		"order_known": "true",
	})
}

// Criterion 1: distinguish eligible opportunity, actual prompt exposure, detail view (skill),
// direct execution without detail view, loaded execution, success, and failure.
func TestRoutineFunnelDistinguishesOpportunityExposureLoadDirectExecAndOutcome(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.put(t, filepath.Join(".magi", "routines", "ledger", "routine.md"), []byte("---\nkind: routine\ndescription: inspect ledger balance entries\ntools: read\ninputs: {\"type\":\"object\",\"properties\":{\"file\":{\"type\":\"string\",\"description\":\"Target ledger file\"}},\"required\":[\"file\"]}\n---\n\n```lua\nlocal text, err = call_tool(\"read\", {path=input.file})\nif not text then error(err) end\nprint(text)\n```\n"))
	r.a.cfg.Observer = &funnelObserver{r: r}

	// Turn 1: unrelated request — passively exposed (shown=1), NOT an eligible opportunity (eligible=0).
	r.fire("user_message", "text", "unrelated weather chat")
	r.a.resetTurnPrompt(r.sid)
	hints1 := r.a.routineHints(r.sid, r.s.Workdir, "unrelated weather chat", 1)
	if !strings.Contains(hints1, "ledger.routine:") {
		t.Fatalf("expected passive exposure for hand-written routine: %s", hints1)
	}
	r.fire("turn_finished")

	// Turn 2: eligible request + direct execution WITHOUT loading skill detail first -> succeeds.
	r.fire("user_message", "text", "inspect ledger balance")
	r.a.resetTurnPrompt(r.sid)
	hints2 := r.a.routineHints(r.sid, r.s.Workdir, "inspect ledger balance", 2)
	if !strings.Contains(hints2, "ledger.routine:") {
		t.Fatalf("expected eligible exposure: %s", hints2)
	}
	if out, _, failed := r.call(t, "direct-ok", "run_routine", map[string]any{"name": "ledger", "args": map[string]any{"file": "notes.txt"}}, "allow"); failed {
		t.Fatalf("direct execution failed: %s", out)
	}
	r.fire("turn_finished", "outcome", "verified")

	// Turn 3: eligible request + detail load via skill + execution that FAILS (missing file).
	r.fire("user_message", "text", "inspect ledger balance")
	r.a.resetTurnPrompt(r.sid)
	_ = r.a.routineHints(r.sid, r.s.Workdir, "inspect ledger balance", 3)
	if body, _, failed := r.call(t, "load-detail", "skill", map[string]any{"name": "ledger.routine"}, "allow"); failed || !strings.Contains(body, "**Inputs**") {
		t.Fatalf("skill load failed: %v %s", failed, body)
	}
	if _, _, failed := r.call(t, "loaded-fail", "run_routine", map[string]any{"name": "ledger", "args": map[string]any{"file": "missing.txt"}}, "allow"); !failed {
		t.Fatal("expected execution failure for missing file")
	}
	r.fire("turn_finished")

	// Turn 4: eligible request + direct execution without load that fails arg validation.
	r.fire("user_message", "text", "inspect ledger balance")
	r.a.resetTurnPrompt(r.sid)
	_ = r.a.routineHints(r.sid, r.s.Workdir, "inspect ledger balance", 4)
	if _, _, failed := r.call(t, "direct-bad-arg", "run_routine", map[string]any{"name": "ledger", "args": map[string]any{"bogus": "x"}}, "allow"); !failed {
		t.Fatal("expected validation failure for invalid args")
	}
	r.fire("turn_finished")

	line, kv := statsForRoutine(t, r, "ledger")
	t.Logf("funnel: %s", line)
	for k, want := range map[string]int{
		"eligible":       3,
		"shown":          4,
		"relevant_shown": 3,
		"loaded":         1,
		"called":         3,
		"direct_exec":    2,
		"succeeded":      1,
		"failed":         2,
		"verified":       1,
	} {
		if got := parseStatsInt(kv, k); got != want {
			t.Errorf("%s=%d, want %d (line: %s)", k, got, want, line)
		}
	}
}

// Criterion 1 & 3: when a routine (including read->grep) is created on the final turn
// with no subsequent request, natural recall must stay 0 while separate origin_query probe succeeds.
func TestRoutineReplayNoFollowupSeparatesOriginProbeFromNaturalRecall(t *testing.T) {
	evs := makeSynthEvents(t, []struct {
		prompt string
		calls  []struct {
			tool   string
			args   map[string]any
			out    string
			failed bool
		}
	}{
		{
			prompt: "인보이스 로그에서 패턴을 찾아서 확인해줘",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "read", args: map[string]any{"path": "notes.txt"}, out: "hello"},
				{tool: "grep", args: map[string]any{"path": "notes.txt", "pattern": "hello"}, out: "notes.txt:1:hello"},
			},
		},
		{
			prompt: "인보이스 로그에서 오류를 찾아서 확인해줘",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "read", args: map[string]any{"path": "notes.txt"}, out: "hello"},
				{tool: "grep", args: map[string]any{"path": "notes.txt", "pattern": "hello"}, out: "notes.txt:1:hello"},
			},
		},
	})
	sum := replayRoutineEvents(t, evs)
	if len(sum.Routines) == 0 {
		t.Fatalf("expected read->grep routine skill to be created on final turn; saved=%d", sum.Saved)
	}
	for name, rep := range sum.Routines {
		if !strings.HasPrefix(name, "auto-t") {
			t.Fatalf("expected read->grep auto-t routine, got %s", name)
		}
		t.Logf("no-followup %s: first=%d followup_turns=%d natural_eligible=%d natural_shown=%d origin_query=%t origin_rank=%d actual_runs=%d est_saved_calls=%d",
			name, rep.FirstTurn, rep.FollowupTurns, rep.NaturalEligible, rep.NaturalShown, rep.OriginQuery, rep.OriginRank, rep.ActualRuns, rep.EstSavedCalls)
		if rep.FirstTurn != 2 || rep.FollowupTurns != 0 {
			t.Fatalf("%s: expected created on last turn with 0 follow-up turns, got first=%d followup=%d", name, rep.FirstTurn, rep.FollowupTurns)
		}
		if rep.NaturalEligible != 0 || rep.NaturalShown != 0 || rep.NaturalMatched != 0 {
			t.Fatalf("%s: expected 0 natural recall with no follow-up turn, got eligible=%d shown=%d matched=%d", name, rep.NaturalEligible, rep.NaturalShown, rep.NaturalMatched)
		}
		if !rep.OriginQuery || rep.OriginRank != 1 {
			t.Fatalf("%s: expected separate origin_query probe to match at rank 1, got origin_query=%t rank=%d", name, rep.OriginQuery, rep.OriginRank)
		}
		if rep.ActualRuns != 0 || rep.MeasuredCohorts != 0 {
			t.Fatalf("%s: replay-only must report 0 actual runs/cohorts, got runs=%d cohorts=%d", name, rep.ActualRuns, rep.MeasuredCohorts)
		}
	}
}

// Criterion 2: generated skill descriptions concretely specify when to use, steps saved,
// required inputs, output, and failure conditions.
func TestRoutineSkillDescriptionsSpecifyWhenStepsInputsOutputAndErrors(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	// 1. Bound result path (flow-*)
	r.put(t, filepath.Join(".magi", "routines", "flow-sample", "routine.md"), []byte("---\nkind: routine\ndescription: Follow result fields from read to grep to read and return the final result\ntools: read, grep\ninputs: {\"type\":\"object\",\"required\":[\"start\"],\"properties\":{\"start\":{\"type\":\"object\",\"description\":\"Arguments for the initial read call\"}}}\nsource: verified result path abcdef1234567890\n---\n\n```lua\nlocal a = call_tool(\"read\", input.start)\nlocal b = call_tool(\"grep\", {path=a, pattern=\"x\"})\nprint(call_tool(\"read\", {path=b}))\n```\n"))
	// 2. Manual bash writing sequence
	r.put(t, filepath.Join(".magi", "routines", "batch-ops", "routine.md"), []byte("---\nkind: routine\nstatus: learned-write\ndescription: Writing sequence: bash (build) > bash (test)\ntools: bash\ninputs: {\"type\":\"object\",\"required\":[\"step1\",\"step2\"],\"properties\":{\"step1\":{\"type\":\"object\"},\"step2\":{\"type\":\"object\"}}}\nsource: repeated stretch deadbeef\n---\n\n```lua\ncall_tool(\"bash\", input.step1)\ncall_tool(\"bash\", input.step2)\n```\n"))
	// 3. Same-file write+read
	r.put(t, filepath.Join(".magi", "routines", "edit-verify", "routine.md"), []byte("---\nkind: routine\nstatus: learned-write\ndescription: Write and read the same file: edit > read (supply step1; read reuses its path)\ntools: edit, read\ninputs: {\"type\":\"object\",\"required\":[\"step1\"],\"properties\":{\"step1\":{\"type\":\"object\",\"description\":\"Arguments for edit\"},\"step2\":{\"type\":\"object\",\"description\":\"Optional read arguments. The path defaults to step1.path.\"}}}\nsource: repeated stretch cafebabe\n---\n\n```lua\ncall_tool(\"edit\", input.step1)\nprint(call_tool(\"read\", {path=input.step1.path}))\n```\n"))
	r.fire("user_message", "text", "refresh skills")

	for _, tc := range []struct {
		name        string
		descSubstrs []string
		bodySubstrs []string
	}{
		{
			name:        "flow-sample",
			descSubstrs: []string{"Requires: start."},
			bodySubstrs: []string{"**When to use.**", "**Steps saved.**", "**Inputs**", "`start` (required)", "**Output.**", "Final tool output", "**Errors.**", "extraction mismatch"},
		},
		{
			name:        "batch-ops",
			descSubstrs: []string{"Run 2 Bash commands", "known up front"},
			bodySubstrs: []string{"**When to use.**", "**Steps saved.**", "**Inputs**", "`step1` (required)", "`step2` (required)", "**Output.**", "**Errors.**", "permission policy"},
		},
		{
			name:        "edit-verify",
			descSubstrs: []string{"Supply the target path once", "Requires: step1."},
			bodySubstrs: []string{"**When to use.**", "**Steps saved.**", "**Inputs**", "`step1` (required)", "`step2` (optional)", "**Output.**", "updated file contents", "**Errors.**", "mismatched step2.path"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := routineSkill(r, tc.name+".routine")
			for _, want := range tc.descSubstrs {
				if !strings.Contains(desc, want) {
					t.Errorf("%s description missing %q: %q", tc.name, want, desc)
				}
			}
			raw, err := os.ReadFile(filepath.Join(r.s.Workdir, ".magi", "skills", tc.name+".routine.md"))
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			for _, want := range tc.bodySubstrs {
				if !strings.Contains(body, want) {
					t.Errorf("%s skill body missing %q:\n%s", tc.name, want, body)
				}
			}
		})
	}
}

// Criterion 2: pure file-range shell wrappers and simple/manual wrappers must not
// crowd out useful bound candidates or keep getting repeatedly exposed.
func TestSimpleWrappersDoNotCrowdOutUsefulRoutinesOrRepeatForever(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell pipeline")
	}
	r := newRoutineRig(t, t.TempDir(), routineFile)

	// 1. Pre-existing legacy pure file-range shell wrapper on disk must be excluded from prompt skill index.
	r.put(t, filepath.Join(".magi", "routines", "write-rangelegacy", "routine.md"), []byte("---\nkind: routine\nstatus: learned-write\ndescription: Process each supplied file with nl -ba {file} | sed -n {arg1}\ntools: bash\ninputs: {\"type\":\"object\",\"required\":[\"items\"],\"properties\":{\"items\":{\"type\":\"array\",\"items\":{\"type\":\"object\",\"required\":[\"file\",\"arg1\"],\"properties\":{\"file\":{\"type\":\"string\"},\"arg1\":{\"type\":\"string\"}}}}}}\nsource: repeated file pipeline rangelegacy\n---\n\n```lua\nprint(\"ok\")\n```\n"))
	// 2. Repeated pure file-range bash commands must not learn a new file pipeline routine.
	for i := 0; i < 3; i++ {
		r.fire("user_message", "text", "파일 구간 확인")
		for j := 0; j < 2; j++ {
			cmd := fmt.Sprintf(`{"command":"nl -ba src/f%d_%d.go | sed -n 1,50p"}`, i, j)
			r.fire("tool_finished", "tool", "bash", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("r-%d-%d", i, j), "args", cmd)
		}
		r.fire("turn_finished")
	}
	if routineSkill(r, "write-rangelegacy.routine") != "" {
		t.Fatal("legacy pure file-range shell wrapper was promoted into routine skills")
	}
	learnedWrites, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/write-*/routine.md"))
	if len(learnedWrites) != 1 { // only write-rangelegacy that we planted
		t.Fatalf("pure file-range commands learned a new routine: %v", learnedWrites)
	}

	// 3. Learn a manual wrapper (grep>read) AND plant a useful bound workflow.
	manualName := learnReaders(t, r, func(turn, call int) string { return fmt.Sprintf("m-%d-%d", turn, call) })
	// Plant a useful bound 3-step dataflow routine with 0 runs yet (new routine).
	r.put(t, filepath.Join(".magi", "routines", "flow-useful", "routine.md"), []byte("---\nkind: routine\ndescription: Follow result fields from read to grep to read and return the final result\ntools: read, grep\ninputs: {\"type\":\"object\",\"required\":[\"start\"],\"properties\":{\"start\":{\"type\":\"object\"}}}\nsource: verified result path 1111222233334444\n---\n\n```lua\nprint(\"ok\")\n```\n"))
	// Simulate observed 3-step savings in routine_savings for flow-useful via idle or routine_index.
	r.fire("user_message", "text", "completely unrelated design question")

	// On unrelated request, manual wrapper must NOT be passively exposed in routineHints.
	hintsUnrelated := r.a.routineHints(r.sid, r.s.Workdir, "completely unrelated design question", 10)
	if strings.Contains(hintsUnrelated, manualName+".routine:") {
		t.Fatalf("manual wrapper passively exposed on unrelated turn:\n%s", hintsUnrelated)
	}
	if !strings.Contains(hintsUnrelated, "flow-useful.routine:") {
		t.Fatalf("useful bound routine missing from hints:\n%s", hintsUnrelated)
	}

	// Under MaxPromptSkills=1 overflow, useful bound routine must beat manual wrapper even when unrun.
	r.a.cfg.MaxPromptSkills = 1
	hintsOverflow := r.a.routineHints(r.sid, r.s.Workdir, "unrelated overflow check", 11)
	if strings.Contains(hintsOverflow, manualName+".routine:") || !strings.Contains(hintsOverflow, "flow-useful.routine:") {
		t.Fatalf("manual wrapper crowded out useful bound routine under overflow:\n%s", hintsOverflow)
	}
	r.a.cfg.MaxPromptSkills = 0

	// 4. Repeatedly ignored simple/manual wrapper retires early on idle (5 relevant impressions, 0 loads/runs).
	for i := 0; i < 5; i++ {
		recordImpression(r, manualName, 100+i)
	}
	r.fire("idle")
	r.fire("user_message", "text", "after idle")
	if routineSkill(r, manualName+".routine") != "" {
		t.Fatalf("ignored simple/manual wrapper kept its skill after 5 relevant impressions with 0 loads/runs")
	}
	if routineSkill(r, "flow-useful.routine") == "" {
		t.Fatalf("new useful bound routine was wrongly dropped on idle")
	}
}

// Criterion 3: evaluate request-time search and ranking across same request,
// paraphrased follow-up request, and unrelated request, and report origin vs natural recall.
func TestRoutineSearchAndRankingAcrossSameParaphrasedAndUnrelatedRequests(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.file(t, "ledger_a.txt", "row1\n")
	r.file(t, "ledger_b.txt", "row2\n")

	// Learn a manual grep->read routine under Korean task vocabulary with particles and Unicode middle dot.
	for i, f := range []string{"ledger_a.txt", "ledger_b.txt"} {
		r.fire("user_message", "text", "인보이스·정산 로그를 분석해줘")
		r.fire("tool_finished", "order_known", "true", "tool", "grep", "args", `{"path":"notes.txt","pattern":"hello"}`, "ok", "true", "response_id", fmt.Sprintf("k-%d-0", i))
		r.fire("tool_finished", "order_known", "true", "tool", "read", "args", `{"path":"`+f+`"}`, "ok", "true", "response_id", fmt.Sprintf("k-%d-1", i))
		r.fire("turn_finished")
	}
	r.fire("user_message", "text", "refresh")

	var learned string
	for _, sk := range r.a.availableSkills(r.s.Workdir) {
		if strings.HasPrefix(sk.Name, "auto-t") && strings.HasSuffix(sk.Name, ".routine") {
			learned = strings.TrimSuffix(sk.Name, ".routine")
		}
	}
	if learned == "" {
		t.Fatal("expected auto-t routine skill")
	}

	// Also add an unrelated distractor routine.
	r.put(t, filepath.Join(".magi", "routines", "deploy-check", "routine.md"), routineDoc("verify staging deployment health"))
	r.fire("user_message", "text", "refresh")

	all := r.a.availableSkills(r.s.Workdir)

	rankOf := func(query string) (int, int) {
		hits := r.a.rankRoutines(r.sid, r.s.Workdir, query, all)
		for i, h := range hits {
			if h.name == learned {
				return i + 1, h.score
			}
		}
		return 0, 0
	}

	// 1. Same request (exact & whitespace-normalized)
	sameRank, sameScore := rankOf("인보이스·정산 로그를 분석해줘")
	normRank, normScore := rankOf("  인보이스·정산   로그를   분석해줘  ")
	// 2. Paraphrased follow-up request (changed particles/endings & reordered phrasing)
	paraRank, paraScore := rankOf("정산에서 인보이스 로그의 내역을 분석하세요")
	// 3. Unrelated request
	unrelRank, unrelScore := rankOf("CSS 버튼 색상을 파란색으로 바꿔줘")

	t.Logf("ranking %s: same=(rank=%d,score=%d) norm=(rank=%d,score=%d) paraphrased=(rank=%d,score=%d) unrelated=(rank=%d,score=%d)",
		learned, sameRank, sameScore, normRank, normScore, paraRank, paraScore, unrelRank, unrelScore)

	if sameRank != 1 || sameScore < 50 {
		t.Fatalf("same request failed to rank #1: rank=%d score=%d", sameRank, sameScore)
	}
	if normRank != 1 || normScore < 50 {
		t.Fatalf("normalized same request failed to rank #1: rank=%d score=%d", normRank, normScore)
	}
	if paraRank != 1 || paraScore < 6 {
		t.Fatalf("paraphrased request failed to rank #1: rank=%d score=%d", paraRank, paraScore)
	}
	if unrelRank != 0 || unrelScore != 0 {
		t.Fatalf("unrelated request falsely matched: rank=%d score=%d", unrelRank, unrelScore)
	}

	// searchSkills must also return the routine on paraphrased query and stay empty on unrelated boilerplate.
	searchPara := r.a.searchSkills(r.s.Workdir, "정산에서 인보이스 로그를 분석합니다", 10)
	foundPara := false
	for _, sk := range searchPara {
		if sk.Name == learned+".routine" {
			foundPara = true
		}
	}
	if !foundPara {
		t.Fatalf("searchSkills missed routine on paraphrased query: %+v", searchPara)
	}
	searchUnrel := r.a.searchSkills(r.s.Workdir, "file error output step", 10)
	for _, sk := range searchUnrel {
		if sk.Name == learned+".routine" {
			t.Fatalf("searchSkills falsely matched manual routine on generic boilerplate words: %+v", searchUnrel)
		}
	}

	// Multi-turn replay: verify separate reporting of origin_query vs subsequent natural recall.
	evs := makeSynthEvents(t, []struct {
		prompt string
		calls  []struct {
			tool   string
			args   map[string]any
			out    string
			failed bool
		}
	}{
		{
			prompt: "인보이스 로그를 분석해줘",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "read", args: map[string]any{"path": "notes.txt"}, out: "hello"},
				{tool: "grep", args: map[string]any{"path": "notes.txt", "pattern": "hello"}, out: "notes.txt:1:hello"},
			},
		},
		{
			prompt: "인보이스 로그를 분석해줘",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "read", args: map[string]any{"path": "notes.txt"}, out: "hello"},
				{tool: "grep", args: map[string]any{"path": "notes.txt", "pattern": "hello"}, out: "notes.txt:1:hello"},
			},
		},
		// Turn 3: unrelated follow-up -> must NOT trigger natural eligible/shown for manual wrapper.
		{
			prompt: "버튼 색상을 녹색으로 바꿔줘",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "bash", args: map[string]any{"command": "echo css"}, out: "css"},
			},
		},
		// Turn 4: paraphrased follow-up -> natural eligible & shown!
		{
			prompt: "인보이스에서 로그의 내역을 분석하세요",
			calls: []struct {
				tool   string
				args   map[string]any
				out    string
				failed bool
			}{
				{tool: "read", args: map[string]any{"path": "notes.txt"}, out: "hello"},
				{tool: "grep", args: map[string]any{"path": "notes.txt", "pattern": "hello"}, out: "notes.txt:1:hello"},
			},
		},
	})
	sum := replayRoutineEvents(t, evs)
	if len(sum.Routines) != 1 {
		t.Fatalf("expected 1 routine from replay, got %d", len(sum.Routines))
	}
	for name, rep := range sum.Routines {
		if !strings.HasPrefix(name, "auto-t") {
			t.Fatalf("expected read->grep auto-t routine, got %s", name)
		}
		t.Logf("followup-replay %s: first=%d followup_turns=%d natural_eligible=%d natural_shown=%d origin_query=%t origin_rank=%d",
			name, rep.FirstTurn, rep.FollowupTurns, rep.NaturalEligible, rep.NaturalShown, rep.OriginQuery, rep.OriginRank)
		if rep.FollowupTurns != 2 {
			t.Fatalf("expected 2 follow-up turns after creation on turn 2, got %d", rep.FollowupTurns)
		}
		if rep.NaturalEligible != 1 || rep.NaturalShown != 1 {
			t.Fatalf("expected 1 natural recall on paraphrased turn (and 0 on unrelated turn), got eligible=%d shown=%d", rep.NaturalEligible, rep.NaturalShown)
		}
		if !rep.OriginQuery || rep.OriginRank != 1 {
			t.Fatalf("expected origin_query=true rank=1, got %t rank=%d", rep.OriginQuery, rep.OriginRank)
		}
	}
}

// Criterion 4: compare direct calls vs routines including exposure tokens and input authoring cost,
// separate replay/structure estimates from actual execution records, and do not batch-exclude
// new routines with few observations.
func TestRoutineSavingsCompareExposureAndAuthoringAndSeparateEstimateFromActual(t *testing.T) {
	// 1. Learn a 3-step bound dataflow (flow-*) AND a 2-step manual wrapper (auto-t*) in the same workspace.
	var past []port.SessionSteps
	for _, id := range []string{"s1", "s2"} {
		a0, _ := json.Marshal(map[string]string{"path": "start-" + id})
		a1, _ := json.Marshal(map[string]string{"path": "mid-" + id})
		a2, _ := json.Marshal(map[string]string{"path": "end-" + id})
		past = append(past, port.SessionSteps{Session: id, Steps: []port.ChildStep{
			{Name: "read", Args: a0, Turn: 1, ResponseID: "r0", CallOrder: 1, ResultOrder: 2, Output: "mid-" + id},
			{Name: "read", Args: a1, Turn: 1, ResponseID: "r1", CallOrder: 3, ResultOrder: 4, Output: "end-" + id},
			{Name: "read", Args: a2, Turn: 1, ResponseID: "r2", CallOrder: 5, ResultOrder: 6, Output: "done-" + id},
		}})
	}
	r := newRoutineRigWithHistory(t, t.TempDir(), past, nil)
	r.fire("idle")
	flowFiles, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/flow-*/routine.md"))
	if len(flowFiles) != 1 {
		t.Fatalf("expected 1 bound flow routine, got %v", flowFiles)
	}
	boundName := filepath.Base(filepath.Dir(flowFiles[0]))
	manualName := learnReaders(t, r, func(turn, call int) string { return fmt.Sprintf("cmp-%d-%d", turn, call) })

	// Refresh index (0 executions so far -> both are low-observation new routines).
	idx := routineIndex(t, r, "compare savings")
	if !strings.Contains(idx, "- "+boundName+":") || !strings.Contains(idx, "- "+manualName+":") {
		t.Fatalf("low-observation new routines must not be batch-excluded:\n%s", idx)
	}
	// Bound routine must rank ahead of manual wrapper.
	if strings.Index(idx, "- "+boundName+":") > strings.Index(idx, "- "+manualName+":") {
		t.Fatalf("bound routine should rank ahead of manual wrapper:\n%s", idx)
	}

	boundLine, boundKV := statsForRoutine(t, r, boundName)
	manualLine, manualKV := statsForRoutine(t, r, manualName)
	t.Logf("estimate-only bound:  %s", boundLine)
	t.Logf("estimate-only manual: %s", manualLine)

	// Before any execution: actual runs and cohorts MUST be 0 while estimates include exposure + authoring costs.
	if parseStatsInt(boundKV, "actual_runs") != 0 || parseStatsInt(boundKV, "measured_cohorts") != 0 {
		t.Fatalf("expected 0 actual runs/cohorts before execution: %s", boundLine)
	}
	if parseStatsInt(boundKV, "est_saved_calls") != 2 || parseStatsInt(manualKV, "est_saved_calls") != 1 {
		t.Fatalf("unexpected est_saved_calls: bound=%s manual=%s", boundKV["est_saved_calls"], manualKV["est_saved_calls"])
	}
	boundAuth := parseStatsInt(boundKV, "est_authoring_tokens")
	manualAuth := parseStatsInt(manualKV, "est_authoring_tokens")
	if boundAuth <= 0 || manualAuth <= boundAuth {
		t.Fatalf("expected manual wrapper authoring cost (%d) > bound routine authoring cost (%d)", manualAuth, boundAuth)
	}
	boundNet := parseStatsInt(boundKV, "est_net_per_run_tokens")
	manualNet := parseStatsInt(manualKV, "est_net_per_run_tokens")
	if boundNet <= manualNet {
		t.Fatalf("expected bound net savings (%d) > manual net savings (%d)", boundNet, manualNet)
	}
	// Hand-written single-step readit (0 saved calls) must have negative estimated net savings after exposure + authoring.
	_, readitKV := statsForRoutine(t, r, "readit")
	if readitNet := parseStatsInt(readitKV, "est_net_per_run_tokens"); readitNet >= 0 {
		t.Fatalf("single-step wrapper should have negative estimated net savings, got %d", readitNet)
	}

	// Low-observation bound routine with only 2 relevant exposures and 0 runs must survive idle.
	for i := 0; i < 2; i++ {
		recordImpression(r, boundName, 50+i)
	}
	r.fire("idle")
	if afterIdle := routineIndex(t, r, "after idle"); !strings.Contains(afterIdle, "- "+boundName+":") {
		t.Fatalf("low-observation new bound routine was excluded after only 2 exposures:\n%s", afterIdle)
	}

	// Now execute bound routine for real + record 1 paired verified cohort -> actual metrics populate separately from estimates.
	r.a.cfg.Observer = &funnelObserver{r: r}
	r.a.tools.Register(&fakeTool{name: "read", answer: func(a map[string]any) string {
		return map[string]string{"s0": "s1", "s1": "s2", "s2": "ok"}[a["path"].(string)]
	}})
	r.fire("user_message", "text", "run linked chain")
	recordImpression(r, boundName, 200)
	if out, _, failed := r.call(t, "real-flow", "run_routine", map[string]any{"name": boundName, "args": map[string]any{"start": map[string]string{"path": "s0"}}}, "allow"); failed || !strings.Contains(out, "ok") {
		t.Fatalf("bound routine execution failed: %s", out)
	}
	r.fire("turn_finished", "outcome", "verified", "model", "m", "elapsed_ms", "10", "tokens", "600", "input_tokens", "500", "cached_tokens", "0", "output_tokens", "100", "cache_reported", "true")
	// Direct baseline turn on same request+model
	r.fire("user_message", "text", "run linked chain")
	recordImpression(r, boundName, 201)
	for k := 0; k < 3; k++ {
		r.fire("tool_finished", "tool", "read", "ok", "true", "order_known", "true", "response_id", fmt.Sprintf("d-%d", k), "args", fmt.Sprintf(`{"path":"s%d"}`, k))
	}
	r.fire("turn_finished", "outcome", "verified", "model", "m", "elapsed_ms", "30", "tokens", "2400", "input_tokens", "2100", "cached_tokens", "0", "output_tokens", "300", "cache_reported", "true")

	actualLine, actualKV := statsForRoutine(t, r, boundName)
	t.Logf("after-actual bound: %s", actualLine)
	if parseStatsInt(actualKV, "actual_runs") != 1 || parseStatsInt(actualKV, "measured_cohorts") != 1 {
		t.Fatalf("expected actual_runs=1 measured_cohorts=1 after real execution: %s", actualLine)
	}
	if parseStatsInt(actualKV, "actual_authoring_tokens") <= 0 {
		t.Fatalf("expected positive actual_authoring_tokens after real run_routine call: %s", actualLine)
	}
	if !strings.Contains(actualLine, "estimated_net_input_tokens=") || !strings.Contains(actualLine, "priced_pairs=1") {
		t.Fatalf("expected measured priced cohort alongside structural estimate: %s", actualLine)
	}
}
