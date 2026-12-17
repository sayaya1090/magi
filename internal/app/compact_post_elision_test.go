package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/model"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func postElisionApp(t *testing.T, llm *usageLLM, window int, cfg Config, reg *builtin.Registry) (*App, session.SessionID) {
	t.Helper()
	st, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mreg := model.NewRegistry()
	mreg.Register(model.Info{ID: "win", ContextWindow: window})
	cfg.Models = mreg
	if cfg.CompactRatio == 0 {
		cfg.CompactRatio = 0.8
	}
	if cfg.Permission == "" {
		cfg.Permission = "allow"
	}
	if reg == nil {
		reg = builtin.NewRegistry()
	}
	a := New(st, llm, reg, bus.New(), nil, cfg)
	sid, err := a.CreateSession(context.Background(), command.CreateSession{
		Workdir: t.TempDir(),
		Model:   session.ModelRef{Model: "win"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, sid
}

func appendTimedEvent(t *testing.T, a *App, sid session.SessionID, ts time.Time, typ event.Type, data []byte) {
	t.Helper()
	if _, err := a.store.Append(context.Background(), sid, event.Event{
		TS:    ts,
		Type:  typ,
		Actor: event.Actor{Kind: event.ActorAgent, ID: "default"},
		Data:  data,
	}); err != nil {
		t.Fatal(err)
	}
}

func appendTimedPart(t *testing.T, a *App, sid session.SessionID, ts time.Time, msgID string, role session.Role, part session.Part) {
	t.Helper()
	d, err := json.Marshal(event.PartAppendedData{MessageID: msgID, Role: role, Part: part})
	if err != nil {
		t.Fatal(err)
	}
	appendTimedEvent(t, a, sid, ts, event.TypePartAppended, d)
}

func appendTimedUserPrompt(t *testing.T, a *App, sid session.SessionID, ts time.Time, msgID, text string) {
	t.Helper()
	d, err := json.Marshal(event.PromptSubmittedData{
		MessageID: msgID,
		Parts:     []session.Part{{Kind: session.PartText, Text: text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	appendTimedEvent(t, a, sid, ts, event.TypePromptSubmitted, d)
}

func countEventType(evs []event.Event, typ event.Type) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// seedPollingHistory builds a history with:
//   - ~keptTokens of non-elidable conversation (user/assistant text + newest tool result)
//   - ~elidableTokens spread across digested bulky tool results (eligible for tier-1 elision)
//
// Total messages ≈ keptTokens + elidableTokens (4 bytes/token).
func seedPollingHistory(t *testing.T, a *App, sid session.SessionID, ts time.Time, keptTokens, elidableTokens int) {
	t.Helper()
	appendTimedUserPrompt(t, a, sid, ts, "u0", "monitor status")
	// Create 8 turns of non-elidable assistant text so compactNowHeld always has enough
	// facts beyond keepRecentEvents (6) when full compaction is expected to run.
	const turns = 8
	perTurnChars := (keptTokens * 4) / turns
	for i := 0; i < turns; i++ {
		appendTimedPart(t, a, sid, ts, fmt.Sprintf("k%d", i), session.RoleAssistant, session.Part{
			Kind: session.PartText,
			Text: strings.Repeat("k", perTurnChars),
		})
	}
	// Digested bulky tool results that elision can replace with stubs.
	if elidableTokens > 0 {
		const chunks = 5
		perChunkChars := (elidableTokens * 4) / chunks
		for i := 0; i < chunks; i++ {
			cid := fmt.Sprintf("elide_%d", i)
			raw, _ := json.Marshal(strings.Repeat("e", perChunkChars))
			appendTimedPart(t, a, sid, ts, "tr_"+cid, session.RoleTool, session.Part{
				Kind:       session.PartToolResult,
				ToolResult: &session.ToolResult{CallID: cid, Content: raw},
			})
			appendTimedPart(t, a, sid, ts, "td_"+cid, session.RoleAssistant, session.Part{
				Kind: session.PartText,
				Text: "noted",
			})
		}
	}
	// Newest tool result (exempt from elision).
	latestRaw, _ := json.Marshal("latest-ok")
	appendTimedPart(t, a, sid, ts, "tr_latest", session.RoleTool, session.Part{
		Kind:       session.PartToolResult,
		ToolResult: &session.ToolResult{CallID: "latest", Content: latestRaw},
	})
}

func TestMaybeCompactPostElisionHotCacheDeferAndHardCap(t *testing.T) {
	// Soft budget = 120K (CompactMaxTokens), hard budget = 240K (2 * CompactMaxTokens on 1M window).
	t.Run("305K_to_180K_defers_full_compaction_when_cache_hot", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		hotTS := time.Now().Add(-1 * time.Minute)
		seedPollingHistory(t, a, sid, hotTS, 175_000, 125_000)
		sys := strings.Repeat("s", 20_000) // 5K fixed tokens -> total ~305K pre-elision, ~180K post-elision

		// Simulate prior provider usage reflecting the pre-elision 305K request.
		a.setPromptTokens(sid, 305_000)

		ctx := context.Background()
		evs, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to report true because elision occurred")
		}
		after, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n := countEventType(after, event.TypeResultElided); n == 0 {
			t.Fatal("expected tool result elision events")
		}
		if n := countEventType(after, event.TypeCompaction); n != 0 {
			t.Fatalf("expected hot-cache deferral after 305K->180K elision, got %d compaction(s)", n)
		}
		if llm.calls != 0 {
			t.Fatalf("expected summarizer not to be called on hot-cache deferral, got %d call(s)", llm.calls)
		}
		if got := a.realPromptTokens(sid); got != 0 {
			t.Fatalf("expected stale provider prompt_tokens to be cleared after elision, got %d", got)
		}
	})

	t.Run("305K_to_250K_runs_full_compaction_when_cache_hot", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		hotTS := time.Now().Add(-1 * time.Minute)
		seedPollingHistory(t, a, sid, hotTS, 245_000, 55_000)
		sys := strings.Repeat("s", 20_000) // 5K fixed tokens -> total ~305K pre-elision, ~250K post-elision (>240K hard)
		a.setPromptTokens(sid, 305_000)

		ctx := context.Background()
		evs, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to return true")
		}
		after, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n := countEventType(after, event.TypeResultElided); n == 0 {
			t.Fatal("expected elision events before full compaction")
		}
		if n := countEventType(after, event.TypeCompaction); n != 1 {
			t.Fatalf("expected full compaction when 305K->250K exceeds 240K hard budget, got %d compaction(s)", n)
		}
		if llm.calls == 0 {
			t.Fatal("expected summarizer LLM to be called")
		}
	})
}

func TestMaybeCompactPostElisionColdCacheSoftBudget(t *testing.T) {
	t.Run("cold_cache_305K_to_180K_runs_full_compaction", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		coldTS := time.Now().Add(-10 * time.Minute)
		seedPollingHistory(t, a, sid, coldTS, 175_000, 125_000)
		sys := strings.Repeat("s", 20_000) // ~305K -> ~180K (>120K soft budget, <=240K hard budget)
		a.setPromptTokens(sid, 305_000)

		ctx := context.Background()
		evs, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to return true")
		}
		after, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n := countEventType(after, event.TypeResultElided); n == 0 {
			t.Fatal("expected elision events")
		}
		if n := countEventType(after, event.TypeCompaction); n != 1 {
			t.Fatalf("cold cache must enforce soft budget (180K > 120K) and run full compaction, got %d", n)
		}
	})

	t.Run("cold_cache_elision_within_soft_budget_skips_summary", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		coldTS := time.Now().Add(-10 * time.Minute)
		seedPollingHistory(t, a, sid, coldTS, 95_000, 65_000)
		sys := strings.Repeat("s", 20_000) // ~165K -> ~100K (<=120K soft budget)
		a.setPromptTokens(sid, 165_000)

		ctx := context.Background()
		evs, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to report true because elision occurred")
		}
		after, err := a.store.Read(ctx, sid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n := countEventType(after, event.TypeResultElided); n == 0 {
			t.Fatal("expected elision events")
		}
		if n := countEventType(after, event.TypeCompaction); n != 0 {
			t.Fatalf("expected no full compaction when post-elision fits soft budget, got %d", n)
		}
		if llm.calls != 0 {
			t.Fatalf("expected summarizer not to run, got %d call(s)", llm.calls)
		}
	})
}

func TestMaybeCompactPostElisionStubCostAndTarget(t *testing.T) {
	t.Run("stub_cost_pushes_slightly_over_budget_triggers_compaction", func(t *testing.T) {
		// Window = 5000, CompactRatio = 0.8 -> budget = 4000 tokens (16000 bytes).
		// Kept messages + fixed = 3980 tokens. One digested result = 1000 tokens (4000 bytes).
		// Without counting the ~180-byte (~45-token) stub, naive savings (1000 tokens) would
		// appear to cover the 980-token overage. With the stub included, remaining context is
		// 3980 + 45 = 4025 > 4000, so cold-cache full compaction must run.
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 5_000, Config{CompactRatio: 0.8}, nil)
		coldTS := time.Now().Add(-10 * time.Minute)
		appendTimedUserPrompt(t, a, sid, coldTS, "u0", "check")
		for i := 0; i < 8; i++ {
			appendTimedPart(t, a, sid, coldTS, fmt.Sprintf("k%d", i), session.RoleAssistant, session.Part{
				Kind: session.PartText,
				Text: strings.Repeat("k", 1980),
			})
		}
		// Digested result: 4000 bytes (~1000 tokens). Stub is ~180 bytes (~45 tokens).
		raw, _ := json.Marshal(strings.Repeat("e", 3998))
		appendTimedPart(t, a, sid, coldTS, "tr_c1", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "c1", Content: raw},
		})
		appendTimedPart(t, a, sid, coldTS, "td_c1", session.RoleAssistant, session.Part{
			Kind: session.PartText,
			Text: "ok",
		})
		latestRaw, _ := json.Marshal("done")
		appendTimedPart(t, a, sid, coldTS, "tr_latest", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "latest", Content: latestRaw},
		})

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		msgs := reconstruct(evs)
		// Verify test arithmetic: raw without c1 is <= 4000, but with elideStub(len(raw)) is > 4000.
		preTokens := estimateTokens("", msgs)
		withStubTokens := preTokens - len(raw)/4 + len(elideStub(len(raw)))/4
		withoutStubTokens := preTokens - len(raw)/4
		if withoutStubTokens > 4000 || withStubTokens <= 4000 {
			t.Fatalf("bad test boundary: pre=%d withoutStub=%d withStub=%d budget=4000", preTokens, withoutStubTokens, withStubTokens)
		}

		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, msgs, "") {
			t.Fatal("expected maybeCompact to return true")
		}
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) != 1 {
			t.Fatalf("expected 1 elided result, got %d", countEventType(after, event.TypeResultElided))
		}
		if countEventType(after, event.TypeCompaction) != 1 {
			t.Fatalf("stub cost leaves context over budget (%d > 4000), expected full compaction", withStubTokens)
		}
	})

	t.Run("elide_target_accounts_for_stub_overhead", func(t *testing.T) {
		a, sid := elideApp(t)
		big := strings.Repeat("x", 3998) // 4000 JSON bytes (~1000 gross tokens, ~955 net after ~180B stub)
		evs := seed(t, a, sid,
			userPromptEvt(t, "m1", "check"),
			elidePart(t, "c1", big, session.RoleTool),
			elideText(t, "t1", "first"),
			elidePart(t, "c2", big, session.RoleTool),
			elideText(t, "t2", "second"),
			elidePart(t, "c3", big, session.RoleTool),
		)
		// overTokens=980: gross 4000/4=1000 would have stopped after 1 result, but net is ~955 < 980.
		n, covered := a.elideResultsToTarget(context.Background(), session.Session{ID: sid},
			event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), 980, 980)
		if n != 2 || !covered {
			t.Fatalf("expected both digested results elided once stub size is deducted, got n=%d covered=%v", n, covered)
		}
	})
}

type stubPreviewTool struct{ name string }

func (s stubPreviewTool) Name() string            { return s.name }
func (s stubPreviewTool) Description() string     { return "stub" }
func (s stubPreviewTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s stubPreviewTool) Execute(context.Context, json.RawMessage, port.ToolEnv) (session.ToolResult, error) {
	return session.ToolResult{}, nil
}

func previewCapableRegistry() *builtin.Registry {
	reg := builtin.NewRegistry()
	reg.Register(stubPreviewTool{name: "bash"})
	reg.Register(stubPreviewTool{name: "read"})
	reg.Register(stubPreviewTool{name: "dummy_plug"})
	reg.Register(stubPreviewTool{name: "recall_context"})
	reg.Register(stubPreviewTool{name: "load_tool"})
	return reg
}

func TestMaybeCompactPostElisionPreviewedResults(t *testing.T) {
	makePreviewBashOutput := func(n int) string {
		return "exit 0\noutput: /tmp/run.log (120000 bytes — all of it is above)\n" + strings.Repeat("ok line\n", n)
	}

	t.Run("unelided_previewed_bash_result_does_not_reinflate_post_elision", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		reg := previewCapableRegistry()
		// Register dummy_plug and recall_context-compatible specs by using a normal app with builtin registry.
		// Soft budget = 12_000 on 15_000 window.
		a, sid := postElisionApp(t, llm, 15_000, Config{CompactRatio: 0.8}, reg)
		coldTS := time.Now().Add(-10 * time.Minute)
		appendTimedUserPrompt(t, a, sid, coldTS, "u0", "inspect build")
		for i := 0; i < 6; i++ {
			appendTimedPart(t, a, sid, coldTS, fmt.Sprintf("k%d", i), session.RoleAssistant, session.Part{
				Kind: session.PartText,
				Text: strings.Repeat("k", 400),
			})
		}
		// Older digested read result (~32 KB = 8000 tokens) that will be elided.
		appendTimedPart(t, a, sid, coldTS, "tc_old", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: "old", Name: "read", Args: json.RawMessage(`{"path":"a.txt"}`)},
		})
		oldRaw, _ := json.Marshal(strings.Repeat("r", 40_000))
		appendTimedPart(t, a, sid, coldTS, "tr_old", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "old", Content: oldRaw},
		})
		appendTimedPart(t, a, sid, coldTS, "td_old", session.RoleAssistant, session.Part{
			Kind: session.PartText,
			Text: "read old file",
		})

		// Newest bash result (exempt from elision): ~80 KB raw (20K tokens raw!), but ~2.3 KB (~600 tokens) previewed.
		appendTimedPart(t, a, sid, coldTS, "tc_bash", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: "bash_latest", Name: "bash", Args: json.RawMessage(`{"command":"go test"}`)},
		})
		bashRaw, _ := json.Marshal(makePreviewBashOutput(10_000))
		appendTimedPart(t, a, sid, coldTS, "tr_bash", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "bash_latest", Content: bashRaw},
		})

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		s := a.sessionInfo(ctx, sid)
		agent := a.agentFor(s)
		specs := a.sessionToolSpecs(sid, agent)
		if !canPreview(specs, contextToolNames(specs)) {
			t.Fatal("test setup: expected canPreview to be true for default toolset")
		}

		// Pre-elision with preview: fixed (~specs + sys) + kept + old (8000) + preview(bash_latest ~600) > 12_000.
		// Post-elision with preview: old becomes stub -> total fits comfortably under 12_000.
		// Without applying previews on postMsgs, bash_latest would count as ~20K raw tokens and trigger compaction!
		sys := strings.Repeat("s", 8_000)
		if !a.maybeCompact(ctx, s, agent, event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected elision to run")
		}
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) != 1 {
			t.Fatalf("expected 1 elision event, got %d", countEventType(after, event.TypeResultElided))
		}
		if countEventType(after, event.TypeCompaction) != 0 {
			t.Fatalf("expected previewed bash result to stay compact post-elision and skip full compaction, got %d compaction(s)", countEventType(after, event.TypeCompaction))
		}
	})

	t.Run("eliding_already_previewed_bash_result_credits_only_preview_minus_stub", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		reg := previewCapableRegistry()
		// Soft budget = 12_000 on 15_000 window.
		a, sid := postElisionApp(t, llm, 15_000, Config{CompactRatio: 0.8}, reg)
		coldTS := time.Now().Add(-10 * time.Minute)
		appendTimedUserPrompt(t, a, sid, coldTS, "u0", "inspect")
		// Kept messages + specs already > 12_000 even after eliding the ~2.3KB preview.
		for i := 0; i < 8; i++ {
			appendTimedPart(t, a, sid, coldTS, fmt.Sprintf("k%d", i), session.RoleAssistant, session.Part{
				Kind: session.PartText,
				Text: strings.Repeat("k", 6_500),
			})
		}
		// Digested bash result: 80 KB raw (20K tokens), but previewed down to ~2.3 KB (~575 tokens).
		// Eliding it only reclaims ~530 net tokens (not 20K!), so remaining context is still > 12_000.
		appendTimedPart(t, a, sid, coldTS, "tc_bash", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: "bash_old", Name: "bash", Args: json.RawMessage(`{"command":"go test"}`)},
		})
		bashRaw, _ := json.Marshal(makePreviewBashOutput(10_000))
		appendTimedPart(t, a, sid, coldTS, "tr_bash", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "bash_old", Content: bashRaw},
		})
		appendTimedPart(t, a, sid, coldTS, "td_bash", session.RoleAssistant, session.Part{
			Kind: session.PartText,
			Text: "saw test output",
		})
		latestRaw, _ := json.Marshal("ok")
		appendTimedPart(t, a, sid, coldTS, "tr_latest", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "latest", Content: latestRaw},
		})

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		s := a.sessionInfo(ctx, sid)
		agent := a.agentFor(s)
		specs := a.sessionToolSpecs(sid, agent)
		if !canPreview(specs, contextToolNames(specs)) {
			t.Fatal("test setup: expected canPreview to be true")
		}
		if !a.maybeCompact(ctx, s, agent, event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), "") {
			t.Fatal("expected maybeCompact to return true")
		}
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) != 1 {
			t.Fatalf("expected 1 elision event for previewed bash output, got %d", countEventType(after, event.TypeResultElided))
		}
		if countEventType(after, event.TypeCompaction) != 1 {
			t.Fatalf("eliding a previewed result only saves ~530 tokens, so full compaction must still run, got %d", countEventType(after, event.TypeCompaction))
		}
	})

	t.Run("buildStepRequest_uses_preview_projection_post_elision", func(t *testing.T) {
		llm := &usageLLM{text: "SUMMARY"}
		reg := previewCapableRegistry()
		a, sid := postElisionApp(t, llm, 15_000, Config{CompactRatio: 0.8}, reg)
		coldTS := time.Now().Add(-10 * time.Minute)
		appendTimedUserPrompt(t, a, sid, coldTS, "u0", "inspect build")
		for i := 0; i < 6; i++ {
			appendTimedPart(t, a, sid, coldTS, fmt.Sprintf("k%d", i), session.RoleAssistant, session.Part{
				Kind: session.PartText,
				Text: strings.Repeat("k", 400),
			})
		}
		appendTimedPart(t, a, sid, coldTS, "tc_old", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: "old", Name: "read", Args: json.RawMessage(`{"path":"a.txt"}`)},
		})
		oldRaw, _ := json.Marshal(strings.Repeat("r", 44_000))
		appendTimedPart(t, a, sid, coldTS, "tr_old", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "old", Content: oldRaw},
		})
		appendTimedPart(t, a, sid, coldTS, "td_old", session.RoleAssistant, session.Part{
			Kind: session.PartText,
			Text: "read old file",
		})
		appendTimedPart(t, a, sid, coldTS, "tc_bash", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: "bash_latest", Name: "bash", Args: json.RawMessage(`{"command":"go test"}`)},
		})
		bashRaw, _ := json.Marshal(makePreviewBashOutput(10_000))
		appendTimedPart(t, a, sid, coldTS, "tr_bash", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: "bash_latest", Content: bashRaw},
		})

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		s := a.sessionInfo(ctx, sid)
		tc := turnCtx{s: s, agent: a.agentFor(s), actor: event.Actor{Kind: event.ActorAgent, ID: "default"}, runStart: time.Now(), guard: newRunGuard(nil)}
		req, _ := a.buildStepRequest(ctx, tc, evs, 1, 0)
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) != 1 {
			t.Fatalf("expected 1 elision event via buildStepRequest, got %d", countEventType(after, event.TypeResultElided))
		}
		if countEventType(after, event.TypeCompaction) != 0 {
			t.Fatalf("expected buildStepRequest to skip full compaction when previewed bash fits post-elision, got %d", countEventType(after, event.TypeCompaction))
		}
		// Verify the assembled request carries both the elision stub and the bash preview.
		var sawStub, sawPreview bool
		for _, m := range req.Messages {
			for _, part := range m.Parts {
				if part.ToolResult == nil {
					continue
				}
				content := string(part.ToolResult.Content)
				if part.ToolResult.CallID == "old" && strings.Contains(content, "tool result elided") {
					sawStub = true
				}
				if part.ToolResult.CallID == "bash_latest" && strings.Contains(content, "[Preview ") {
					sawPreview = true
				}
			}
		}
		if !sawStub || !sawPreview {
			t.Fatalf("expected request to keep both stub (%v) and preview (%v)", sawStub, sawPreview)
		}
	})
}

func TestMaybeCompactPostElisionCalibrationScaleAndFixedCost(t *testing.T) {
	t.Run("scale_and_fixed_cost_push_post_elision_over_hard_budget", func(t *testing.T) {
		// Soft = 120K, Hard = 240K, scale = 2.0.
		// Pre-elision unscaled: fixed(10K) + kept(120K) + elidable(40K) = 170K -> scaled 340K.
		// Post-elision unscaled: fixed(10K) + kept(120K) = 130K -> scaled 260K (>240K hard).
		// Without scale or fixed cost, 130K (or 120K*2=240K) would defer; with both, must compact.
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		hotTS := time.Now().Add(-1 * time.Minute)
		seedPollingHistory(t, a, sid, hotTS, 120_000, 40_000)
		sys := strings.Repeat("s", 40_000)            // 10K unscaled fixed -> 20K scaled
		a.observeEstimateScale(sid, 340_000, 170_000) // scale = 2.0
		a.setPromptTokens(sid, 340_000)

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to return true")
		}
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) == 0 {
			t.Fatal("expected elision before full compaction")
		}
		if countEventType(after, event.TypeCompaction) != 1 {
			t.Fatalf("expected scaled post-elision (260K > 240K) to trigger full compaction, got %d", countEventType(after, event.TypeCompaction))
		}
	})

	t.Run("scale_preserved_and_stale_usage_cleared_defers_when_within_hard_budget", func(t *testing.T) {
		// Soft = 120K, Hard = 240K, scale = 2.0.
		// Pre-elision unscaled: fixed(10K) + kept(85K) + elidable(60K) = 155K -> scaled 310K.
		// Post-elision unscaled: fixed(10K) + kept(85K) = 95K -> scaled 190K (<=240K hard).
		// Stale provider prompt_tokens = 310K must not mask the reduction.
		llm := &usageLLM{text: "SUMMARY"}
		a, sid := postElisionApp(t, llm, 1_000_000, Config{CompactRatio: 0.8, CompactMaxTokens: 120_000}, nil)
		hotTS := time.Now().Add(-1 * time.Minute)
		seedPollingHistory(t, a, sid, hotTS, 85_000, 60_000)
		sys := strings.Repeat("s", 40_000)            // 10K unscaled fixed
		a.observeEstimateScale(sid, 310_000, 155_000) // scale = 2.0
		a.setPromptTokens(sid, 310_000)

		ctx := context.Background()
		evs, _ := a.store.Read(ctx, sid, 0)
		s := a.sessionInfo(ctx, sid)
		if !a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{Kind: event.ActorSystem, ID: "compact"}, evs, reconstruct(evs), sys) {
			t.Fatal("expected maybeCompact to report elision")
		}
		after, _ := a.store.Read(ctx, sid, 0)
		if countEventType(after, event.TypeResultElided) == 0 {
			t.Fatal("expected elision events")
		}
		if countEventType(after, event.TypeCompaction) != 0 {
			t.Fatalf("expected hot-cache deferral at 190K <= 240K, got %d compaction(s)", countEventType(after, event.TypeCompaction))
		}
		if a.realPromptTokens(sid) != 0 {
			t.Fatalf("expected stale prompt_tokens cleared, got %d", a.realPromptTokens(sid))
		}
	})
}
