package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// keepRecentEvents is the number of trailing fact events preserved verbatim when
// auto-compacting; older context is summarized.
const keepRecentEvents = 6

const kvCacheHotTTL = 5 * time.Minute

const (
	// softBudgetFactor places the soft tool-result elision threshold at 75% of the
	// full-compaction ratio (0.60 of usable input when CompactRatio is 0.80), so
	// cheap tail cleanup runs around 50–60% of the window while full summarization
	// waits until ~75–80%.
	softBudgetFactor = 0.75
	// maxAutoOutputReserve caps output space automatically derived from model metadata
	// so synthetic probe defaults (e.g. window/4 on a 1M window) do not shrink usable
	// input by hundreds of thousands of tokens. Covers 64K-output models like Gemini 2.5 Pro
	// and Claude Sonnet 4.6.
	maxAutoOutputReserve = 65536
	// maxAutoOutputShare prevents automatic output reservation from consuming more than
	// 25% of the effective window on compact or provider-capped windows.
	maxAutoOutputShare = 4
)

// CompactBudgetPlan records the derived soft/hard auto-compaction thresholds and
// the basis for each limit. All budgets describe TOTAL input tokens (system prompt +
// tool schemas + conversation messages) after reserving output space.
type CompactBudgetPlan struct {
	ModelWindow        int
	ProviderInputLimit int
	EffectiveWindow    int
	OutputReserve      int
	UsableInput        int
	SoftBudget         int
	HardBudget         int
	HotHardBudget      int
	ExplicitCapActive  bool
	SoftCapBasis       string
	HardCapBasis       string
}

// CompactDecision is a sanitized diagnostic record for one over-soft-budget evaluation.
// It carries only numeric counts, identifiers, booleans, and fixed reason codes — never
// raw prompt, message, tool output, or summary text.
type CompactDecision struct {
	SessionID         string
	Model             string
	Plan              CompactBudgetPlan
	TokensBefore      int
	FixedTokens       int
	ElidedCount       int
	TokensAfterElide  int
	CacheHot          bool
	FullThreshold     int
	Action            string
	FullCompactReason string
}

// LogLine renders a single-line structured log without any raw conversation content.
func (d CompactDecision) LogLine() string {
	return fmt.Sprintf(
		"magi: compact decision session=%s model=%s action=%s effective_window=%d model_window=%d provider_input_limit=%d output_reserve=%d usable_input=%d soft_budget=%d soft_basis=%s hard_budget=%d hard_basis=%s full_threshold=%d tokens_before=%d fixed_tokens=%d elided=%d tokens_after_elide=%d cache_hot=%t full_compact_reason=%s",
		d.SessionID, d.Model, d.Action,
		d.Plan.EffectiveWindow, d.Plan.ModelWindow, d.Plan.ProviderInputLimit, d.Plan.OutputReserve, d.Plan.UsableInput,
		d.Plan.SoftBudget, d.Plan.SoftCapBasis, d.Plan.HardBudget, d.Plan.HardCapBasis, d.FullThreshold,
		d.TokensBefore, d.FixedTokens, d.ElidedCount, d.TokensAfterElide, d.CacheHot, d.FullCompactReason,
	)
}

func (a *App) recordCompactDecision(d CompactDecision) {
	log.Printf("%s", d.LogLine())
	if a.cfg.OnCompactDecision != nil {
		a.cfg.OnCompactDecision(d)
	}
}

func (a *App) providerInputLimit(modelID string) int {
	if a.cfg.ProviderInputLimit != nil {
		if n, ok := a.cfg.ProviderInputLimit(modelID); ok && n > 0 {
			return n
		}
	}
	if lp, ok := a.llm.(interface{ InputTokenLimit(string) (int, bool) }); ok {
		if n, ok := lp.InputTokenLimit(modelID); ok && n > 0 {
			return n
		}
	}
	return 0
}

func (a *App) outputReserve(modelID string, effectiveWindow int) int {
	if effectiveWindow <= 0 {
		return 0
	}
	if a.cfg.MaxOutputTokens > 0 {
		r := a.cfg.MaxOutputTokens
		if cap := effectiveWindow / 2; r > cap {
			r = cap
		}
		return r
	}
	if a.cfg.Models != nil {
		info := a.cfg.Models.Get(modelID)
		if info.MaxOutput > 0 {
			r := info.MaxOutput
			if r > maxAutoOutputReserve {
				r = maxAutoOutputReserve
			}
			if cap := effectiveWindow / maxAutoOutputShare; r > cap {
				r = cap
			}
			return r
		}
	}
	return 0
}

// compactBudgetPlan computes the effective window, output reserve, usable input budget,
// and soft/hard compaction thresholds for modelID.
func (a *App) compactBudgetPlan(modelID string) CompactBudgetPlan {
	modelWindow := a.contextWindow(modelID)
	providerLimit := a.providerInputLimit(modelID)
	effectiveWindow := modelWindow
	providerConstrained := false
	if providerLimit > 0 && (effectiveWindow <= 0 || providerLimit < effectiveWindow) {
		effectiveWindow = providerLimit
		providerConstrained = true
	}
	reserve := a.outputReserve(modelID, effectiveWindow)
	return a.planCompactBudget(modelWindow, providerLimit, effectiveWindow, providerConstrained, reserve)
}

func (a *App) planCompactBudget(modelWindow, providerLimit, effectiveWindow int, providerConstrained bool, reserve int) CompactBudgetPlan {
	if effectiveWindow <= 0 {
		return CompactBudgetPlan{ModelWindow: modelWindow, ProviderInputLimit: providerLimit}
	}
	usable := effectiveWindow - reserve
	if usable <= 0 {
		usable = effectiveWindow
	}
	ratio := a.cfg.CompactRatio
	if ratio <= 0 || ratio > 1 {
		ratio = 0.8
	}
	propHard := int(float64(usable) * ratio)
	propSoft := int(float64(usable) * ratio * softBudgetFactor)

	softBasis := "proportional_soft"
	hardBasis := "proportional_ratio"
	if providerConstrained {
		softBasis = "provider_input_limit_soft"
		hardBasis = "provider_input_limit_ratio"
	} else if a.cfg.CompactMaxTokens < 0 {
		softBasis = "proportional_soft_cap_disabled"
		hardBasis = "proportional_ratio_cap_disabled"
	}

	plan := CompactBudgetPlan{
		ModelWindow:        modelWindow,
		ProviderInputLimit: providerLimit,
		EffectiveWindow:    effectiveWindow,
		OutputReserve:      reserve,
		UsableInput:        usable,
		SoftBudget:         propSoft,
		HardBudget:         propHard,
		HotHardBudget:      propHard,
		SoftCapBasis:       softBasis,
		HardCapBasis:       hardBasis,
	}

	if a.cfg.CompactMaxTokens > 0 {
		cap := a.cfg.CompactMaxTokens
		if cap < plan.SoftBudget {
			plan.SoftBudget = cap
			plan.SoftCapBasis = "explicit_compact_max_tokens"
			plan.HardBudget = cap
			plan.HardCapBasis = "explicit_compact_max_tokens"
			plan.ExplicitCapActive = true
			hot := cap * 2
			if hot > propHard {
				hot = propHard
			}
			plan.HotHardBudget = hot
		} else if cap < plan.HardBudget {
			plan.HardBudget = cap
			plan.HotHardBudget = cap
			plan.HardCapBasis = "explicit_compact_max_tokens"
			plan.ExplicitCapActive = true
		}
	}
	return plan
}

// compactBudget returns the effective soft token budget before tail-side elision runs
// for a raw window without model-specific output reservation.
func (a *App) compactBudget(window int) int {
	return a.planCompactBudget(window, 0, window, false, 0).SoftBudget
}

// hardCompactBudget returns the full-compaction token ceiling for a raw window.
// When an explicit positive CompactMaxTokens caps below the proportional soft budget,
// hot KV caches (<5m) defer full folds up to 2x that cap (bounded by window * CompactRatio).
func (a *App) hardCompactBudget(window int) int {
	p := a.planCompactBudget(window, 0, window, false, 0)
	if p.ExplicitCapActive {
		return p.HotHardBudget
	}
	return p.HardBudget
}

// kvCacheLikelyHot reports whether the session had an assistant LLM output within kvCacheHotTTL.
// Synthetic events with zero timestamps return false.
func kvCacheLikelyHot(evs []event.Event, now time.Time) bool {
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.TS.IsZero() {
			continue
		}
		if e.Type == event.TypePartAppended || e.Type == event.TypeTurnFinished {
			age := now.Sub(e.TS)
			return age >= 0 && age < kvCacheHotTTL
		}
	}
	return false
}

// maybeCompact manages auto-compaction in two distinct tiers:
//  1. Soft threshold (proportional ~50–60% of window, or explicit compact_max_tokens): runs
//     cheap tail-side tool-result elision only.
//  2. Hard threshold (proportional ~75–80% of usable input, or explicit cap): runs full
//     history summarization when post-elision tokens still exceed the threshold.
//
// Under the default proportional policy, a cold KV cache never triggers early full
// summarization between SoftBudget and HardBudget. System prompt and tool schema tokens
// are included in total input tokens and subtracted at most once when sizing message space.
func (a *App) maybeCompact(ctx context.Context, s session.Session, agent AgentSpec, actor event.Actor, evs []event.Event, msgs []session.Message, sys string) bool {
	var previews resultPreviews
	if !agent.preserveContext {
		specs := a.sessionToolSpecs(s.ID, agent)
		if canPreview(specs, contextToolNames(specs)) {
			previews = make(resultPreviews)
			projected := make([]session.Message, len(msgs))
			for i, m := range msgs {
				parts := make([]session.Part, len(m.Parts))
				copy(parts, m.Parts)
				m.Parts = parts
				projected[i] = m
			}
			previews.apply(projected)
			msgs = projected
		}
	}
	return a.maybeCompactWithPreviews(ctx, s, agent, actor, evs, msgs, sys, previews)
}

func (a *App) maybeCompactWithPreviews(ctx context.Context, s session.Session, agent AgentSpec, actor event.Actor, evs []event.Event, msgs []session.Message, sys string, previews resultPreviews) bool {
	if agent.preserveContext {
		return false
	}
	plan := a.compactBudgetPlan(s.Model.Model)
	if plan.EffectiveWindow <= 0 || plan.SoftBudget <= 0 || plan.HardBudget <= 0 {
		return false // unknown/unlimited window → no ratio-based auto-compaction
	}
	// The provider's real prompt_tokens lags within a turn (it reflects the last completed
	// call), so as a turn accumulates large tool results the trigger would under-count and
	// miss the growth. Use whichever is larger — the real count or the current estimate.
	tokens := a.contextTokens(s.ID, sys, msgs)
	// The tool block rides on every request — names, descriptions and schemas, ~6-7k tokens on the
	// default roster — and is counted once in total input tokens alongside system and messages.
	fixed := estimateTokens(sys, nil) + toolSpecTokens(a.sessionToolSpecs(s.ID, agent))
	scale := a.estimateScaleOf(s.ID)
	scaledFixed := scaleEstimate(fixed, scale)
	msgTokensBefore := estimateTokens("", msgs)
	scaledMsgBefore := scaleEstimate(msgTokensBefore, scale)
	if est := scaleEstimate(fixed+msgTokensBefore, scale); est > tokens {
		tokens = est
	}
	if tokens <= plan.SoftBudget {
		return false
	}
	// Reserve the fixed prompt/catalog ONCE when deciding whether messages fit.
	// Comparing messages with the entire budget skipped requests whose combined
	// size was already over it. If fixed content alone consumes even the hard budget,
	// retain the guard so small conversations are not repeatedly folded for immutable prompts.
	softMsgBudget := plan.SoftBudget - scaledFixed
	guardMsgBudget := softMsgBudget
	if guardMsgBudget <= 0 {
		guardMsgBudget = plan.HardBudget - scaledFixed
		if guardMsgBudget <= 0 {
			guardMsgBudget = plan.HardBudget
		}
	}
	if scaledMsgBefore <= guardMsgBudget {
		a.recordCompactDecision(CompactDecision{
			SessionID:         string(s.ID),
			Model:             s.Model.Model,
			Plan:              plan,
			TokensBefore:      tokens,
			FixedTokens:       scaledFixed,
			TokensAfterElide:  tokens,
			FullThreshold:     plan.HardBudget,
			Action:            "skip_messages_fit",
			FullCompactReason: "none",
		})
		return false
	}
	// Over soft budget: take the compaction lock now, before the cheap cut too. If one
	// is already running (a manual one from a client), this step does not start another.
	if !a.beginCompaction(s.ID) {
		return false
	}
	defer a.endCompaction(s.ID)

	// Tier 1 (Soft threshold): cheap tail-side tool-result elision.
	elideMsgTarget := softMsgBudget
	if elideMsgTarget <= 0 {
		elideMsgTarget = guardMsgBudget
	}
	over := msgTokensBefore - scaleKeep(elideMsgTarget, scale)
	headroom := scaleKeep(min(plan.SoftBudget/3, elideMsgTarget/2), scale)
	elidedCount := 0
	elided := false
	tokensAfterElide := tokens
	msgTokensAfter := msgTokensBefore
	if over > 0 {
		if n, _ := a.elideResultsToTarget(ctx, s, actor, evs, msgs, over, over+headroom); n > 0 {
			elidedCount = n
			elided = true
			// The prior provider prompt_tokens measured the pre-elision request; clear it so the
			// post-elision decision and live context meter reflect the reduced projection instead
			// of being masked by stale usage.
			a.setPromptTokens(s.ID, 0)
			if fresh, err := a.store.Read(ctx, s.ID, 0); err == nil {
				evs = fresh
			}
			postMsgs := reconstruct(a.liveEvents(s.ID, evs))
			a.dedupToolResults(postMsgs)
			if previews != nil {
				previews.apply(postMsgs)
			}
			msgTokensAfter = estimateTokens("", postMsgs)
			tokensAfterElide = scaleEstimate(fixed+msgTokensAfter, scale)
		}
	}

	cacheHot := kvCacheLikelyHot(evs, time.Now())
	fullThreshold := plan.HardBudget
	fullReason := "exceeded_hard_budget"
	if plan.ExplicitCapActive && cacheHot && plan.HotHardBudget > fullThreshold {
		fullThreshold = plan.HotHardBudget
		fullReason = "exceeded_hot_hard_budget"
	} else if plan.ExplicitCapActive && !cacheHot && plan.HardCapBasis == "explicit_compact_max_tokens" {
		fullReason = "exceeded_explicit_cap_cold_cache"
	}

	if elided && (tokensAfterElide <= plan.SoftBudget || (scaledFixed >= plan.SoftBudget && scaleEstimate(msgTokensAfter, scale) <= elideMsgTarget)) {
		a.recordCompactDecision(CompactDecision{
			SessionID:         string(s.ID),
			Model:             s.Model.Model,
			Plan:              plan,
			TokensBefore:      tokens,
			FixedTokens:       scaledFixed,
			ElidedCount:       elidedCount,
			TokensAfterElide:  tokensAfterElide,
			CacheHot:          cacheHot,
			FullThreshold:     fullThreshold,
			Action:            "elide_only",
			FullCompactReason: "none",
		})
		return true
	}

	// Tier 2 (Hard threshold): full history fold only when post-elision tokens still
	// exceed fullThreshold.
	if tokensAfterElide <= fullThreshold {
		action := "defer_below_hard"
		if plan.ExplicitCapActive && cacheHot && tokensAfterElide > plan.HardBudget {
			action = "defer_hot_cache"
		}
		a.recordCompactDecision(CompactDecision{
			SessionID:         string(s.ID),
			Model:             s.Model.Model,
			Plan:              plan,
			TokensBefore:      tokens,
			FixedTokens:       scaledFixed,
			ElidedCount:       elidedCount,
			TokensAfterElide:  tokensAfterElide,
			CacheHot:          cacheHot,
			FullThreshold:     fullThreshold,
			Action:            action,
			FullCompactReason: "none",
		})
		return elided
	}

	hardMsgBudget := fullThreshold - scaledFixed
	if hardMsgBudget <= 0 {
		hardMsgBudget = fullThreshold
	}
	if scaleEstimate(msgTokensAfter, scale) <= hardMsgBudget {
		a.recordCompactDecision(CompactDecision{
			SessionID:         string(s.ID),
			Model:             s.Model.Model,
			Plan:              plan,
			TokensBefore:      tokens,
			FixedTokens:       scaledFixed,
			ElidedCount:       elidedCount,
			TokensAfterElide:  tokensAfterElide,
			CacheHot:          cacheHot,
			FullThreshold:     fullThreshold,
			Action:            "skip_messages_fit",
			FullCompactReason: "none",
		})
		return elided
	}

	folded := a.compactNowHeld(ctx, s, agent, actor, evs, fixed)
	action := "full_compact"
	if !folded {
		action = "full_compact_noop"
	}
	a.recordCompactDecision(CompactDecision{
		SessionID:         string(s.ID),
		Model:             s.Model.Model,
		Plan:              plan,
		TokensBefore:      tokens,
		FixedTokens:       scaledFixed,
		ElidedCount:       elidedCount,
		TokensAfterElide:  tokensAfterElide,
		CacheHot:          cacheHot,
		FullThreshold:     fullThreshold,
		Action:            action,
		FullCompactReason: fullReason,
	})
	return folded || elided
}

// elideMinBytes: below this a result is not worth a stub — the stub itself is ~150 bytes, and a
// small result may be load-bearing detail. Well above stub size, well below the bulky reads and
// build logs that actually fill windows.
const elideMinBytes = 2048

// The second tier of the cheap cut: results of READ-ONLY tools. The first tier takes only what the
// assistant narrated; a look that was never narrated is still re-derivable — the file is on disk,
// the sheet is in the workbook — so when narrated results do not cover the overage, old looks go
// next, OLDEST first (the model is working from the recent ones), keeping the newest
// keepFreshLooks untouched. The bar is lower than elideMinBytes because many small looks add up
// to the window that closed, and each stub still says how to have the bytes again.
const (
	elideLookMinBytes = 1024
	keepFreshLooks    = 3
)

// toolReadOnly is whether a tool's result can be had again by calling it again: the builtin looks,
// and any tool that declares it (an MCP server's `annotations.readOnlyHint`, port.ReadOnlyTool).
func (a *App) toolReadOnly(name string) bool {
	if readOnlyTools[name] {
		return true
	}
	if a.tools == nil {
		return false
	}
	t, ok := a.tools.Get(name)
	if !ok {
		return false
	}
	ro, can := t.(port.ReadOnlyTool)
	return can && ro.ReadOnly()
}

// elideRecentResults marks bulky, digested tool results as elided, newest first, until the
// overage is covered or candidates run out. Returns how many were marked and whether the
// estimated savings covered the overage.
//
// Newest-first is the cache arithmetic: replacing a result re-bills only what follows it, so the
// later the cut, the cheaper. The single newest result is exempt — it is what the model is about
// to act on. "Digested" means an assistant TEXT part follows the result somewhere before the next
// tool result: the model wrote down what it learned, so the raw bytes are redundant as well as
// re-derivable. An undigested result is left for the fold, whose summary supplies the digestion.
func (a *App) elideRecentResults(ctx context.Context, s session.Session, actor event.Actor, evs []event.Event, overTokens int) (int, bool) {
	return a.elideResultsToTarget(ctx, s, actor, evs, reconstruct(evs), overTokens, overTokens)
}

func (a *App) elideResultsToTarget(ctx context.Context, s session.Session, actor event.Actor, evs []event.Event, msgs []session.Message, overTokens, target int) (int, bool) {
	if overTokens <= 0 {
		return 0, true
	}
	already := map[string]bool{}
	// A previous fold already hid old raw results. Do not count those bytes as
	// reclaimed from the current model context or mark them elided for no gain.
	// A stored result may only occupy a short preview in the model request.
	activeResults := map[string]int{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.ToolResult != nil {
				activeResults[p.ToolResult.CallID] = len(p.ToolResult.Content)
			}
		}
	}
	referenced := dedupReferencedCalls(msgs)
	type cand struct {
		callID string
		bytes  int
	}
	var results []cand // every tool result, in order
	digested := map[string]bool{}
	toolOf := map[string]string{} // callID → tool name, for the read-only tier
	lastResult := ""              // callID of the newest result — exempt
	for _, ev := range evs {
		switch ev.Type {
		case event.TypeResultElided:
			var d event.ResultElidedData
			if json.Unmarshal(ev.Data, &d) == nil {
				already[d.CallID] = true
			}
		case event.TypePartAppended:
			var d event.PartAppendedData
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			for _, p := range []session.Part{d.Part} {
				if p.ToolCall != nil {
					toolOf[p.ToolCall.CallID] = p.ToolCall.Name
				}
				if p.ToolResult != nil && activeResults[p.ToolResult.CallID] > 0 {
					results = append(results, cand{p.ToolResult.CallID, len(p.ToolResult.Content)})
					lastResult = p.ToolResult.CallID
				}
				if p.Kind == session.PartText && d.Role == session.RoleAssistant && len(results) > 0 {
					digested[results[len(results)-1].callID] = true
				}
			}
		}
	}
	savedBytes, n := 0, 0
	for i := len(results) - 1; i >= 0; i-- {
		c := results[i]
		if c.callID == lastResult || c.callID == "" || already[c.callID] || referenced[c.callID] ||
			!digested[c.callID] || activeResults[c.callID] < elideMinBytes {
			continue
		}
		netBytes := elideNetSavedBytes(activeResults[c.callID], c.bytes)
		if netBytes <= 0 {
			continue
		}
		d, _ := json.Marshal(event.ResultElidedData{CallID: c.callID, Bytes: c.bytes})
		if a.appendFact(ctx, s.ID, event.TypeResultElided, actor, d) != nil {
			break
		}
		already[c.callID] = true
		savedBytes += netBytes
		n++
		if savedBytes/4 >= target {
			break
		}
	}
	// Second tier: old read-only looks, oldest first, the newest keepFreshLooks spared.
	looks := 0
	if savedBytes/4 < target {
		var reads []cand
		for _, c := range results {
			if c.callID == lastResult || c.callID == "" || already[c.callID] || referenced[c.callID] ||
				activeResults[c.callID] < elideLookMinBytes || !a.toolReadOnly(toolOf[c.callID]) {
				continue
			}
			reads = append(reads, c)
		}
		for i := 0; i < len(reads)-keepFreshLooks && savedBytes/4 < target; i++ {
			c := reads[i]
			if already[c.callID] {
				continue // taken by the first tier in this same pass
			}
			netBytes := elideNetSavedBytes(activeResults[c.callID], c.bytes)
			if netBytes <= 0 {
				continue
			}
			d, _ := json.Marshal(event.ResultElidedData{CallID: c.callID, Bytes: c.bytes})
			if a.appendFact(ctx, s.ID, event.TypeResultElided, actor, d) != nil {
				break
			}
			already[c.callID] = true
			savedBytes += netBytes
			n++
			looks++
		}
	}
	if n > 0 {
		what := "re-derivable, and already narrated"
		if looks > 0 {
			what = fmt.Sprintf("%d narrated, %d old read-only looks that can be taken again", n-looks, looks)
		}
		a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
			fmt.Sprintf("freed the window by eliding %d bulky tool result(s) — %s", n, what))
	}
	return n, savedBytes/4 >= overTokens
}

// elideNetSavedBytes returns the net bytes reclaimed when a tool result currently
// occupying visibleBytes in the model request is replaced by elideStub(origBytes).
func elideNetSavedBytes(visibleBytes, origBytes int) int {
	net := visibleBytes - len(elideStub(origBytes))
	if net < 0 {
		return 0
	}
	return net
}

// compactNow folds older context into a summary down to the last keepRecentEvents facts,
// regardless of any window/budget estimate. maybeCompact calls it once its ratio gate trips;
// the stream loop calls it directly when the provider ITSELF rejects a request as too long —
// the backend's own limit is ground truth that overrides our token estimate (which can under-
// count, or be uncalibrated when the model's real window differs from a hand-set constant).
// Returns false when there is nothing left to fold (already at the minimal kept tail).
func (a *App) compactNow(ctx context.Context, s session.Session, agent AgentSpec, actor event.Actor, evs []event.Event) bool {
	if !a.beginCompaction(s.ID) {
		return false // another compaction is running for this session
	}
	defer a.endCompaction(s.ID)
	return a.compactNowHeld(ctx, s, agent, actor, evs, 0)
}

// compactNowHeld is the fold itself; the caller holds the session's compaction lock.
func (a *App) compactNowHeld(ctx context.Context, s session.Session, agent AgentSpec, actor event.Actor, evs []event.Event, fixedTokens int) bool {
	// Resolve copies across the entire log before cutting it at the fold boundary.
	evs = dropResurfacedOrigins(evs)
	// Find the boundary: keep the last keepRecentEvents fact events verbatim.
	factSeqs := make([]int64, 0, len(evs))
	for _, e := range evs {
		if e.Type.IsFact() {
			factSeqs = append(factSeqs, e.Seq)
		}
	}
	if len(factSeqs) <= keepRecentEvents+1 {
		return false // not enough to compact
	}
	boundary := factSeqs[len(factSeqs)-keepRecentEvents-1]
	// The tail is measured in TOKENS, not events, when the window is known: keep the most recent
	// turns that fit CompactKeep of the budget, and fold everything before them. Six events was
	// half the window after a run of bulky results and next to nothing after a run of one-line
	// turns; either way the person saw a fold that kept the wrong amount. The six-event floor
	// stays as the least that is ever kept.
	if keep := a.keepTailTokens(s); keep > 0 {
		if b := tailBoundary(evs, keep); b > 0 && b < boundary {
			boundary = b
		}
	}
	// Never fold BELOW the previous fold's own event. With few turns since it, the event floor
	// landed inside that fold's kept tail: the region folded was that tail alone, the previous
	// brief (a later seq) survived the new snapshot as a second brief UNDER the new one, and the
	// summariser never saw it — measured 2026-09-07 (Excel, two forced folds eight events apart:
	// the view read brief-2, brief-1, tail, newest history first). From the previous fold's seq
	// upward, the region is that brief plus everything since, which is what accumulates.
	if c := lastCompactionSeq(evs); c > boundary {
		boundary = c
	}
	// The boundary must not fall INSIDE a message. One step writes reasoning, text and tool
	// calls as separate PartAppended events under one message id, and a boundary chosen by
	// counting fact events lands between them routinely — the fold then dropped the whole
	// entry (its OPENING seq is under the boundary) with the post-boundary parts merged in,
	// while the summarizer's input was cut at the boundary and never saw them either: an
	// assistant's tool call vanished from both sides, its result surviving as an orphan.
	// Snapped DOWN to the nearest seam — keeping more, never losing — and a snap that
	// reaches zero means the log is one giant message: nothing safe to fold.
	snapped := snapToMessageSeam(evs, boundary)
	older := reconstruct(truncateAt(evs, snapped))
	if len(older) == 0 {
		// Lowering left nothing to fold — the straddling message reaches (nearly) to the head
		// of the log, so everything foldable is inside it. Folding a message WHOLE is also not
		// splitting it: raise to its far side instead, trading some of the kept tail for a
		// fold that still happens.
		snapped = raiseToMessageSeam(evs, boundary)
		older = reconstruct(truncateAt(evs, snapped))
		if len(older) == 0 {
			return false
		}
	}
	// A fold must actually fold. The snap can land on (or below) the previous compaction's own
	// boundary, and then truncateAt drops that compaction event too: the summariser is handed the
	// same raw pre-fold history again, the new snapshot keeps exactly what the old one kept, and
	// the context comes back LARGER by one summary. compactNow returning true then reads as a
	// successful compaction, so the overflow retry does it again — three rounds, three summariser
	// calls over the whole history, nothing reclaimed.
	if snapped <= lastCompactionBoundary(evs) {
		return false
	}
	boundary = snapped
	defer a.clearDoing(s.ID, compactDoingCall)
	// Index the compacted region into recallable topics (deterministic — by file path,
	// each carrying its tool-action trail as a brief), then write the overall summary.
	shards := shardBy(older, s.Workdir, topicKeysOf(a.sessionToolSpecs(s.ID, agent)))
	// Say it is happening. Compaction is a model call on a large prompt — measured in tens of
	// seconds on a local backend — and it runs BETWEEN steps, so nothing else is being drawn: the
	// transcript simply stops. From the outside that is indistinguishable from a wedged turn, and
	// it is the one long pause on this page that had no line to explain it. Tool calls have said
	// what they are doing all along; this rides the same channel, which is also the only one a
	// browser in another process can read (noteDoing).
	a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
		fmt.Sprintf("compacting the conversation — summarising %d earlier messages", len(older)))
	// The summary ACCUMULATES. The folded region holds the previous fold's brief as its first
	// message, and summarising it again with the new turns made every fold a summary of a summary:
	// four folds in, the opening decisions were a paraphrase of a paraphrase. The previous brief is
	// kept verbatim and the new turns are folded after it; only when the running brief outgrows
	// its share of the window is it condensed, once, as a whole.
	prior := priorSummary(evs, boundary)
	summary := a.summarizeViaLLM(ctx, agent, s, withoutBriefs(older))
	if summary == "" {
		a.emitToolProgress(s.ID, actor, compactDoingCall, "compact", "compaction did not produce a summary — keeping the conversation as it is")
		return false
	}
	if prior != "" {
		summary = prior + "\n\n" + summary
	}
	briefCap := a.briefCapTokens(s)
	if briefCap > 0 && briefTokens(summary) > briefCap {
		recallTopics := validRecallTopics(evs, shards)
		if reduced, ok := reduceBriefForBudget(summary, briefCap, recallTopics); ok {
			a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
				fmt.Sprintf("trimmed repeated/completed brief history (%d → %d tokens, cap %d)",
					briefTokens(summary), briefTokens(reduced), briefCap))
			summary = reduced
		}
		if briefTokens(summary) > briefCap {
			beforeCondense := summary
			summary = a.condenseIfItShrinks(ctx, agent, s, actor, summary, briefCap)
			if summary != beforeCondense && briefTokens(summary) > briefCap {
				if reduced, ok := reduceBriefForBudget(summary, briefCap, recallTopics); ok {
					summary = reduced
				}
			}
		}
	}

	if fixedTokens <= 0 {
		fixedTokens = a.fixedPromptTokens(s.ID, s, agent, evs)
	}
	compaction := event.CompactionData{
		Summary: summary, ReplacesUpToSeq: boundary, Shards: shards,
		TokensBefore: estimateTokens("", reconstruct(evs)),
	}
	compaction.TokensAfter, compaction.Breakdown = measureCompaction(evs, compaction, fixedTokens, briefCap)
	d, _ := json.Marshal(compaction)
	if err := a.appendFact(ctx, s.ID, event.TypeCompaction, actor, d); err != nil {
		return false
	}
	if co, ok := a.cfg.Observer.(interface{ ContextCompacted(sid, summary string) }); ok {
		co.ContextCompacted(string(s.ID), summary)
	}
	a.resetMemoryDelivery(s.ID)
	a.activateTools(s.ID, []string{"recall_context"})
	tokensBefore, tokensAfter := compaction.TokensBefore, compaction.TokensAfter
	// And say what it cost. The numbers are the ones the fact carries, so the line and the record
	// cannot disagree — and "what did I just lose" is the question somebody has when they see the
	// transcript fold underneath them.
	progressMsg := fmt.Sprintf("compacted — %d → %d tokens, %d messages summarised, %d topics recallable",
		tokensBefore, tokensAfter, len(older), len(shards))
	if bd := compaction.Breakdown; bd != nil {
		progressMsg += fmt.Sprintf(" (summary %d, recall %d, recent %d, fixed %d)", bd.Summary, bd.RecallHint, bd.Recent, bd.Fixed)
	}
	a.emitToolProgress(s.ID, actor, compactDoingCall, "compact", progressMsg)
	// The real prompt count is now a measurement of a context that no longer exists — and it is
	// the LARGER number, so the trigger (which takes max of the real count and the estimate) would
	// keep firing on the emptied window. The log-derived reader already zeroes it after a fold for
	// exactly this reason; the in-memory trigger was left reading the dead value and re-folding the
	// tail of what little remained, once per turn that ended before a fresh request could refresh
	// it. Cleared here so the next step measures the folded context.
	a.setPromptTokens(s.ID, 0)
	return true
}

// Measure the same reconstructed history on both sides, including the brief
// header, recall-topic hints and retained message parts. Fixed system/tools are
// excluded from both; these numbers describe chat history, not total request size.
func compactedHistoryTokens(evs []event.Event, data event.CompactionData) int {
	seq := int64(1)
	for _, e := range evs {
		if e.Seq >= seq {
			seq = e.Seq + 1
		}
	}
	raw, _ := json.Marshal(data)
	after := append(append([]event.Event(nil), evs...), event.Event{Seq: seq, Type: event.TypeCompaction, Data: raw})
	return estimateTokens("", reconstruct(after))
}

// shardByPath groups the compacted messages into recallable topics by the file each
// one touched (read/edited/grepped/etc.), plus a single "discussion" shard for messages
// that reference no file. It is deterministic — no model call and no parse-failure path —
// so the index is always faithful and complete: every recoverable message lands in at
// least one shard, and a topic is a path the agent naturally recalls. Prior summaries
// (id "compaction-*") are skipped — they are not original detail to recover.
func shardByPath(older []session.Message, workdir string) []event.ContextShard {
	return shardBy(older, workdir, nil)
}

// topicKeysOf reads, per tool, which arguments the tool DECLARED as its topic — a schema property
// carrying `"x-magi-topic": true`. A file tool's topic was always its path; a sheet, a slide or a
// paragraph is the same kind of handle for a tool that works on a document, and the core cannot
// know which argument that is unless the tool says. The Office helper declares them.
func topicKeysOf(specs []port.ToolSpec) map[string][]string {
	out := map[string][]string{}
	for _, sp := range specs {
		if keys := topicArgsOf(sp.Schema); len(keys) > 0 {
			out[sp.Name] = keys
		}
	}
	return out
}

// topicArgsOf is the property names of a schema marked "x-magi-topic": true, sorted.
func topicArgsOf(schema json.RawMessage) []string {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if json.Unmarshal(schema, &sc) != nil {
		return nil
	}
	var out []string
	for name, prop := range sc.Properties {
		if v, ok := prop["x-magi-topic"].(bool); ok && v {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// callTopics is every topic one call names: the file path when it has one (any tool), and each
// declared topic argument as "<argument> <value>" — a string or number as it is, an array as one
// topic per element. Empty when the call names nothing.
func callTopics(workdir, name string, args json.RawMessage, topics map[string][]string) []string {
	var out []string
	if rel := shardPath(workdir, args); rel != "" {
		out = append(out, rel)
	}
	keys := topics[name]
	if len(keys) == 0 {
		return out
	}
	var raw map[string]any
	if json.Unmarshal(args, &raw) != nil {
		return out
	}
	scalar := func(v any) string {
		switch x := v.(type) {
		case string:
			return strings.TrimSpace(x)
		case float64:
			if x == float64(int64(x)) {
				return strconv.FormatInt(int64(x), 10)
			}
			return strconv.FormatFloat(x, 'f', -1, 64)
		case bool:
			return strconv.FormatBool(x)
		}
		return ""
	}
	for _, k := range keys {
		switch v := raw[k].(type) {
		case []any:
			for _, e := range v {
				if s := scalar(e); s != "" {
					out = append(out, k+" "+s)
				}
			}
		default:
			if s := scalar(v); s != "" {
				out = append(out, k+" "+s)
			}
		}
	}
	return out
}

// shardBy is shardByPath with the tools' declared topics beside the file paths.
func shardBy(older []session.Message, workdir string, topics map[string][]string) []event.ContextShard {
	callPath := map[string][]string{} // tool callID → its topics, to attribute a result to its call
	actions := map[string][]string{}  // topic → ordered tool names, for a deterministic brief
	for _, m := range older {
		for _, p := range m.Parts {
			if p.Kind == session.PartToolCall && p.ToolCall != nil {
				if ts := callTopics(workdir, p.ToolCall.Name, p.ToolCall.Args, topics); len(ts) > 0 {
					callPath[p.ToolCall.CallID] = ts
					for _, t := range ts {
						actions[t] = append(actions[t], p.ToolCall.Name)
					}
				}
			}
		}
	}

	byPath := map[string][]string{}      // path → ordered message IDs
	seen := map[string]map[string]bool{} // path → set(msgID), dedupe
	var order []string                   // first-seen path order, for stable output
	var discussion []string
	add := func(path, id string) {
		if seen[path] == nil {
			seen[path] = map[string]bool{}
		}
		if seen[path][id] {
			return
		}
		if _, ok := byPath[path]; !ok {
			order = append(order, path)
		}
		byPath[path] = append(byPath[path], id)
		seen[path][id] = true
	}

	for _, m := range older {
		if strings.HasPrefix(m.ID, "compaction-") {
			continue
		}
		paths := map[string]bool{}
		for _, p := range m.Parts {
			switch {
			case p.Kind == session.PartToolCall && p.ToolCall != nil:
				for _, t := range callTopics(workdir, p.ToolCall.Name, p.ToolCall.Args, topics) {
					paths[t] = true
				}
			case p.Kind == session.PartToolResult && p.ToolResult != nil:
				for _, t := range callPath[p.ToolResult.CallID] {
					paths[t] = true
				}
			}
		}
		if len(paths) == 0 {
			discussion = append(discussion, m.ID)
			continue
		}
		keys := make([]string, 0, len(paths)) // sort so multi-path messages add deterministically
		for k := range paths {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, path := range keys {
			add(path, m.ID)
		}
	}

	shards := make([]event.ContextShard, 0, len(order)+1)
	for _, path := range order {
		shards = append(shards, event.ContextShard{Topic: path, Brief: actionTrail(actions[path]), MessageIDs: byPath[path]})
	}
	if len(discussion) > 0 {
		shards = append(shards, event.ContextShard{
			Topic: "discussion", Brief: "messages not tied to a specific file", MessageIDs: discussion,
		})
	}
	return shards
}

// actionTrail renders a path's tool activity as a deterministic one-line brief, e.g.
// "read · edit×2 · bash". The spelling is text.Tally's — see there for why one place owns it.
func actionTrail(names []string) string { return text.Tally(names, " · ") }

// shardPath extracts the file a tool call targeted and returns it relative to workdir;
// "" when the call references no file (e.g. bash, web tools). It reads "path" (most file
// tools) or "file", so those land on the right topic, not "discussion".
func shardPath(workdir string, args json.RawMessage) string {
	var a struct {
		Path string `json:"path"`
		File string `json:"file"`
	}
	_ = json.Unmarshal(args, &a)
	p := a.Path
	if p == "" {
		p = a.File
	}
	if p == "" {
		return ""
	}
	return relForChange(workdir, p)
}

// raiseToMessageSeam is snapToMessageSeam's other direction: boundary climbs to the straddling
// message's last part, repeating until no message is split. Used only when lowering reached
// zero — it folds MORE than asked, never less than whole messages.
func raiseToMessageSeam(evs []event.Event, boundary int64) int64 {
	spans := messageSpans(evs)
	for {
		moved := false
		for _, sp := range spans {
			if sp.first <= boundary && boundary < sp.last {
				boundary = sp.last
				moved = true
			}
		}
		if !moved {
			return boundary
		}
	}
}

// snapToMessageSeam lowers boundary until no message's parts straddle it: for any message with
// parts on both sides, the boundary moves to just before that message's first part, repeating
// until stable. Lowering is the safe direction — it folds less, it never loses.
func snapToMessageSeam(evs []event.Event, boundary int64) int64 {
	spans := messageSpans(evs)
	for {
		moved := false
		for _, sp := range spans {
			if sp.first <= boundary && boundary < sp.last {
				boundary = sp.first - 1
				moved = true
			}
		}
		if !moved {
			return boundary
		}
	}
}

// lastCompactionBoundary is the seq the newest compaction already replaced up to — the floor a
// new fold has to beat to reclaim anything at all.
func lastCompactionBoundary(evs []event.Event) int64 {
	var last int64
	for _, e := range evs {
		if e.Type != event.TypeCompaction {
			continue
		}
		var d event.CompactionData
		if json.Unmarshal(e.Data, &d) == nil && !event.CompactionSummaryError(d.Summary) && d.ReplacesUpToSeq > last {
			last = d.ReplacesUpToSeq
		}
	}
	return last
}

// span is one message's first and last part seq; messageSpans indexes them for the seam walks.
type span struct{ first, last int64 }

func messageSpans(evs []event.Event) map[string]*span {
	spans := map[string]*span{}
	for _, e := range evs {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil || d.MessageID == "" {
			continue
		}
		sp, ok := spans[d.MessageID]
		if !ok {
			spans[d.MessageID] = &span{first: e.Seq, last: e.Seq}
			continue
		}
		if e.Seq < sp.first {
			sp.first = e.Seq
		}
		if e.Seq > sp.last {
			sp.last = e.Seq
		}
	}
	return spans
}

// truncateAt returns events with seq <= boundary.
func truncateAt(evs []event.Event, boundary int64) []event.Event {
	out := make([]event.Event, 0, len(evs))
	for _, e := range evs {
		if e.Seq <= boundary {
			out = append(out, e)
		}
	}
	return out
}

// flattenForSummary renders a conversation as plain text: every tool call and tool result becomes
// a PartText line, so the summarizer request carries no tool_use structure and needs no Tools
// declared. Roles are preserved; only the shape of each part changes.
func flattenForSummary(msgs []session.Message) []session.Message {
	out := make([]session.Message, 0, len(msgs))
	for _, m := range msgs {
		var text []string
		for _, p := range m.Parts {
			switch {
			case p.Kind == session.PartText && p.Text != "":
				text = append(text, p.Text)
			case p.ToolCall != nil:
				text = append(text, fmt.Sprintf("[called %s %s]", p.ToolCall.Name, string(p.ToolCall.Args)))
			case p.ToolResult != nil:
				text = append(text, fmt.Sprintf("[result: %s]", string(p.ToolResult.Content)))
			}
		}
		joined := strings.TrimSpace(strings.Join(text, "\n"))
		if joined == "" {
			continue
		}
		// The assistant's own turns stay the assistant's; a tool-result message would be an
		// illegal tool role with no tool_call to answer once flattened, so it rides in as user
		// context — which is all a summarizer needs it to be.
		role := m.Role
		if role != session.RoleAssistant {
			role = session.RoleUser
		}
		out = append(out, session.Message{Role: role, Parts: []session.Part{{Kind: session.PartText, Text: joined}}})
	}
	return out
}

// keepTailTokens is how much recent conversation a fold keeps verbatim: CompactKeep of the
// compaction budget. 0 when the window is unknown — then the event-count floor is all there is.
func (a *App) keepTailTokens(s session.Session) int {
	budget := a.compactBudgetPlan(s.Model.Model).HardBudget
	if budget <= 0 {
		return 0
	}
	return scaleKeep(int(float64(budget)*a.cfg.CompactKeep), a.estimateScaleOf(s.ID))
}

// scaleKeep turns a keep budget in REAL tokens into the estimate units tailBoundary counts in.
func scaleKeep(keep int, scale float64) int {
	if scale <= 1 {
		return keep
	}
	return int(float64(keep) / scale)
}

// briefCapTokens is how large the running brief may grow before it is condensed: a tenth of the
// compaction budget, or a fixed 4k when the window is unknown (an unbounded brief on an unknown
// window is the one case where the accumulation could eat the window it exists to save).
func (a *App) briefCapTokens(s session.Session) int {
	budget := a.compactBudgetPlan(s.Model.Model).HardBudget
	if budget <= 0 {
		return 4000
	}
	return int(float64(budget) * briefShare)
}

const briefShare = 0.1

// A condense is taken only when it comes back at most this share of what it was given. Measured
// live (2026-11-12, oh-my-openagent): the condense rewrote 91–99% of its input, took 6–7 minutes
// every fold, and was taken anyway — the brief never shrank, so the next fold paid again.
const condenseKeep = 0.7

// After a condense that did not shrink, the next one waits until the brief has grown this much past
// the size that failed: on a brief that barely moved, the same model gives the same answer.
const condenseRetryGrowth = 1.25

// briefTokens estimates a brief's tokens. Bytes/4 is right for English and about half the truth for
// Korean: measured 0.515–0.528 tokens per byte (0.66–0.70 per character) on these briefs, so the
// running brief reached roughly twice its cap before anything noticed. ASCII is counted at four
// bytes a token and any other character at one token, which lands close to that measurement.
func briefTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 0x80 {
			ascii++
		} else {
			other++
		}
	}
	return ascii/4 + other
}

// condenseIfItShrinks condenses an overgrown brief and takes the result only if it is really
// shorter. A result that is not, or a brief that has barely grown since one that was not, leaves
// the brief as it is — the model is not asked again for the same answer.
func (a *App) condenseIfItShrinks(ctx context.Context, agent AgentSpec, s session.Session, actor event.Actor, brief string, cap int) string {
	size := briefTokens(brief)
	if failed := a.condenseFailed(s.ID); failed > 0 && float64(size) < float64(failed)*condenseRetryGrowth {
		a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
			fmt.Sprintf("the running brief is over its share (%d tokens over %d), but the last condense did not shrink it — keeping it until it grows", size, cap))
		return brief
	}
	a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
		fmt.Sprintf("the running brief outgrew its share (%d tokens over %d) — condensing it", size, cap))
	condensed := a.condenseBrief(ctx, agent, s, brief, cap)
	if condensed == "" {
		if ctx.Err() == nil {
			a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
				fmt.Sprintf("condensing the brief (%d tokens) returned empty — keeping the original until it grows", size))
			a.setCondenseFailed(s.ID, size)
		}
		return brief
	}
	if got := briefTokens(condensed); float64(got) > float64(size)*condenseKeep {
		a.emitToolProgress(s.ID, actor, compactDoingCall, "compact",
			fmt.Sprintf("the condensed brief came back barely shorter (%d tokens of %d) — keeping the original", got, size))
		a.setCondenseFailed(s.ID, size)
		return brief
	}
	a.setCondenseFailed(s.ID, 0)
	return condensed
}

func (a *App) condenseFailed(sid session.SessionID) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.stateIf(sid); ok {
		return st.condenseFailedAt
	}
	return 0
}

func (a *App) setCondenseFailed(sid session.SessionID, size int) {
	a.mu.Lock()
	a.stateLocked(sid).condenseFailedAt = size
	a.mu.Unlock()
}

// tailBoundary is the seq below which everything is folded so that what remains fits keepTokens:
// messages are walked from the newest backwards, and the first one that does not fit is folded
// whole (its last seq is the boundary). 0 when everything fits — then the caller's own floor
// decides — or when the message that overflows has no seq of its own (a brief).
func tailBoundary(evs []event.Event, keepTokens int) int64 {
	last := map[string]int64{}
	for _, e := range evs {
		var id string
		switch e.Type {
		case event.TypePartAppended:
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) == nil {
				id = d.MessageID
			}
		case event.TypePromptSubmitted:
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) == nil {
				id = d.MessageID
			}
		}
		if id != "" && e.Seq > last[id] {
			last[id] = e.Seq
		}
	}
	msgs := reconstruct(evs)
	total := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		total += estimateTokens("", msgs[i:i+1])
		if total <= keepTokens {
			continue
		}
		return last[msgs[i].ID]
	}
	return 0
}

// lastCompactionSeq is the seq of the newest compaction event itself (not the boundary it wrote).
func lastCompactionSeq(evs []event.Event) int64 {
	var out int64
	for _, e := range evs {
		if e.Type == event.TypeCompaction && e.Seq > out {
			var d event.CompactionData
			if json.Unmarshal(e.Data, &d) == nil && !event.CompactionSummaryError(d.Summary) {
				out = e.Seq
			}
		}
	}
	return out
}

// priorSummary is the brief the last fold at or below boundary wrote — what the next brief is
// appended to. "" when no fold is being folded over.
func priorSummary(evs []event.Event, boundary int64) string {
	out := ""
	for _, e := range evs {
		if e.Type != event.TypeCompaction || e.Seq > boundary {
			continue
		}
		var d event.CompactionData
		if json.Unmarshal(e.Data, &d) == nil && !event.CompactionSummaryError(d.Summary) {
			out = d.Summary
		}
	}
	return out
}

// withoutBriefs drops earlier folds' briefs from what the summariser reads: they are kept
// verbatim by the caller, and re-summarising them is what made briefs drift.
func withoutBriefs(msgs []session.Message) []session.Message {
	out := make([]session.Message, 0, len(msgs))
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "compaction-") {
			continue
		}
		out = append(out, m)
	}
	return out
}

// foldPrompt is what the summariser is asked for. It names the sections because a one-line "keep
// the key facts" produced briefs that kept the narrative and lost the identifiers — the cell
// range, the slide number, the file the user named — which are exactly what the agent needs to
// go on. And it says what a brief is NOT: the current state of anything. A fold's brief describes
// what was done; the state is in the file, and an agent that trusted a brief's "B6 holds 58150"
// after somebody edited B6 acted on a number that no longer existed.
const foldPrompt = `You are folding the older part of a long working conversation into a brief that will REPLACE it. The agent continues from this brief plus the most recent turns, so anything not written here is gone.

Write these sections, in this order, with these headings:
1. Request — what the user asked for (their own words where the wording matters) and every constraint or preference they stated.
2. Decisions — what was decided and why, including what was considered and ruled out.
3. Done — what was changed or produced, naming exactly what was touched (files, sheets, cell ranges, slides, paragraphs, ids, commands) and the outcome of each.
4. Open — what remains, what was tried and failed (so it is not tried again the same way), and anything the user is still waiting on.
5. Names — identifiers, paths, numbers and terms the user uses that must be repeated exactly.

Keep identifiers, paths, code and numbers verbatim. Describe what was DONE to a file or document, never its current contents as fact — the state is re-read from the source when needed. Do not record personal data — email addresses, phone numbers, account or card numbers — unless the task itself is about them. Be concise; omit pleasantries and narration. Write only the brief.`

// condensePrompt rewrites an accumulated brief once it outgrows its share of the window.
const condensePrompt = `Condense the following brief of a long working conversation into a shorter one with the same five sections (Request, Decisions, Done, Open, Names). Merge repeated points, drop narration, keep every identifier, path, number and unresolved item verbatim. Write only the condensed brief.`

// summarizeViaLLM asks the model to fold prior conversation into a brief that preserves the
// request, the decisions, what was done, what is open and the names in play. It uses the agent's
// own provider so compaction runs on the same backend the agent is routed to, and asks for the
// brief in the language the user was writing in.
func (a *App) summarizeViaLLM(ctx context.Context, agent AgentSpec, s session.Session, msgs []session.Message) string {
	system := foldPrompt + a.compactionGuidance(ctx, s)
	if d := langDirective(personsWords(msgs)); d != "" {
		system += "\n\n" + d
	}
	material := asMaterial(flattenForSummary(msgs))[0].Parts[0].Text
	return a.summarizeMaterial(ctx, agent, s, system, material)
}

// Bound individual summary requests. CLI backends can expand quoted material
// before sending it; a single giant request may overflow even when the original
// conversation fit. Every chunk must succeed before any compaction is committed.
const summaryMaterialBytes = 128 << 10

func (a *App) summarizeMaterial(ctx context.Context, agent AgentSpec, s session.Session, system, material string) string {
	for depth := 0; depth < 8; depth++ {
		if len(material) <= summaryMaterialBytes {
			return a.askForBrief(ctx, agent, s, system, summaryMessage(material), 1, 1)
		}
		// Cut first, ask after: the progress note says "part i of n", and n is only honest if the
		// cuts are known before the first one is sent.
		var blocks []string
		for remainder := material; len(remainder) > 0; {
			n := min(len(remainder), summaryMaterialBytes)
			for n < len(remainder) && !utf8.RuneStart(remainder[n]) {
				n--
			}
			blocks = append(blocks, remainder[:n])
			remainder = remainder[n:]
		}
		var briefs []string
		for i, block := range blocks {
			if ctx.Err() != nil {
				return ""
			}
			brief := a.askForBrief(ctx, agent, s, system+"\nThis is one consecutive chunk of the source. Preserve its facts; do not invent missing context.", summaryMessage(block), i+1, len(blocks))
			if brief == "" {
				return ""
			}
			briefs = append(briefs, brief)
		}
		combined := strings.Join(briefs, "\n\n")
		if len(combined) >= len(material) {
			return ""
		} // bounded work on a non-condensing backend
		material = combined
	}
	return ""
}

func summaryMessage(text string) []session.Message {
	return []session.Message{{Role: session.RoleUser, Parts: []session.Part{{Kind: session.PartText, Text: text}}}}
}

// asMaterial hands the conversation to the summariser as ONE user message quoting it, role by
// role, with the instruction last. Sent as a message list it was a conversation to CONTINUE: a
// fold over a short tail ending in a tool result came back as the assistant's next reply ("no new
// request, nothing further to do" — measured 2026-09-07), and that sentence became the session's
// memory of everything it replaced. Quoted, it is material, and the last line says what to do.
func asMaterial(msgs []session.Message) []session.Message {
	var b strings.Builder
	b.WriteString("The conversation to fold follows, oldest first, each turn marked by its role.\n\n<conversation>\n")
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == session.PartText && p.Text != "" {
				b.WriteString("[")
				b.WriteString(string(m.Role))
				b.WriteString("]\n")
				b.WriteString(p.Text)
				b.WriteString("\n\n")
			}
		}
	}
	b.WriteString("</conversation>\n\nWrite the brief now — do not answer or continue the conversation.")
	return []session.Message{{Role: session.RoleUser, Parts: []session.Part{{Kind: session.PartText, Text: b.String()}}}}
}

// condenseBrief rewrites the running brief, shorter. "" when the model gave nothing — the caller
// keeps the long one rather than losing it.
func (a *App) condenseBrief(ctx context.Context, agent AgentSpec, s session.Session, brief string, target int) string {
	system := condensePrompt + a.compactionGuidance(ctx, s)
	// A number, not just "shorter": told only to keep every identifier verbatim, the model kept
	// nearly everything (measured 91–99% of the input written back).
	system += fmt.Sprintf("\n\nThe brief is about %d tokens. Write at most %d tokens: merge or drop repeated details of completed work (Done) first, and preserve goals, user constraints, decision rationale, unresolved errors, remaining verification conditions (Open), and exact names.", briefTokens(brief), target)
	if d := langDirective(brief); d != "" {
		system += "\n\n" + d
	}
	return a.askForBrief(ctx, agent, s, system,
		[]session.Message{{Role: session.RoleUser, Parts: []session.Part{{Kind: session.PartText, Text: brief}}}}, 1, 1)
}

// personsWords is what the person wrote in these messages, joined — the sample the language of the
// brief is chosen from.
func personsWords(msgs []session.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if m.Role != session.RoleUser {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind == session.PartText {
				b.WriteString(p.Text)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// askForBrief is the one model call both briefs go through: the session's provider, the
// configured summariser model when there is one, and the truncation marking every brief needs.
func (a *App) askForBrief(ctx context.Context, agent AgentSpec, s session.Session, system string, msgs []session.Message, part, total int) string {
	prov := a.providerFor(agent)
	if prov == nil {
		// The same guard generate_step grew: a reader-only App has no backend, and dereferencing
		// nil here took the process down. Nothing to summarize on is a failure to report, not a
		// crash.
		a.emitToolProgress(s.ID, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact",
			"compact: no model backend to summarize with, so this fold was skipped")
		return ""
	}
	model := s.Model.Model
	if a.cfg.CompactModel != "" {
		model = a.cfg.CompactModel
	}
	req := port.ChatRequest{
		Model:  model,
		System: system,
		// Tool calls and results flattened to plain text (the caller did it). The request carries
		// no Tools, and a strict backend (Anthropic via a gateway) rejects a message holding
		// tool_use blocks with no tools declared — so every auto-fold on such a route failed
		// silently, forever. The summarizer only needs to READ the conversation; rendered as prose
		// it says the same thing and goes out legally on any backend.
		Messages: msgs,
	}
	stream, err := prov.StreamChat(ctx, req)
	if err != nil {
		// A provider error here is not "nothing to fold" — which is what returning "" tells the
		// caller. Left silent, the caller re-tried the same doomed call every step and the turn
		// died with a raw overflow no one could connect to a failing compaction. Reported, and
		// still returns "" so the caller keeps the history rather than replacing it with nothing.
		a.emitToolProgress(s.ID, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact",
			fmt.Sprintf("compact: the summarizer was refused (%v) — history kept, not folded", err))
		return ""
	}
	text, cut := a.drainBrief(s.ID, part, total, stream)
	if event.CompactionSummaryError(text) {
		a.emitToolProgress(s.ID, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact", "compact: provider returned an error instead of a summary — history kept, not folded")
		return ""
	}
	if cut != nil && !errors.Is(cut, port.ErrStreamCut) {
		a.emitToolProgress(s.ID, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact", "compact: summarizer failed — history kept, not folded")
		return ""
	}
	if cut != nil {
		// This summary BECOMES the session's memory of everything it replaces, so a half-written
		// one silently discards conversation. Report it; the caller still uses what arrived rather
		// than losing the region entirely.
		a.emitToolProgress(s.ID, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact",
			fmt.Sprintf("compact: the summary was CUT OFF after %d chars — %v (the compacted region is summarized incompletely)", len(text), cut))
		// …and say it INSIDE the summary. The line above goes to the operator; the reader who
		// depends on this text is the agent, and for it this paragraph is now the whole of what
		// happened before. Every other truncation in magi marks itself in the artifact it cut —
		// the result cap, the capture head/tail, the evidence block's dropped tail — because a
		// reader cannot ask for what it does not know is missing. This one only told the console.
		text = strings.TrimSpace(text)
		if text != "" {
			text += "\n\n[this summary is INCOMPLETE — the model was cut off while writing it, so " +
				"parts of what it replaces are described nowhere. Treat gaps as unknown rather than " +
				"as nothing having happened; recall_context can re-open the detail by topic.]"
		}
		return text
	}
	return strings.TrimSpace(text)
}

// contextTokens reports the context size: the provider's real prompt_tokens from
// the last turn when available, otherwise a chars/4 estimate. Real counts make
// the meter and compaction trigger accurate.
func (a *App) contextTokens(sid session.SessionID, sys string, msgs []session.Message) int {
	if n := a.realPromptTokens(sid); n > 0 {
		return n
	}
	return estimateTokens(sys, msgs)
}

// toolSpecTokens approximates what the request's tool definitions cost on the wire (≈4 chars/token):
// every name, description and schema travels with EVERY request, ahead of the messages.
func toolSpecTokens(specs []port.ToolSpec) int {
	chars := 0
	for _, t := range specs {
		chars += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	return chars / 4
}

// estimateTokens approximates the token count of a request (≈4 chars/token).
//
// It must count what the WIRE carries, not what the session holds. Reasoning parts are persisted
// every step and rebuilt on replay, but the openai adapter's joinText sends only PartText — so
// counting a reasoning part's Text here inflated the estimate by the bulk of a thinking model's
// output (routinely several times the text), and the trigger takes max(real, estimate). The result
// was a session folded away at 15-20% of real window use, and re-folded on later turns for the
// same phantom reason. Count PartText, tool calls and tool results; skip the reasoning that never
// leaves the machine.
func estimateTokens(sys string, msgs []session.Message) int {
	chars := len(sys)
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind == session.PartText {
				chars += len(p.Text)
			}
			if p.ToolCall != nil {
				chars += len(p.ToolCall.Name) + len(p.ToolCall.Args)
			}
			if p.ToolResult != nil {
				chars += len(p.ToolResult.Content)
			}
		}
	}
	return chars / 4
}

// compactProgressEvery is how often a running summary says how far it has got.
var compactProgressEvery = 2 * time.Second

// compactDoingCall files the fold's notes under their own id, so the fold clears what it said when
// it ends and nothing else's note is wiped by it (the council does the same with its own).
const compactDoingCall = "compact"

// ErrCompactionRunning refuses a manual compaction while another one runs for the session.
var ErrCompactionRunning = fmt.Errorf("a compaction is already running for this session")

// beginCompaction takes the session's compaction lock the moment a compaction starts, and says
// false when one is already running. Two compactions at once (the automatic fold mid-turn and a
// button press in a client) each summarised the same history and each appended a snapshot over a
// region the other was rewriting; one at a time, and the second is refused rather than queued.
func (a *App) beginCompaction(sid session.SessionID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	if st.compacting {
		return false
	}
	st.compacting = true
	st.compactDone = make(chan struct{})
	return true
}

// endCompaction releases what beginCompaction took.
func (a *App) endCompaction(sid session.SessionID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.stateIf(sid); ok {
		st.compacting = false
		if st.compactDone != nil {
			close(st.compactDone)
			st.compactDone = nil
		}
	}
}

// waitCompaction waits for the compaction running for the session to end: true when it has (or
// none was running), false when ctx ended first.
func (a *App) waitCompaction(ctx context.Context, sid session.SessionID) bool {
	a.mu.Lock()
	var done chan struct{}
	if st, ok := a.stateIf(sid); ok {
		done = st.compactDone
	}
	a.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// compactForOverflow is the fold a request refused for size asks for. "Another compaction is
// running" is not "nothing more to fold": it waits for that one (as long as the turn lives), and if
// it folded the log the caller rebuilds the request from it; if it did not, this folds itself.
func (a *App) compactForOverflow(ctx context.Context, s session.Session, agent AgentSpec, actor event.Actor, evs []event.Event) bool {
	for attempt := 0; attempt < 4; attempt++ {
		if a.beginCompaction(s.ID) {
			defer a.endCompaction(s.ID)
			return a.compactNowHeld(ctx, s, agent, actor, evs, 0)
		}
		before := lastCompactionBoundary(evs)
		a.emitToolProgress(s.ID, actor, "", agent.Name, "context too large for the model — waiting for the compaction already running")
		if !a.waitCompaction(ctx, s.ID) {
			return false
		}
		fresh, err := a.store.Read(ctx, s.ID, 0)
		if err != nil {
			return false
		}
		if lastCompactionBoundary(fresh) > before {
			return true // the running compaction folded the log; rebuild from it
		}
		evs = fresh
	}
	return false
}

// drainBrief is drainStream that keeps saying how far it has got. A summary is one long model call
// between steps and nothing else is drawn meanwhile; from outside that looks like a wedged turn.
// Everything it reports is counted: which part of how many, characters received, seconds elapsed.
func (a *App) drainBrief(sid session.SessionID, part, total int, stream <-chan port.ProviderEvent) (string, error) {
	var b strings.Builder
	var cut error
	chars := 0
	started := time.Now()
	say := func() {
		el := time.Since(started)
		a.noteProgress(sid, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compactDoingCall, "compact",
			fmt.Sprintf("compacting the conversation — summary part %d/%d · %d chars received · %ds elapsed", part, total, chars, int(el.Seconds())),
			event.Progress{Done: part - 1, Total: total, Chars: chars, ElapsedMs: el.Milliseconds()})
	}
	say()
	tick := time.NewTicker(compactProgressEvery)
	defer tick.Stop()
	for {
		select {
		case ev, ok := <-stream:
			if !ok {
				return b.String(), cut
			}
			switch ev.Type {
			case port.ProviderText:
				b.WriteString(ev.Text)
				chars += utf8.RuneCountInString(ev.Text)
			case port.ProviderError:
				cut = ev.Err
			}
		case <-tick.C:
			say()
		}
	}
}
