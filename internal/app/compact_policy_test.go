package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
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
)

// Table-driven verification of budget planning across 128K, 200K, 400K, and 1M models:
// defaults, explicit compact_max_tokens, negative cap disable, custom compact_ratio,
// explicit max_output_tokens, and provider input limits.
func TestCompactBudgetPlanMatrix(t *testing.T) {
	const (
		w128K = 128_000
		w200K = 200_000
		w400K = 400_000
		w1M   = 1_048_576
	)

	cases := []struct {
		name               string
		modelID            string
		modelWindow        int
		modelMaxOutput     int
		cfg                Config
		providerInputLimit int
		wantEffective      int
		wantReserve        int
		wantUsable         int
		wantSoft           int
		wantHard           int
		wantHotHard        int
		wantSoftBasis      string
		wantHardBasis      string
	}{
		{
			name:           "128K default proportional preserves output reserve and safety margin",
			modelID:        "m-128k",
			modelWindow:    w128K,
			modelMaxOutput: 16_384,
			wantEffective:  w128K,
			wantReserve:    16_384,
			wantUsable:     111_616,
			wantSoft:       66_969,
			wantHard:       89_292,
			wantHotHard:    89_292,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "200K default proportional",
			modelID:        "m-200k",
			modelWindow:    w200K,
			modelMaxOutput: 32_000,
			wantEffective:  w200K,
			wantReserve:    32_000,
			wantUsable:     168_000,
			wantSoft:       100_800,
			wantHard:       134_400,
			wantHotHard:    134_400,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "400K default proportional",
			modelID:        "m-400k",
			modelWindow:    w400K,
			modelMaxOutput: 32_768,
			wantEffective:  w400K,
			wantReserve:    32_768,
			wantUsable:     367_232,
			wantSoft:       220_339,
			wantHard:       293_785,
			wantHotHard:    293_785,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "1M default proportional targets ~56% soft and 75% hard with 65K output reserve",
			modelID:        "gemini-2.5-pro",
			modelWindow:    w1M,
			modelMaxOutput: 65_536,
			wantEffective:  w1M,
			wantReserve:    65_536,
			wantUsable:     983_040,
			wantSoft:       589_824,
			wantHard:       786_432,
			wantHotHard:    786_432,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "1M synthetic probed w/4 output is capped at 65536 reserve",
			modelID:        "probed-1m",
			modelWindow:    w1M,
			modelMaxOutput: w1M / 4,
			wantEffective:  w1M,
			wantReserve:    65_536,
			wantUsable:     983_040,
			wantSoft:       589_824,
			wantHard:       786_432,
			wantHotHard:    786_432,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "1M explicit compact_max_tokens=120000 honored with 2x hot deferral",
			modelID:        "gemini-2.5-pro",
			modelWindow:    w1M,
			modelMaxOutput: 65_536,
			cfg:            Config{CompactMaxTokens: 120_000},
			wantEffective:  w1M,
			wantReserve:    65_536,
			wantUsable:     983_040,
			wantSoft:       120_000,
			wantHard:       120_000,
			wantHotHard:    240_000,
			wantSoftBasis:  "explicit_compact_max_tokens",
			wantHardBasis:  "explicit_compact_max_tokens",
		},
		{
			name:           "1M explicit compact_max_tokens=700000 caps hard while keeping proportional soft",
			modelID:        "gemini-2.5-pro",
			modelWindow:    w1M,
			modelMaxOutput: 65_536,
			cfg:            Config{CompactMaxTokens: 700_000},
			wantEffective:  w1M,
			wantReserve:    65_536,
			wantUsable:     983_040,
			wantSoft:       589_824,
			wantHard:       700_000,
			wantHotHard:    700_000,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "explicit_compact_max_tokens",
		},
		{
			name:           "128K explicit compact_max_tokens=120000 never exceeds safe proportional window",
			modelID:        "m-128k",
			modelWindow:    w128K,
			modelMaxOutput: 16_384,
			cfg:            Config{CompactMaxTokens: 120_000},
			wantEffective:  w128K,
			wantReserve:    16_384,
			wantUsable:     111_616,
			wantSoft:       66_969,
			wantHard:       89_292,
			wantHotHard:    89_292,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:           "1M negative compact_max_tokens explicitly disables absolute cap",
			modelID:        "gemini-2.5-pro",
			modelWindow:    w1M,
			modelMaxOutput: 65_536,
			cfg:            Config{CompactMaxTokens: -1},
			wantEffective:  w1M,
			wantReserve:    65_536,
			wantUsable:     983_040,
			wantSoft:       589_824,
			wantHard:       786_432,
			wantHotHard:    786_432,
			wantSoftBasis:  "proportional_soft_cap_disabled",
			wantHardBasis:  "proportional_ratio_cap_disabled",
		},
		{
			name:           "400K custom compact_ratio=0.7 shifts both soft and hard",
			modelID:        "m-400k",
			modelWindow:    w400K,
			modelMaxOutput: 32_768,
			cfg:            Config{CompactRatio: 0.7},
			wantEffective:  w400K,
			wantReserve:    32_768,
			wantUsable:     367_232,
			wantSoft:       192_796,
			wantHard:       257_062,
			wantHotHard:    257_062,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
		{
			name:               "1M constrained by 200K provider input limit clamps effective window",
			modelID:            "gemini-2.5-pro",
			modelWindow:        w1M,
			modelMaxOutput:     65_536,
			providerInputLimit: w200K,
			wantEffective:      w200K,
			wantReserve:        50_000,
			wantUsable:         150_000,
			wantSoft:           90_000,
			wantHard:           120_000,
			wantHotHard:        120_000,
			wantSoftBasis:      "provider_input_limit_soft",
			wantHardBasis:      "provider_input_limit_ratio",
		},
		{
			name:           "200K explicit max_output_tokens=40000 overrides model default output reserve",
			modelID:        "m-200k",
			modelWindow:    w200K,
			modelMaxOutput: 16_000,
			cfg:            Config{MaxOutputTokens: 40_000},
			wantEffective:  w200K,
			wantReserve:    40_000,
			wantUsable:     160_000,
			wantSoft:       96_000,
			wantHard:       128_000,
			wantHotHard:    128_000,
			wantSoftBasis:  "proportional_soft",
			wantHardBasis:  "proportional_ratio",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := model.NewRegistry()
			reg.Register(model.Info{ID: tc.modelID, ContextWindow: tc.modelWindow, MaxOutput: tc.modelMaxOutput, Tools: true})
			cfg := tc.cfg
			cfg.Models = reg
			if tc.providerInputLimit > 0 {
				limit := tc.providerInputLimit
				cfg.ProviderInputLimit = func(string) (int, bool) { return limit, true }
			}
			a := &App{cfg: cfg.withDefaults()}
			got := a.compactBudgetPlan(tc.modelID)
			if got.EffectiveWindow != tc.wantEffective {
				t.Errorf("EffectiveWindow = %d, want %d", got.EffectiveWindow, tc.wantEffective)
			}
			if got.OutputReserve != tc.wantReserve {
				t.Errorf("OutputReserve = %d, want %d", got.OutputReserve, tc.wantReserve)
			}
			if got.UsableInput != tc.wantUsable {
				t.Errorf("UsableInput = %d, want %d", got.UsableInput, tc.wantUsable)
			}
			if got.SoftBudget != tc.wantSoft {
				t.Errorf("SoftBudget = %d, want %d", got.SoftBudget, tc.wantSoft)
			}
			if got.HardBudget != tc.wantHard {
				t.Errorf("HardBudget = %d, want %d", got.HardBudget, tc.wantHard)
			}
			if got.HotHardBudget != tc.wantHotHard {
				t.Errorf("HotHardBudget = %d, want %d", got.HotHardBudget, tc.wantHotHard)
			}
			if got.SoftCapBasis != tc.wantSoftBasis {
				t.Errorf("SoftCapBasis = %q, want %q", got.SoftCapBasis, tc.wantSoftBasis)
			}
			if got.HardCapBasis != tc.wantHardBasis {
				t.Errorf("HardCapBasis = %q, want %q", got.HardCapBasis, tc.wantHardBasis)
			}
		})
	}
}

// Table-driven trigger verification across 128K, 200K, 400K, and 1M models with hot/cold cache,
// explicit cap, and provider input limits. Also verifies sanitized decision logging.
func TestMaybeCompactDecisionMatrix(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name               string
		window             int
		maxOutput          int
		compactMaxTokens   int
		providerInputLimit int
		msgTokens          int
		sysTokens          int
		cacheHot           bool
		withElidableTools  bool
		wantElided         bool
		wantFolded         bool
		wantAction         string
		wantReason         string
	}{
		{
			name:       "1M default cold at 340K does neither elide nor fold",
			window:     1_048_576,
			maxOutput:  65_536,
			msgTokens:  330_000,
			sysTokens:  10_000,
			cacheHot:   false,
			wantElided: false,
			wantFolded: false,
		},
		{
			name:              "1M default cold at 640K elides without full fold",
			window:            1_048_576,
			maxOutput:         65_536,
			msgTokens:         630_000,
			sysTokens:         10_000,
			cacheHot:          false,
			withElidableTools: true,
			wantElided:        true,
			wantFolded:        false,
			wantAction:        "elide_only",
			wantReason:        "none",
		},
		{
			name:       "1M default cold at 640K with no elidable tools defers full fold below hard",
			window:     1_048_576,
			maxOutput:  65_536,
			msgTokens:  630_000,
			sysTokens:  10_000,
			cacheHot:   false,
			wantElided: false,
			wantFolded: false,
			wantAction: "defer_below_hard",
			wantReason: "none",
		},
		{
			name:       "1M default hot at 800K folds near effective limit leaving output space",
			window:     1_048_576,
			maxOutput:  65_536,
			msgTokens:  790_000,
			sysTokens:  10_000,
			cacheHot:   true,
			wantElided: false,
			wantFolded: true,
			wantAction: "full_compact",
			wantReason: "exceeded_hard_budget",
		},
		{
			name:             "1M explicit 120K cap hot at 180K defers full fold",
			window:           1_048_576,
			maxOutput:        65_536,
			compactMaxTokens: 120_000,
			msgTokens:        175_000,
			sysTokens:        5_000,
			cacheHot:         true,
			wantElided:       false,
			wantFolded:       false,
			wantAction:       "defer_hot_cache",
			wantReason:       "none",
		},
		{
			name:             "1M explicit 120K cap cold at 180K honors explicit cap and folds",
			window:           1_048_576,
			maxOutput:        65_536,
			compactMaxTokens: 120_000,
			msgTokens:        175_000,
			sysTokens:        5_000,
			cacheHot:         false,
			wantElided:       false,
			wantFolded:       true,
			wantAction:       "full_compact",
			wantReason:       "exceeded_explicit_cap_cold_cache",
		},
		{
			name:             "1M explicit 120K cap hot at 250K exceeds 2x hot ceiling and folds",
			window:           1_048_576,
			maxOutput:        65_536,
			compactMaxTokens: 120_000,
			msgTokens:        245_000,
			sysTokens:        5_000,
			cacheHot:         true,
			wantElided:       false,
			wantFolded:       true,
			wantAction:       "full_compact",
			wantReason:       "exceeded_hot_hard_budget",
		},
		{
			name:               "1M with 200K provider input limit folds at 135K",
			window:             1_048_576,
			maxOutput:          65_536,
			providerInputLimit: 200_000,
			msgTokens:          130_000,
			sysTokens:          5_000,
			cacheHot:           true,
			wantElided:         false,
			wantFolded:         true,
			wantAction:         "full_compact",
			wantReason:         "exceeded_hard_budget",
		},
		{
			name:       "400K default cold at 240K defers below 293K hard budget",
			window:     400_000,
			maxOutput:  32_768,
			msgTokens:  235_000,
			sysTokens:  5_000,
			cacheHot:   false,
			wantElided: false,
			wantFolded: false,
			wantAction: "defer_below_hard",
			wantReason: "none",
		},
		{
			name:       "200K default hot at 145K folds leaving 32K output reserve",
			window:     200_000,
			maxOutput:  32_000,
			msgTokens:  140_000,
			sysTokens:  5_000,
			cacheHot:   true,
			wantElided: false,
			wantFolded: true,
			wantAction: "full_compact",
			wantReason: "exceeded_hard_budget",
		},
		{
			name:       "128K default cold at 75K defers below 89K hard budget",
			window:     128_000,
			maxOutput:  16_384,
			msgTokens:  71_000,
			sysTokens:  4_000,
			cacheHot:   false,
			wantElided: false,
			wantFolded: false,
			wantAction: "defer_below_hard",
			wantReason: "none",
		},
		{
			name:       "128K default cold at 95K folds preserving 16K output reserve",
			window:     128_000,
			maxOutput:  16_384,
			msgTokens:  91_000,
			sysTokens:  4_000,
			cacheHot:   false,
			wantElided: false,
			wantFolded: true,
			wantAction: "full_compact",
			wantReason: "exceeded_hard_budget",
		},
	}

	const secretRawMarker = "TOP_SECRET_RAW_PAYLOAD_DO_NOT_LOG_98765"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := model.NewRegistry()
			reg.Register(model.Info{ID: "test-model", ContextWindow: tc.window, MaxOutput: tc.maxOutput, Tools: true})
			store, err := jsonl.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var decisions []CompactDecision
			cfg := Config{
				Permission:       "allow",
				Models:           reg,
				CompactMaxTokens: tc.compactMaxTokens,
				OnCompactDecision: func(d CompactDecision) {
					decisions = append(decisions, d)
				},
			}
			if tc.providerInputLimit > 0 {
				limit := tc.providerInputLimit
				cfg.ProviderInputLimit = func(string) (int, bool) { return limit, true }
			}
			a := New(store, &usageLLM{text: "summary brief"}, builtin.NewRegistry(), bus.New(), nil, cfg)
			ctx := context.Background()
			sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir(), Model: session.ModelRef{Model: "test-model"}})
			if err != nil {
				t.Fatal(err)
			}

			// Populate 10 turns carrying tc.msgTokens total (~4 bytes/token).
			perMsgBytes := (tc.msgTokens * 4) / 10
			if tc.withElidableTools {
				for i := 0; i < 8; i++ {
					callID := fmt.Sprintf("call-%d", i)
					rawRes, _ := json.Marshal(secretRawMarker + strings.Repeat("r", perMsgBytes))
					tr, err := json.Marshal(event.PartAppendedData{
						MessageID: fmt.Sprintf("tr-%d", i),
						Role:      session.RoleTool,
						Part: session.Part{
							Kind: session.PartToolResult,
							ToolResult: &session.ToolResult{
								CallID:  callID,
								Content: rawRes,
							},
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, tr)
					dig, _ := json.Marshal(event.PartAppendedData{
						MessageID: fmt.Sprintf("asst-%d", i),
						Role:      session.RoleAssistant,
						Part:      session.Part{Kind: session.PartText, Text: "digested " + callID},
					})
					_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, dig)
				}
				// Add two trailing non-elidable messages.
				for i := 8; i < 10; i++ {
					d, _ := json.Marshal(event.PartAppendedData{
						MessageID: fmt.Sprintf("m-%d", i),
						Role:      session.RoleAssistant,
						Part:      session.Part{Kind: session.PartText, Text: secretRawMarker + strings.Repeat("x", perMsgBytes)},
					})
					_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, d)
				}
			} else {
				for i := 0; i < 10; i++ {
					d, _ := json.Marshal(event.PartAppendedData{
						MessageID: fmt.Sprintf("m-%d", i),
						Role:      session.RoleAssistant,
						Part:      session.Part{Kind: session.PartText, Text: secretRawMarker + strings.Repeat("x", perMsgBytes)},
					})
					_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, d)
				}
			}

			evs, _ := store.Read(ctx, sid, 0)
			// Stamp timestamps for hot/cold cache simulation.
			ts := now.Add(-10 * time.Minute)
			if tc.cacheHot {
				ts = now.Add(-1 * time.Minute)
			}
			for i := range evs {
				evs[i].TS = ts
			}
			msgs := reconstruct(evs)
			sys := secretRawMarker + strings.Repeat("s", tc.sysTokens*4)
			s := a.sessionInfo(ctx, sid)

			a.maybeCompact(ctx, s, a.agentFor(s), event.Actor{}, evs, msgs, sys)

			afterEvs, _ := store.Read(ctx, sid, 0)
			elidedCount, foldCount := 0, 0
			for _, e := range afterEvs {
				switch e.Type {
				case event.TypeResultElided:
					elidedCount++
				case event.TypeCompaction:
					foldCount++
				}
			}
			if (elidedCount > 0) != tc.wantElided {
				t.Errorf("elidedCount = %d, wantElided = %t", elidedCount, tc.wantElided)
			}
			if (foldCount > 0) != tc.wantFolded {
				t.Errorf("foldCount = %d, wantFolded = %t", foldCount, tc.wantFolded)
			}
			if tc.wantAction == "" {
				if len(decisions) != 0 {
					t.Fatalf("unexpected decision recorded below soft budget: %+v", decisions)
				}
				return
			}
			if len(decisions) != 1 {
				t.Fatalf("recorded %d decisions, want 1", len(decisions))
			}
			d := decisions[0]
			if d.Action != tc.wantAction {
				t.Errorf("Action = %q, want %q", d.Action, tc.wantAction)
			}
			if d.FullCompactReason != tc.wantReason {
				t.Errorf("FullCompactReason = %q, want %q", d.FullCompactReason, tc.wantReason)
			}
			line := d.LogLine()
			for _, key := range []string{"effective_window=", "soft_budget=", "soft_basis=", "hard_budget=", "hard_basis=", "tokens_after_elide=", "full_compact_reason="} {
				if !strings.Contains(line, key) {
					t.Errorf("decision log line missing %q: %s", key, line)
				}
			}
			if strings.Contains(line, secretRawMarker) {
				t.Errorf("decision log leaked raw conversation content: %s", line)
			}
		})
	}
}

// Verifies that system prompt + tool schema tokens are NOT subtracted twice when deciding
// whether total input exceeds the usable input budget.
func TestCompactBudgetDoesNotDoubleSubtractSystemAndTools(t *testing.T) {
	reg := model.NewRegistry()
	// 1M model: effective=1,048,576, reserve=65,536, usable=983,040, hard=786,432.
	reg.Register(model.Info{ID: "gemini-2.5-pro", ContextWindow: 1_048_576, MaxOutput: 65_536, Tools: true})
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := New(store, &usageLLM{text: "brief"}, builtin.Default(), bus.New(), nil, Config{Permission: "allow", Models: reg})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir(), Model: session.ModelRef{Model: "gemini-2.5-pro"}})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	agent := a.agentFor(s)
	sys := strings.Repeat("s", 80_000) // 20,000 tokens
	toolToks := toolSpecTokens(a.sessionToolSpecs(sid, agent))
	fixed := estimateTokens(sys, nil) + toolToks // ~25K-30K tokens

	// Place messages at HardBudget - fixed - 10_000 (total ~776K <= 786,432).
	// If fixed were subtracted twice, messages would exceed HardBudget - 2*fixed (~726K) and falsely fold.
	plan := a.compactBudgetPlan("gemini-2.5-pro")
	targetMsgTokens := plan.HardBudget - fixed - 10_000
	for i := 0; i < 10; i++ {
		d, _ := json.Marshal(event.PartAppendedData{
			MessageID: fmt.Sprintf("m-%d", i),
			Role:      session.RoleAssistant,
			Part:      session.Part{Kind: session.PartText, Text: strings.Repeat("x", (targetMsgTokens*4)/10)},
		})
		_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, d)
	}
	evs, _ := store.Read(ctx, sid, 0)
	a.maybeCompact(ctx, s, agent, event.Actor{}, evs, reconstruct(evs), sys)
	afterEvs, _ := store.Read(ctx, sid, 0)
	for _, e := range afterEvs {
		if e.Type == event.TypeCompaction {
			t.Fatalf("folded prematurely at total=%d (fixed=%d, msgs=%d) <= hard=%d; fixed was double-subtracted", fixed+targetMsgTokens, fixed, targetMsgTokens, plan.HardBudget)
		}
	}

	// Now push total 15,000 tokens over HardBudget -> must fold.
	d, _ := json.Marshal(event.PartAppendedData{
		MessageID: "m-over",
		Role:      session.RoleAssistant,
		Part:      session.Part{Kind: session.PartText, Text: strings.Repeat("y", 25_000*4)},
	})
	_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, d)
	evs, _ = store.Read(ctx, sid, 0)
	if !a.maybeCompact(ctx, s, agent, event.Actor{}, evs, reconstruct(evs), sys) {
		t.Fatal("expected full compaction once total input exceeded HardBudget")
	}
	afterEvs, _ = store.Read(ctx, sid, 0)
	foundFold := false
	for _, e := range afterEvs {
		if e.Type == event.TypeCompaction {
			foundFold = true
		}
	}
	if !foundFold {
		t.Fatal("no compaction event recorded after exceeding HardBudget")
	}
}

// Replays the identical long-running 1M-window coding session under the legacy 120K fixed cap
// vs the new window-proportional policy, comparing:
//   - measured: full compaction count, elision count, preserved verbatim messages, retained early milestones
//   - estimated: prefix KV cache rebuild tokens triggered by head-rewriting full folds.
func TestLongSessionReplayLegacyVsProportionalPolicy(t *testing.T) {
	prevLogOut := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(prevLogOut)

	type replayStats struct {
		fullCompactions         int
		elisions                int
		finalVerbatimMessages   int
		earlyMilestonesRetained int
		allMilestonesRetained   int
		estimatedCacheRebuild   int
		maxTokensObserved       int
		minSessionHeadroom      int
		minHeadroomAtFold       int
		hasFoldHeadroom         bool
	}

	const (
		window1M   = 1_048_576
		maxOut     = 65_536
		totalTurns = 24
	)

	runReplay := func(t *testing.T, compactMaxTokens int) replayStats {
		t.Helper()
		reg := model.NewRegistry()
		reg.Register(model.Info{ID: "gemini-2.5-pro", ContextWindow: window1M, MaxOutput: maxOut, Tools: true})
		store, err := jsonl.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var stats replayStats
		cfg := Config{
			Permission:       "allow",
			Models:           reg,
			CompactMaxTokens: compactMaxTokens,
			OnCompactDecision: func(d CompactDecision) {
				if d.Action == "full_compact" {
					headroom := window1M - d.TokensAfterElide
					if !stats.hasFoldHeadroom || headroom < stats.minHeadroomAtFold {
						stats.minHeadroomAtFold = headroom
						stats.hasFoldHeadroom = true
					}
				}
			},
		}
		a := New(store, &usageLLM{text: "## Summary\nEarlier steps folded."}, builtin.NewRegistry(), bus.New(), nil, cfg)
		ctx := context.Background()
		sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir(), Model: session.ModelRef{Model: "gemini-2.5-pro"}})
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessionInfo(ctx, sid)
		agent := a.agentFor(s)
		sys := strings.Repeat("s", 12_000*4) // 12K system prompt
		baseTime := time.Now().Add(-2 * time.Hour)

		// Each turn adds ~35K tokens: ~20K tool output + ~15K assistant analysis/code (with milestone IDs).
		// Every 4th turn has a >5m operator pause (cold KV cache).
		// Total raw accumulation across 24 turns ≈ 852K tokens (> 786K hard limit so proportional folds once near limit).
		for turn := 1; turn <= totalTurns; turn++ {
			callID := fmt.Sprintf("tool-%02d", turn)
			milestone := fmt.Sprintf("MILESTONE_SPEC_%02d", turn)
			rawRes, _ := json.Marshal(fmt.Sprintf("output %s ", milestone) + strings.Repeat("o", 20_000*4))
			tr, err := json.Marshal(event.PartAppendedData{
				MessageID: fmt.Sprintf("tr-%02d", turn),
				Role:      session.RoleTool,
				Part: session.Part{
					Kind: session.PartToolResult,
					ToolResult: &session.ToolResult{
						CallID:  callID,
						Content: rawRes,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, tr)
			asst, _ := json.Marshal(event.PartAppendedData{
				MessageID: fmt.Sprintf("asst-%02d", turn),
				Role:      session.RoleAssistant,
				Part:      session.Part{Kind: session.PartText, Text: fmt.Sprintf("Implemented %s: ", milestone) + strings.Repeat("a", 15_000*4)},
			})
			_ = a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, asst)

			evs, _ := store.Read(ctx, sid, 0)
			// Simulate hot cache normally, cold cache (>6m gap) every 4th turn.
			prevTS := time.Now().Add(-1 * time.Minute)
			if turn%4 == 0 {
				prevTS = baseTime
			}
			for i := range evs {
				evs[i].TS = prevTS
			}
			msgs := reconstruct(evs)
			curToks := estimateTokens(sys, msgs)
			if curToks > stats.maxTokensObserved {
				stats.maxTokensObserved = curToks
			}

			foldsBefore := 0
			for _, e := range evs {
				if e.Type == event.TypeCompaction {
					foldsBefore++
				}
			}
			a.maybeCompact(ctx, s, agent, event.Actor{}, evs, msgs, sys)

			afterEvs, _ := store.Read(ctx, sid, 0)
			foldsAfter := 0
			for _, e := range afterEvs {
				if e.Type == event.TypeCompaction {
					foldsAfter++
				}
			}
			if foldsAfter > foldsBefore {
				// Head rewrite invalidates entire prefix cache; estimate rebuild tokens as post-fold request tokens.
				stats.estimatedCacheRebuild += estimateTokens(sys, reconstruct(afterEvs))
			}
		}

		finalEvs, _ := store.Read(ctx, sid, 0)
		for _, e := range finalEvs {
			switch e.Type {
			case event.TypeCompaction:
				stats.fullCompactions++
			case event.TypeResultElided:
				stats.elisions++
			}
		}
		finalMsgs := reconstruct(finalEvs)
		stats.finalVerbatimMessages = len(finalMsgs)
		var joined strings.Builder
		for _, m := range finalMsgs {
			for _, p := range m.Parts {
				joined.WriteString(p.Text)
			}
		}
		fullText := joined.String()
		for turn := 1; turn <= totalTurns; turn++ {
			if strings.Contains(fullText, fmt.Sprintf("MILESTONE_SPEC_%02d", turn)) {
				stats.allMilestonesRetained++
				if turn <= 12 {
					stats.earlyMilestonesRetained++
				}
			}
		}
		stats.minSessionHeadroom = window1M - stats.maxTokensObserved
		return stats
	}

	formatFoldHeadroom := func(s replayStats) string {
		if !s.hasFoldHeadroom {
			return "N/A (0 folds)"
		}
		return fmt.Sprintf("%d", s.minHeadroomAtFold)
	}

	legacy := runReplay(t, 120_000)
	proportional := runReplay(t, 0)

	t.Logf("replay comparison (24 turns on 1M window, cold cache every 4th turn):")
	t.Logf("  legacy (120K cap)   [measured] full_folds=%d elisions=%d final_msgs=%d early_milestones=%d/12 all_milestones=%d/%d long_task_complete=%t | [estimated] cache_rebuild_tokens=%d peak_tokens=%d min_session_headroom=%d min_fold_headroom=%s",
		legacy.fullCompactions, legacy.elisions, legacy.finalVerbatimMessages, legacy.earlyMilestonesRetained,
		legacy.allMilestonesRetained, totalTurns, legacy.allMilestonesRetained == totalTurns,
		legacy.estimatedCacheRebuild, legacy.maxTokensObserved, legacy.minSessionHeadroom, formatFoldHeadroom(legacy))
	t.Logf("  proportional (auto) [measured] full_folds=%d elisions=%d final_msgs=%d early_milestones=%d/12 all_milestones=%d/%d long_task_complete=%t | [estimated] cache_rebuild_tokens=%d peak_tokens=%d min_session_headroom=%d min_fold_headroom=%s",
		proportional.fullCompactions, proportional.elisions, proportional.finalVerbatimMessages, proportional.earlyMilestonesRetained,
		proportional.allMilestonesRetained, totalTurns, proportional.allMilestonesRetained == totalTurns,
		proportional.estimatedCacheRebuild, proportional.maxTokensObserved, proportional.minSessionHeadroom, formatFoldHeadroom(proportional))

	if proportional.fullCompactions >= legacy.fullCompactions {
		t.Errorf("expected fewer full compactions with proportional policy: proportional=%d legacy=%d", proportional.fullCompactions, legacy.fullCompactions)
	}
	if proportional.finalVerbatimMessages <= legacy.finalVerbatimMessages {
		t.Errorf("expected more preserved verbatim history: proportional=%d legacy=%d", proportional.finalVerbatimMessages, legacy.finalVerbatimMessages)
	}
	if proportional.earlyMilestonesRetained <= legacy.earlyMilestonesRetained {
		t.Errorf("expected better long-horizon milestone retention: proportional=%d legacy=%d", proportional.earlyMilestonesRetained, legacy.earlyMilestonesRetained)
	}
	if proportional.allMilestonesRetained != totalTurns {
		t.Errorf("expected complete retention of all %d long-task milestones under proportional policy, got %d", totalTurns, proportional.allMilestonesRetained)
	}
	if proportional.minSessionHeadroom < maxOut {
		t.Errorf("proportional session left insufficient output headroom: %d < %d", proportional.minSessionHeadroom, maxOut)
	}
	if proportional.estimatedCacheRebuild >= legacy.estimatedCacheRebuild {
		t.Errorf("expected lower estimated cache rebuild cost: proportional=%d legacy=%d", proportional.estimatedCacheRebuild, legacy.estimatedCacheRebuild)
	}
	if proportional.hasFoldHeadroom && proportional.minHeadroomAtFold < maxOut {
		t.Errorf("proportional fold left insufficient output headroom: %d < %d", proportional.minHeadroomAtFold, maxOut)
	}
}

// Explicitly verifies the issue's 1M default scenario: reaching 240K~340K never triggers
// full compaction (hot or cold), and approaching the effective limit folds while leaving
// the reserved output space intact.
func TestOneMillionDefaultDoesNotFoldAt240KTo340KAndFoldsNearEffectiveLimit(t *testing.T) {
	const (
		w1M    = 1_048_576
		maxOut = 65_536
	)
	reg := model.NewRegistry()
	reg.Register(model.Info{ID: "gemini-2.5-pro", ContextWindow: w1M, MaxOutput: maxOut, Tools: true})
	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var lastDecision CompactDecision
	haveDecision := false
	a := New(store, &usageLLM{text: "## Brief\nPreserved key decisions."}, builtin.NewRegistry(), bus.New(), nil, Config{
		Permission: "allow",
		Models:     reg,
		OnCompactDecision: func(d CompactDecision) {
			lastDecision = d
			haveDecision = true
		},
	})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir(), Model: session.ModelRef{Model: "gemini-2.5-pro"}})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	agent := a.agentFor(s)
	sys := strings.Repeat("s", 10_000*4)

	appendTurn := func(idx, tokens int) {
		d, _ := json.Marshal(event.PartAppendedData{
			MessageID: fmt.Sprintf("turn-%d", idx),
			Role:      session.RoleAssistant,
			Part:      session.Part{Kind: session.PartText, Text: strings.Repeat("a", tokens*4)},
		})
		if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{}, d); err != nil {
			t.Fatal(err)
		}
	}
	countFolds := func() int {
		evs, _ := store.Read(ctx, sid, 0)
		n := 0
		for _, e := range evs {
			if e.Type == event.TypeCompaction {
				n++
			}
		}
		return n
	}

	// Grow through 240K, 300K, 340K (cold cache).
	for i := 1; i <= 11; i++ {
		appendTurn(i, 30_000)
		evs, _ := store.Read(ctx, sid, 0)
		cold := time.Now().Add(-15 * time.Minute)
		for j := range evs {
			evs[j].TS = cold
		}
		a.maybeCompact(ctx, s, agent, event.Actor{}, evs, reconstruct(evs), sys)
		if folds := countFolds(); folds != 0 {
			t.Fatalf("turn %d (~%dK tokens): unexpected full fold (%d) in 240K~340K range", i, 10+i*30, folds)
		}
	}

	// Continue growing near the effective limit (~800K > HardBudget 786,432, leaving >240K / >=65K output).
	for i := 12; i <= 27; i++ {
		appendTurn(i, 30_000)
		evs, _ := store.Read(ctx, sid, 0)
		hot := time.Now().Add(-1 * time.Minute)
		for j := range evs {
			evs[j].TS = hot
		}
		a.maybeCompact(ctx, s, agent, event.Actor{}, evs, reconstruct(evs), sys)
		if countFolds() > 0 {
			break
		}
	}
	if countFolds() != 1 {
		t.Fatalf("expected 1 full fold near effective limit, got %d", countFolds())
	}
	if !haveDecision || lastDecision.Action != "full_compact" {
		t.Fatalf("expected full_compact decision, got %+v", lastDecision)
	}
	if headroom := w1M - lastDecision.TokensAfterElide; headroom < maxOut {
		t.Fatalf("folded too late: remaining headroom %d < output reserve %d", headroom, maxOut)
	}
}
