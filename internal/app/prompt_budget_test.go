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

	"github.com/sayaya1090/magi/internal/adapter/companionpolicy"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/companion"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func TestSkillListCapPrioritizesQueryAndAuthoredAndPreservesSearchAndLoad(t *testing.T) {
	wd := t.TempDir()
	claudeDir := filepath.Join(wd, ".claude", "skills")
	// 25 auto-generated engram skills
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("engram_skill_%02d", i)
		dir := filepath.Join(claudeDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("---\nname: %s\ndescription: auto skill %02d\n---\n\nbody %02d\n<!-- engram: auto -->\n", name, i, i)
		if i == 24 {
			body = "---\nname: engram_skill_24\ndescription: special quantum parser diagnostics\n---\n\nquantum body\n<!-- engram: auto -->\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 2 authored skills
	writeSkill(t, filepath.Join(wd, ".magi", "skills"), "curated_guide", "authored project workflow")
	writeSkill(t, filepath.Join(wd, ".magi", "skills"), "zz_hidden_manual", "very obscure manual")

	a := &App{states: map[session.SessionID]*sessionState{}, cfg: Config{MaxPromptSkills: 5}}
	block := a.skillBlockForQuery("s1", wd, "fix quantum parser issue")
	if !strings.Contains(block, "engram_skill_24") {
		t.Fatalf("query-matching skill must be promoted into top-k: %s", block)
	}
	if !strings.Contains(block, "curated_guide") {
		t.Fatalf("authored skill should outrank unmatching engram skills: %s", block)
	}
	if !strings.Contains(block, "more skills omitted") {
		t.Fatalf("omission hint missing: %s", block)
	}
	// Omitted skills must NOT be re-announced as mid-session arrivals.
	if arr := a.skillArrivals("s1", wd); len(arr) != 0 {
		t.Fatalf("omitted skills must not surface as arrivals: %v", arr)
	}
	// Omitted skill remains reachable by search and direct load.
	hits := a.searchSkills(wd, "engram_skill_00", 10)
	if len(hits) == 0 || hits[0].Name != "engram_skill_00" {
		t.Fatalf("searchSkills missed omitted skill: %+v", hits)
	}
	body, ok := a.skillBody(wd, "engram_skill_00")
	if !ok || !strings.Contains(body, "body 00") {
		t.Fatalf("direct skillBody failed for omitted skill: ok=%v body=%q", ok, body)
	}
}

func TestDeferredToolsExcludedInitiallyAndActivatedViaLoadTool(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	agent := AgentSpec{Name: "main"}
	specs := a.sessionToolSpecs(sid, agent)
	names := contextToolNames(specs)

	// Core tools are present; deferred and unconfigured env tools are excluded.
	for _, core := range []string{"read", "write", "edit", "bash", "grep", "glob", "list", "todowrite", "skill", "load_tool"} {
		if !names[core] {
			t.Errorf("core tool %q missing from opening catalog", core)
		}
	}
	for _, omitted := range []string{"schedule", "remember", "port_owner", "wait_for", "bash_output", "search_sessions", "coding_task", "recall_memory", "council", "ask_user", "route_interjection"} {
		if names[omitted] {
			t.Errorf("non-core/unconfigured tool %q should be omitted from opening catalog", omitted)
		}
	}

	// Search deferred tools via load_tool.
	found, err := a.loadDeferredTools(sid, agent, nil, "timer")
	if err != nil || !strings.Contains(found, "schedule") {
		t.Fatalf("deferred search missed schedule: %q %v", found, err)
	}

	// Activate schedule & remember via load_tool and verify frozen catalog updates.
	loaded, err := a.loadDeferredTools(sid, agent, []string{"schedule", "remember"}, "")
	if err != nil || !strings.Contains(loaded, "Loaded schedule:") || !strings.Contains(loaded, "Schema:") {
		t.Fatalf("loadDeferredTools failed: %q %v", loaded, err)
	}
	after := contextToolNames(a.sessionToolSpecs(sid, agent))
	if !after["schedule"] || !after["remember"] {
		t.Fatalf("activated tools not present in refreshed catalog: %v", after)
	}
	if after["port_owner"] {
		t.Fatalf("unrequested deferred tool should remain deferred")
	}

	// Direct call to an unloaded deferred tool still passes allowlist (zero regression).
	s := a.sessionInfo(ctx, sid)
	if a.gateAllowlist(ctx, s, agent, 0, event.Actor{Kind: event.ActorAgent, ID: "main"}, &session.ToolCall{Name: "label", CallID: "c1"}, "m1") {
		t.Fatal("deferred builtin tool should still be callable directly")
	}
}

func TestOfficeRoleKeepsWebFetchEagerAndEagerConfigDisablesDeferral(t *testing.T) {
	reg := builtin.Default()
	aWord := &App{tools: reg, states: map[session.SessionID]*sessionState{}, cfg: Config{ClientRole: "word"}}
	wordTools := contextToolNames(aWord.toolSpecs("s-word", AgentSpec{}))
	if !wordTools["webfetch"] {
		t.Fatal("word role must keep webfetch eager")
	}

	aEager := &App{tools: reg, states: map[session.SessionID]*sessionState{}, cfg: Config{EagerTools: true}}
	eagerTools := contextToolNames(aEager.toolSpecs("s-eager", AgentSpec{}))
	for _, name := range []string{"schedule", "remember", "webfetch", "wait_for"} {
		if !eagerTools[name] {
			t.Errorf("EagerTools=true should include %q", name)
		}
	}
	if eagerTools["load_tool"] {
		t.Error("load_tool should not be advertised when nothing is deferred")
	}
}

func TestRecallContextIsEagerInOpeningCatalog(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	sid, err := a.CreateSession(context.Background(), command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	opening := contextToolNames(a.sessionToolSpecs(sid, AgentSpec{}))
	if !opening["recall_context"] {
		t.Fatal("recall_context should be eagerly available in the opening catalog so folded/capped output links work without load_tool or catalog mutation")
	}
	restricted := contextToolNames(a.sessionToolSpecs(sid, AgentSpec{Name: "restricted", Tools: []string{"bash", "read"}}))
	if restricted["recall_context"] {
		t.Fatal("explicit allowlist without recall_context must not advertise recall_context")
	}
}

func TestPromptBudgetSummaryAndCompanionGuideCompact(t *testing.T) {
	c := companion.Contract{
		Purpose:          "Develop and maintain the Go terminal AI coding agent core, adapters, daemon and architecture docs.",
		Responsibilities: []string{"Maintain hexagonal adapter->app->core boundaries", "Maintain daemon and A2A paths"},
		Tasks: []companion.Task{{
			ID:          "agent-loop",
			Description: "Implement and fix internal/app and internal/core features with tests",
			Constraints: []string{"Keep adapter->app->core direction", "Keep council tool boundary"},
		}},
		Instructions: []string{"Verify every change with go test"},
	}
	g := companionpolicy.Guide(c)
	for _, want := range []string{"# Companion purpose", "agent-loop", "Keep council tool boundary", "Verify every change"} {
		if !strings.Contains(g, want) {
			t.Fatalf("compact guide missing %q:\n%s", want, g)
		}
	}
	// Ensure buildStepRequest works cleanly end-to-end with capped skills & deferred tools
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow", MaxPromptSkills: 5})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	tc := turnCtx{s: a.sessionInfo(ctx, sid), agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	req, _ := a.buildStepRequest(ctx, tc, nil, 0, 0)
	if len(req.Tools) == 0 || !strings.Contains(req.System, "# Available skills") {
		t.Fatalf("unexpected opening request: tools=%d", len(req.Tools))
	}
	_ = json.RawMessage(nil)
}
