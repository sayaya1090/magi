package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func appendFileTurn(t *testing.T, a *App, sid session.SessionID, prefix, filePath, detail string) {
	t.Helper()
	ctx := context.Background()
	callID := "call-" + prefix
	dCall, _ := json.Marshal(event.PartAppendedData{
		MessageID: prefix + "-a",
		Role:      session.RoleAssistant,
		Part:      callPart(callID, "edit", filePath),
	})
	if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: "agent", ID: "default"}, dCall); err != nil {
		t.Fatalf("append tool call %s: %v", prefix, err)
	}
	dRes, _ := json.Marshal(event.PartAppendedData{
		MessageID: prefix + "-t",
		Role:      session.RoleTool,
		Part:      resultPart(callID, detail),
	})
	if err := a.appendFact(ctx, sid, event.TypePartAppended, event.Actor{Kind: "agent", ID: "default"}, dRes); err != nil {
		t.Fatalf("append tool result %s: %v", prefix, err)
	}
}

func allCompactions(t *testing.T, a *App, sid session.SessionID) []event.CompactionData {
	t.Helper()
	evs, err := a.store.Read(context.Background(), sid, 0)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var out []event.CompactionData
	for _, e := range evs {
		if e.Type != event.TypeCompaction {
			continue
		}
		var d event.CompactionData
		if json.Unmarshal(e.Data, &d) == nil {
			out = append(out, d)
		}
	}
	return out
}

func extractOmissionLines(summary string) []string {
	var lines []string
	for _, line := range strings.Split(summary, "\n") {
		if _, _, ok := parseOmissionMarker(line); ok {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

// TestCompactionBreakdownMeasuresAllFourContributors verifies that each compaction
// records separated sizes for summary body, accumulated recall hints, retained recent
// messages, and fixed prompt overhead, and surfaces them via ContextStateOf/ContextView.
func TestCompactionBreakdownMeasuresAllFourContributors(t *testing.T) {
	llm := &condenseLLM{condense: ""}
	a, sid := condenseApp(t, llm)
	ctx := context.Background()

	// Round 1: touch alpha.go with mixed Korean/English turns.
	appendFileTurn(t, a, sid, "r1", "internal/app/alpha.go", "alpha original implementation details for recall")
	for i := 1; i <= 10; i++ {
		spoke(t, a, sid, fmt.Sprintf("r1-%d", i), fmt.Sprintf("한글과 English 혼합 대화 %d — internal/app/alpha.go 확인", i))
	}
	llm.fold = strings.Join([]string{
		"1. Request — 반복 압축 시 항목별 점유량 측정",
		"2. Decisions — 기존 JSONL 이벤트 호환 유지",
		"3. Done",
		"- internal/app/alpha.go 초기 구조 점검 완료",
		"4. Open",
		"- 남은 검증 조건: go test ./internal/app 통과 필요",
		"5. Names",
		"- internal/app/alpha.go, CompactionBreakdown",
	}, "\n")
	if !foldNow(t, a, sid) {
		t.Fatal("round 1 fold did not happen")
	}

	// Round 2: touch beta.go and gamma.go so recall hints grow independently.
	appendFileTurn(t, a, sid, "r2b", "internal/app/beta.go", "beta implementation details")
	appendFileTurn(t, a, sid, "r2g", "internal/app/gamma.go", "gamma implementation details")
	for i := 1; i <= 10; i++ {
		spoke(t, a, sid, fmt.Sprintf("r2-%d", i), fmt.Sprintf("round 2 recent context payload %d "+strings.Repeat("x", 80), i))
	}
	llm.fold = strings.Join([]string{
		"3. Done",
		"- internal/app/beta.go, internal/app/gamma.go 검사 완료",
	}, "\n")
	if !foldNow(t, a, sid) {
		t.Fatal("round 2 fold did not happen")
	}

	comps := allCompactions(t, a, sid)
	if len(comps) != 2 {
		t.Fatalf("got %d compactions, want 2", len(comps))
	}
	bd1, bd2 := comps[0].Breakdown, comps[1].Breakdown
	if bd1 == nil || bd2 == nil {
		t.Fatalf("expected Breakdown on all compactions: bd1=%v bd2=%v", bd1, bd2)
	}
	for i, c := range comps {
		bd := c.Breakdown
		if bd.Summary <= 0 || bd.RecallHint <= 0 || bd.Recent <= 0 || bd.Fixed <= 0 {
			t.Fatalf("round %d breakdown has non-positive component: %+v", i+1, bd)
		}
		if bd.BriefTokens <= 0 || bd.BriefCap != 320 {
			t.Fatalf("round %d brief tokens/cap unexpected: %+v", i+1, bd)
		}
		sum := bd.Summary + bd.RecallHint + bd.Recent
		diff := c.TokensAfter - sum
		if diff < -4 || diff > 4 {
			t.Fatalf("round %d TokensAfter=%d diverges from summary(%d)+recall(%d)+recent(%d)=%d",
				i+1, c.TokensAfter, bd.Summary, bd.RecallHint, bd.Recent, sum)
		}
	}
	if bd2.RecallHint <= bd1.RecallHint {
		t.Fatalf("expected accumulated RecallHint to grow when new shards are added: r1=%d r2=%d", bd1.RecallHint, bd2.RecallHint)
	}

	st, err := a.ContextStateOf(ctx, sid)
	if err != nil {
		t.Fatalf("ContextStateOf: %v", err)
	}
	if st.LastBreakdown == nil || *st.LastBreakdown != *bd2 {
		t.Fatalf("ContextState.LastBreakdown = %+v, want %+v", st.LastBreakdown, bd2)
	}
	view, err := a.ContextView(ctx, sid)
	if err != nil {
		t.Fatalf("ContextView: %v", err)
	}
	for _, want := range []string{"last breakdown:", "summary", "recall", "recent", "fixed", "brief"} {
		if !strings.Contains(view, want) {
			t.Fatalf("ContextView missing %q:\n%s", want, view)
		}
	}
}

// TestRepeatedBilingualSessionTracksBreakdownAndSuppressesCondenseRetries runs a
// 5-round Korean+English long session comparing per-component breakdown and condense
// retry counts when completed Done work accumulates vs when condense fails.
func TestRepeatedBilingualSessionTracksBreakdownAndSuppressesCondenseRetries(t *testing.T) {
	// Scenario A: structured bilingual briefs where completed Done items keep growing.
	// Deterministic Done trimming keeps the brief within cap with 0 LLM condense calls.
	llmStructured := &condenseLLM{condense: "SHOULD_NOT_BE_CALLED"}
	a, sid := condenseApp(t, llmStructured)

	for round := 1; round <= 5; round++ {
		fpath := fmt.Sprintf("internal/app/mod_%d.go", round)
		appendFileTurn(t, a, sid, fmt.Sprintf("b%d", round), fpath, fmt.Sprintf("round %d detailed diff for %s", round, fpath))
		for i := 1; i <= 10; i++ {
			spoke(t, a, sid, fmt.Sprintf("b%d-%d", round, i), fmt.Sprintf("라운드 %d 작업 진행 %d (%s)", round, i, fpath))
		}
		var brief string
		if round == 1 {
			brief = strings.Join([]string{
				"1. 요청 (Request)",
				"- 반복 압축 시 예산 초과 원인 측정과 완료 이력 축소 구현 (사용자 제약: NERV 서버 수정 금지)",
				"2. 결정 (Decisions)",
				"- 결정 근거: 임의 절단 대신 완료 이력부터 축소하고 회상 토픽을 유지해 진행 조건 손실을 방지",
				"3. 완료 (Done)",
				fmt.Sprintf("- %s 구현 완료 및 기존 테스트 확인 완료 (반복 설명 구간 %s)", fpath, strings.Repeat("완료처리 ", 15)),
				"4. 미해결 (Open)",
				"- 미해결 오류: TestLongSessionEdge 실패 원인 추적 필요",
				"- 남은 검증 조건: gofmt, go vet, go test ./internal/app 전체 통과",
				"5. 이름 (Names)",
				"- briefCapTokens, condenseIfItShrinks, ee440477c",
			}, "\n")
		} else {
			brief = strings.Join([]string{
				"3. 완료 (Done)",
				fmt.Sprintf("- %s 편집 및 단위 테스트 통과 완료 (%s)", fpath, strings.Repeat("완료로그 ", 18)),
				"- 기존 린트 정리 및 포맷 확인 완료",
			}, "\n")
		}
		llmStructured.fold = brief
		if !foldNow(t, a, sid) {
			t.Fatalf("structured round %d fold did not happen", round)
		}
	}

	comps := allCompactions(t, a, sid)
	if len(comps) != 5 {
		t.Fatalf("got %d compactions, want 5", len(comps))
	}
	if llmStructured.condensed != 0 {
		t.Fatalf("expected 0 LLM condense retries when deterministic Done trimming fits cap, got %d", llmStructured.condensed)
	}
	last := comps[len(comps)-1]
	if last.Breakdown == nil {
		t.Fatal("missing breakdown on final compaction")
	}
	if last.Breakdown.BriefTokens > last.Breakdown.BriefCap {
		t.Fatalf("expected bilingual running brief to stay within cap after Done trimming: %d > %d\n%s",
			last.Breakdown.BriefTokens, last.Breakdown.BriefCap, last.Summary)
	}
	if last.Breakdown.RecallHint <= comps[0].Breakdown.RecallHint {
		t.Fatalf("expected RecallHint growth to be visible separately: r1=%d r5=%d",
			comps[0].Breakdown.RecallHint, last.Breakdown.RecallHint)
	}
	// Every protected requirement, constraint, rationale, unresolved error, verification condition, and exact name must survive all 5 folds.
	for _, mustKeep := range []string{
		"사용자 제약: NERV 서버 수정 금지",
		"결정 근거: 임의 절단 대신 완료 이력부터 축소",
		"미해결 오류: TestLongSessionEdge",
		"남은 검증 조건: gofmt, go vet, go test ./internal/app",
		"briefCapTokens, condenseIfItShrinks, ee440477c",
	} {
		if !strings.Contains(last.Summary, mustKeep) {
			t.Fatalf("protected content %q was lost after 5 bilingual folds:\n%s", mustKeep, last.Summary)
		}
	}
	// Repeated omission markers must coalesce into a single note, never stack.
	if markers := extractOmissionLines(last.Summary); len(markers) != 1 {
		t.Fatalf("expected exactly 1 coalesced omission marker after 5 folds, got %d: %v\n%s", len(markers), markers, last.Summary)
	}
}

// TestDeduplicatesRepeatedCompletedHistoryAcrossFolds ensures identical completed Done
// entries repeated across folds are deduplicated first (keeping the latest occurrence)
// before collapsing unique items or calling the condense model.
func TestDeduplicatesRepeatedCompletedHistoryAcrossFolds(t *testing.T) {
	llm := &condenseLLM{condense: "SHOULD_NOT_BE_CALLED"}
	a, sid := condenseApp(t, llm)

	dupKo := "- internal/app/compact.go 리팩터링 및 포맷 정리 완료 — 상세 로그 생략 가능 " + strings.Repeat("완료 ", 20)
	dupEn := "- Updated internal/app/compact.go helpers and confirmed build green " + strings.Repeat("done ", 25)

	// Repeat the exact same completed entries (with minor bullet/punctuation drift) across 4 folds.
	for round := 1; round <= 4; round++ {
		bulletKo := dupKo
		bulletEn := dupEn
		if round%2 == 0 {
			bulletKo = "* " + strings.TrimPrefix(dupKo, "- ") + "."
			bulletEn = "* " + strings.TrimPrefix(dupEn, "- ") + "."
		}
		foldWith(t, a, sid, llm, fmt.Sprintf("d%d", round), strings.Join([]string{
			"1. Request",
			"- Keep compact.go dedup clean",
			"3. Done",
			bulletKo,
			bulletEn,
			"4. Open",
			"- Remaining verification: run race detector",
		}, "\n"))
	}

	if llm.condensed != 0 {
		t.Fatalf("deduplication should have kept brief within cap without condense calls, got %d", llm.condensed)
	}
	d, _ := lastCompaction(t, a, sid)
	if got := strings.Count(d.Summary, "internal/app/compact.go 리팩터링"); got > 1 {
		t.Fatalf("duplicate Korean completed item survived (%d copies):\n%s", got, d.Summary)
	}
	if got := strings.Count(d.Summary, "Updated internal/app/compact.go helpers"); got > 1 {
		t.Fatalf("duplicate English completed item survived (%d copies):\n%s", got, d.Summary)
	}
	if !strings.Contains(d.Summary, "Remaining verification: run race detector") {
		t.Fatalf("open verification condition lost:\n%s", d.Summary)
	}
}

// TestCondenseFailureEmptyAndNonShrinkingKeepBackoffAndTrimDone verifies that:
// 1) empty condense response records backoff so subsequent folds do not hammer the model,
// 2) non-shrinking condense response preserves backoff while still trimming completed Done items.
func TestCondenseFailureEmptyAndNonShrinkingKeepBackoffAndTrimDone(t *testing.T) {
	t.Run("empty condense response activates retry backoff", func(t *testing.T) {
		llm := &condenseLLM{condense: ""}
		a, sid := condenseApp(t, llm)

		// Exceed briefCap (320 tokens) with unclassified text so condense is attempted.
		foldWith(t, a, sid, llm, "e1", strings.Repeat("A", 1000))
		foldWith(t, a, sid, llm, "e2", strings.Repeat("B", 1000)) // ~500 tok -> empty condense #1
		if llm.condensed != 1 {
			t.Fatalf("expected 1 condense attempt on first cap breach, got %d", llm.condensed)
		}
		foldWith(t, a, sid, llm, "e3", strings.Repeat("C", 60)) // +3% growth -> suppressed
		if llm.condensed != 1 {
			t.Fatalf("empty condense failure was retried before growth threshold: %d calls", llm.condensed)
		}
		foldWith(t, a, sid, llm, "e4", strings.Repeat("D", 1000)) // +50% growth -> allowed
		if llm.condensed != 2 {
			t.Fatalf("expected retry once brief grew past threshold, got %d calls", llm.condensed)
		}
	})

	t.Run("non-shrinking condense keeps Done-trimmed brief and backoff", func(t *testing.T) {
		llm := &condenseLLM{condense: strings.Repeat("Z", 2600)} // non-shrinking (>70%)
		a, sid := condenseApp(t, llm)

		// Build an over-cap brief containing BOTH trimmable Done items and large protected Open items.
		openBlock := "- 미해결 오류: " + strings.TrimSpace(strings.Repeat("오류상세 ", 100))
		doneOld := "- 이전 완료 작업: " + strings.Repeat("이미끝난작업 ", 40)
		foldWith(t, a, sid, llm, "n1", strings.Join([]string{
			"1. Request",
			"- Maintain retry protection",
			"3. Done",
			doneOld,
			"4. Open",
			openBlock,
		}, "\n"))
		if llm.condensed != 1 {
			t.Fatalf("expected 1 condense call when protected Open exceeds cap, got %d", llm.condensed)
		}
		d1, _ := lastCompaction(t, a, sid)
		if strings.Contains(d1.Summary, "ZZZZ") {
			t.Fatal("non-shrinking condense output was wrongly adopted")
		}
		if strings.Contains(d1.Summary, "이미끝난작업") {
			t.Fatalf("old completed Done item should have been trimmed before/despite condense failure:\n%s", d1.Summary)
		}
		if !strings.Contains(d1.Summary, openBlock) {
			t.Fatalf("protected Open item must remain verbatim:\n%s", d1.Summary)
		}

		// Next fold adds only a tiny Done note -> trimmed away, size stays below 1.25x failed size -> no retry.
		foldWith(t, a, sid, llm, "n2", "3. Done\n- 사소한 완료 항목 추가됨")
		if llm.condensed != 1 {
			t.Fatalf("backoff failed to suppress retry after small fold: %d calls", llm.condensed)
		}
	})
}

// TestOverBudgetUnfinishedItemsAreNeverArbitrarilyTruncated verifies that when
// unfinished/protected sections alone exceed briefCap and condensing fails,
// MAGI trims completed items first and NEVER arbitrarily truncates goals, constraints,
// decision rationale, unresolved errors, remaining verification conditions, or misfiled
// protected items under Done.
func TestOverBudgetUnfinishedItemsAreNeverArbitrarilyTruncated(t *testing.T) {
	llm := &condenseLLM{condense: ""} // condense unavailable
	a, sid := condenseApp(t, llm)

	reqConstraint := "- 사용자 제약: 기존 JSONL 이벤트 포맷을 절대 깨지 말 것 (compat-v1)"
	decRationale := "- 결정 근거: KV 캐시 무효화를 피하기 위해 선제 접기(CASE-227)는 범위에서 제외함"
	openErr1 := "- 미해결 오류 #1: " + strings.TrimSpace(strings.Repeat("race_detector_stack_trace_entry ", 15))
	openErr2 := "- Unresolved error #2: " + strings.TrimSpace(strings.Repeat("windows_cross_build_failure_detail ", 15))
	openVerify := "- 남은 검증 조건: go test -race ./internal/app && go vet ./... (MUST-END-INTACT-MARKER)"
	misfiledProtectedDone := "- internal/app/x.go 수정 시도했으나 미해결 상태이며 검증 필요: 재확인 대상"
	ordinaryDone1 := "- old_step_1.go 정리 완료 " + strings.Repeat("completed_detail ", 12)
	ordinaryDone2 := "- old_step_2.go 주석 정리 완료 " + strings.Repeat("completed_detail ", 12)
	names := "- BriefCapTokens, CompactionBreakdown, MUST-END-INTACT-MARKER"

	foldWith(t, a, sid, llm, "u1", strings.Join([]string{
		"1. Request",
		reqConstraint,
		"2. Decisions",
		decRationale,
		"3. Done",
		ordinaryDone1,
		ordinaryDone2,
		misfiledProtectedDone,
		"4. Open",
		openErr1,
		openErr2,
		openVerify,
		"5. Names",
		names,
	}, "\n"))

	d, ok := lastCompaction(t, a, sid)
	if !ok {
		t.Fatal("expected compaction event")
	}
	if d.Breakdown == nil || d.Breakdown.BriefTokens <= d.Breakdown.BriefCap {
		t.Fatalf("expected protected unfinished items to exceed brief cap: %+v", d.Breakdown)
	}
	if strings.Contains(d.Summary, "old_step_1.go") || strings.Contains(d.Summary, "old_step_2.go") {
		t.Fatalf("ordinary completed Done items should have been collapsed first:\n%s", d.Summary)
	}
	for _, protected := range []string{
		reqConstraint,
		decRationale,
		openErr1,
		openErr2,
		openVerify,
		misfiledProtectedDone,
		names,
	} {
		if !strings.Contains(d.Summary, protected) {
			t.Fatalf("protected item was truncated or dropped:\nwant: %s\ngot:\n%s", protected, d.Summary)
		}
	}
}

// TestCollapsedDoneRecallLinksResolveViaRecallContext verifies that every recall_context
// topic cited in collapsed-history omission notes points to a real indexed shard that
// resolves cleanly through recallContext, and never cites unindexed/hallucinated paths.
func TestCollapsedDoneRecallLinksResolveViaRecallContext(t *testing.T) {
	llm := &condenseLLM{condense: ""}
	a, sid := condenseApp(t, llm)
	ctx := context.Background()

	// Round 1: real file edits on alpha.go and beta.go.
	appendFileTurn(t, a, sid, "rc1a", "internal/app/alpha.go", "ALPHA_VERBATIM_RECALL_PAYLOAD_101")
	appendFileTurn(t, a, sid, "rc1b", "internal/app/beta.go", "BETA_VERBATIM_RECALL_PAYLOAD_202")
	for i := 1; i <= 10; i++ {
		spoke(t, a, sid, fmt.Sprintf("rc1-%d", i), fmt.Sprintf("turn %d working on alpha and beta", i))
	}
	llm.fold = strings.Join([]string{
		"1. Request",
		"- Keep recall links valid across repeated compactions",
		"3. Done",
		"- internal/app/alpha.go 수정 및 검증 완료 " + strings.Repeat("세부설명 ", 30),
		"- ghost/unindexed.go 언급됨 완료 " + strings.Repeat("미인덱스설명 ", 30),
		"- internal/app/beta.go 정리 완료 " + strings.Repeat("추가설명 ", 30),
		"4. Open",
		"- 남은 검증 조건: recall_context 링크 확인",
	}, "\n")
	if !foldNow(t, a, sid) {
		t.Fatal("round 1 fold failed")
	}

	// Round 2: another real file edit on gamma.go and another big Done item so omission notes coalesce.
	appendFileTurn(t, a, sid, "rc2g", "internal/app/gamma.go", "GAMMA_VERBATIM_RECALL_PAYLOAD_303")
	for i := 1; i <= 10; i++ {
		spoke(t, a, sid, fmt.Sprintf("rc2-%d", i), fmt.Sprintf("turn %d working on gamma", i))
	}
	llm.fold = strings.Join([]string{
		"3. Done",
		"- internal/app/gamma.go 정리 완료 " + strings.Repeat("감마설명 ", 40),
	}, "\n")
	if !foldNow(t, a, sid) {
		t.Fatal("round 2 fold failed")
	}

	d, ok := lastCompaction(t, a, sid)
	if !ok {
		t.Fatal("expected compaction event")
	}
	markers := extractOmissionLines(d.Summary)
	if len(markers) != 1 {
		t.Fatalf("expected 1 coalesced omission marker, got %d: %v\n%s", len(markers), markers, d.Summary)
	}
	if strings.Contains(markers[0], "ghost/unindexed.go") {
		t.Fatalf("omission marker must never cite an unindexed path: %s", markers[0])
	}
	count, cited, ok := parseOmissionMarker(markers[0])
	if !ok || count < 2 || len(cited) == 0 {
		t.Fatalf("unexpected omission marker parse: ok=%v count=%d cited=%v line=%q", ok, count, cited, markers[0])
	}

	for _, topic := range cited {
		got, err := a.recallContext(ctx, sid, topic, nil)
		if err != nil {
			t.Fatalf("recallContext(%q) returned error: %v", topic, err)
		}
		for _, bad := range []string{"No topic matched", "matched more than one topic", "could not be rebuilt", "Nothing has been compacted"} {
			if strings.Contains(got, bad) {
				t.Fatalf("cited recall topic %q failed to resolve (%s):\n%s", topic, bad, got)
			}
		}
	}

	// Verify the recalled content for alpha.go actually recovers the original tool payload.
	alphaRecalled, err := a.recallContext(ctx, sid, "internal/app/alpha.go", nil)
	if err != nil || !strings.Contains(alphaRecalled, "ALPHA_VERBATIM_RECALL_PAYLOAD_101") {
		t.Fatalf("expected alpha.go recall to recover original payload, err=%v got=%q", err, alphaRecalled)
	}
}
