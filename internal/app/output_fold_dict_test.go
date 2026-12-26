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
	"github.com/sayaya1090/magi/internal/core/session"
)

func findToolResultText(msgs []session.Message, callID string) (string, bool) {
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.ToolResult != nil && p.ToolResult.CallID == callID {
				return resultBodyText(p.ToolResult), true
			}
		}
	}
	return "", false
}

// (a) used 전/후 투영 동작 및 프리픽스 안정성
func TestUsedResultFoldingBeforeAfterAndPrefixStability(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	big1 := strings.Repeat("alpha line payload\n", 400) // > previewThreshold
	small1 := "tiny summary output\n"                   // <= previewThreshold
	big2 := strings.Repeat("beta build output\n", 400)

	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c1", "read", `{"path":"a.go"}`))
	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c_small", "read", `{"path":"b.go"}`))
	r1 := resultPart("c1", big1)
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, r1)
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, resultPart("c_small", small1))

	tc := turnCtx{s: s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	evs, _ := a.store.Read(ctx, sid, 0)
	req1, _ := a.buildStepRequest(ctx, tc, evs, 1, 0)
	got1, ok := findToolResultText(req1.Messages, "c1")
	if !ok || got1 != big1 {
		t.Fatalf("before used: c1 must stay verbatim, got len=%d want %d", len(got1), len(big1))
	}
	gotSmall, ok := findToolResultText(req1.Messages, "c_small")
	if !ok || gotSmall != small1 {
		t.Fatalf("before used: small result must stay verbatim, got %q", gotSmall)
	}

	// Model consumes c1 & c_small and issues c2.
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "read both files"})
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, callPart("c2", "bash", `{"command":"go test"}`))
	a.appendPart(ctx, sid, actor, "t2", session.RoleTool, resultPart("c2", big2))

	evs, _ = a.store.Read(ctx, sid, 0)
	req2, _ := a.buildStepRequest(ctx, tc, evs, 2, 0)
	stub1Step2, ok := findToolResultText(req2.Messages, "c1")
	if !ok || !strings.Contains(stub1Step2, "Tool result folded after use") || !strings.Contains(stub1Step2, outputTopic(r1.ToolResult)) || strings.Contains(stub1Step2, "alpha line payload") {
		t.Fatalf("after used: expected folded stub with recall link for c1, got %q", stub1Step2)
	}
	if gotSmall2, _ := findToolResultText(req2.Messages, "c_small"); gotSmall2 != small1 {
		t.Fatalf("small result must remain verbatim even after used, got %q", gotSmall2)
	}
	if got2, _ := findToolResultText(req2.Messages, "c2"); got2 != big2 {
		t.Fatalf("unread c2 must remain verbatim before used, got len=%d want %d", len(got2), len(big2))
	}

	// Model responds again -> c1 stub must remain byte-identical (prefix KV cache stability), c2 folds.
	a.appendPart(ctx, sid, actor, "a3", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "tests analyzed"})
	evs, _ = a.store.Read(ctx, sid, 0)
	req3, _ := a.buildStepRequest(ctx, tc, evs, 3, 0)
	stub1Step3, _ := findToolResultText(req3.Messages, "c1")
	if stub1Step3 != stub1Step2 {
		t.Fatalf("folded stub drifted across steps:\nstep2: %q\nstep3: %q", stub1Step2, stub1Step3)
	}
	stub2Step3, _ := findToolResultText(req3.Messages, "c2")
	if !strings.Contains(stub2Step3, "Tool result folded after use") || strings.Contains(stub2Step3, "beta build output") {
		t.Fatalf("c2 should fold after step 3 assistant response, got %q", stub2Step3)
	}
	// Canonical event log must remain completely un-mutated.
	if whole1, _ := findToolResultText(reconstructWhole(evs), "c1"); whole1 != big1 {
		t.Fatalf("canonical event log lost original c1")
	}
	// preserveContext agent must keep originals un-folded.
	tcPreserve := turnCtx{s: s, agent: AgentSpec{Name: "keep", preserveContext: true}, runStart: time.Now(), guard: newRunGuard(nil)}
	reqPreserve, _ := a.buildStepRequest(ctx, tcPreserve, evs, 3, 0)
	if gotPreserve, _ := findToolResultText(reqPreserve.Messages, "c1"); gotPreserve != big1 {
		t.Fatalf("preserveContext agent must not fold used results")
	}
}

// (b) capToolResult 초과 원문의 딕셔너리 #L/#find 위치 회상
func TestOversizedCapToolResultActiveDictRecallLinesAndFind(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	var sb strings.Builder
	for i := 1; i <= 3000; i++ {
		if i == 2500 {
			fmt.Fprintf(&sb, "line %04d: UNIQUE_NEEDLE_2500 past_cap_tail\n", i)
		} else {
			fmt.Fprintf(&sb, "line %04d: padding content for oversized tool output\n", i)
		}
	}
	fullText := sb.String()
	raw, _ := json.Marshal(fullText)
	if len(raw) <= toolResultCap {
		t.Fatalf("precondition: raw size %d must exceed toolResultCap %d", len(raw), toolResultCap)
	}

	capped := a.capAndStoreToolResult(sid, "read", "c_big", raw)
	if len(capped) > toolResultCap || !json.Valid(capped) {
		t.Fatalf("capped payload must be valid JSON <= cap, got len=%d", len(capped))
	}
	cappedText := decodeRawToolContent(capped)
	if strings.Contains(cappedText, "UNIQUE_NEEDLE_2500") {
		t.Fatal("precondition: needle at line 2500 should be beyond the 64 KiB cap")
	}
	topic, totalBytes, totalLines, ok := extractCappedMeta(cappedText)
	if !ok || topic == "" || totalBytes != len(fullText) || totalLines != 3000 {
		t.Fatalf("missing capped metadata in marker: ok=%v topic=%q bytes=%d lines=%d", ok, topic, totalBytes, totalLines)
	}

	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c_big", "read", `{"path":"big.log"}`))
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, session.Part{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "c_big", Content: capped}})

	guard := newRunGuard(nil)
	// #Lstart-end recalls past-cap lines directly from harness active dictionary.
	gotLines, err := a.recallContext(ctx, sid, topic+"#L2499-2501", guard)
	if err != nil || !strings.Contains(gotLines, "2500 | line 2500: UNIQUE_NEEDLE_2500") || !strings.Contains(gotLines, "2499 |") || !strings.Contains(gotLines, "2501 |") {
		t.Fatalf("#L recall failed: err=%v got=%q", err, gotLines)
	}
	// #find=literal recalls matching line with +-1 line context.
	gotFind, err := a.recallContext(ctx, sid, topic+"#find=UNIQUE_NEEDLE_2500", guard)
	if err != nil || !strings.Contains(gotFind, "2499 |") || !strings.Contains(gotFind, "2500 | line 2500: UNIQUE_NEEDLE_2500") || !strings.Contains(gotFind, "2501 |") || !strings.Contains(gotFind, "[1 matching lines]") {
		t.Fatalf("#find recall failed: err=%v got=%q", err, gotFind)
	}
	// Full recall without selector on capped output stays bounded and advises #L/#find.
	gotFull, err := a.recallContext(ctx, sid, topic, guard)
	if err != nil || len(gotFull) > recallRenderCap+512 || !strings.Contains(gotFull, "#Lstart-end") {
		t.Fatalf("full recall on capped output should stay bounded: err=%v len=%d", err, len(gotFull))
	}

	// After used, the folded stub must reuse the EXACT SAME pre-cap topic and total stats.
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "checked big log"})
	evs, _ := a.store.Read(ctx, sid, 0)
	tc := turnCtx{s: s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	req, _ := a.buildStepRequest(ctx, tc, evs, 2, 0)
	stub, _ := findToolResultText(req.Messages, "c_big")
	if !strings.Contains(stub, topic) || !strings.Contains(stub, fmt.Sprintf("%d bytes, %d lines", len(fullText), 3000)) {
		t.Fatalf("folded stub for capped output lost pre-cap topic/stats: %q", stub)
	}

	// Structured JSON > toolResultCap also gets stored and searchable via #find=.
	rows := make([]map[string]string, 2500)
	for i := range rows {
		rows[i] = map[string]string{"id": fmt.Sprintf("row-%04d", i), "val": "payload"}
	}
	rows[2200]["val"] = "STRUCTURED_NEEDLE_2200"
	structRaw, _ := json.Marshal(rows)
	structCapped := a.capAndStoreToolResult(sid, "glob", "c_struct", structRaw)
	sTopic, _, _, sOK := extractCappedMeta(decodeRawToolContent(structCapped))
	if !sOK || sTopic == "" {
		t.Fatalf("structured capped output missing topic link: %s", string(structCapped))
	}
	gotStruct, err := a.recallContext(ctx, sid, sTopic+"#find=STRUCTURED_NEEDLE_2200", newRunGuard(nil))
	if err != nil || !strings.Contains(gotStruct, "STRUCTURED_NEEDLE_2200") {
		t.Fatalf("structured #find recall failed: err=%v got=%q", err, gotStruct)
	}
}

// (c) 압축(TypeCompaction) 및 체크포인트 교체(TypeCheckpointContext Replace) 연동 GC
func TestOutputDictGCOnCompactionAndCheckpointReplace(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	raw1, _ := json.Marshal(strings.Repeat("old-oversized-line\n", 4000))
	raw2, _ := json.Marshal(strings.Repeat("new-oversized-line\n", 4000))
	cap1 := a.capAndStoreToolResult(sid, "read", "c1", raw1)
	cap2 := a.capAndStoreToolResult(sid, "read", "c2", raw2)
	topic1, _, _, _ := extractCappedMeta(decodeRawToolContent(cap1))
	topic2, _, _, _ := extractCappedMeta(decodeRawToolContent(cap2))

	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c1", "read", `{}`))
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, session.Part{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "c1", Content: cap1}})
	evsMid, _ := a.store.Read(ctx, sid, 0)
	boundarySeq := evsMid[len(evsMid)-1].Seq

	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, callPart("c2", "read", `{}`))
	a.appendPart(ctx, sid, actor, "t2", session.RoleTool, session.Part{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "c2", Content: cap2}})
	evsBeforeCompact, _ := a.store.Read(ctx, sid, 0)

	// Both entries live before compaction.
	if _, ok := a.lookupOutputDict(sid, topic1); !ok {
		t.Fatal("topic1 should exist before compaction")
	}
	if _, ok := a.lookupOutputDict(sid, topic2); !ok {
		t.Fatal("topic2 should exist before compaction")
	}

	// Compaction drops c1 (<= boundarySeq) and keeps c2 (> boundarySeq).
	compData := event.CompactionData{Summary: "summarized old turn without link", ReplacesUpToSeq: boundarySeq}
	compJSON, _ := json.Marshal(compData)
	if err := a.appendFact(ctx, sid, event.TypeCompaction, event.Actor{Kind: event.ActorSystem, ID: "compact"}, compJSON); err != nil {
		t.Fatal(err)
	}
	a.gcOutputDictAfterCompaction(sid, evsBeforeCompact, compData)

	if _, ok := a.lookupOutputDict(sid, topic1); ok {
		t.Fatal("topic1 should be GCed after compaction dropped its message")
	}
	if _, ok := a.lookupOutputDict(sid, topic2); !ok {
		t.Fatal("topic2 still in active window should be preserved after compaction")
	}

	// Checkpoint replacement drops topic2 and keeps only topic3 referenced in replacement messages.
	raw3, _ := json.Marshal(strings.Repeat("branch-oversized-line\n", 4000))
	cap3 := a.capAndStoreToolResult(sid, "bash", "c3", raw3)
	topic3, _, _, _ := extractCappedMeta(decodeRawToolContent(cap3))
	replacementMsgs := []session.Message{{
		ID: "cp1", Role: session.RoleAssistant,
		Parts: []session.Part{{Kind: session.PartText, Text: "continuing with " + topic3}},
	}}
	cpBody, _ := json.Marshal(event.CheckpointContextData{Messages: replacementMsgs, SourceSession: "child-1", Replace: true})
	if err := a.appendFact(ctx, sid, event.TypeCheckpointContext, event.Actor{Kind: event.ActorSystem, ID: "checkpoint"}, cpBody); err != nil {
		t.Fatal(err)
	}
	evsAfterCP, _ := a.store.Read(ctx, sid, 0)
	a.gcOutputDictIfBoundaryChanged(sid, evsAfterCP, reconstruct(evsAfterCP))

	if _, ok := a.lookupOutputDict(sid, topic2); ok {
		t.Fatal("topic2 should be GCed after checkpoint replacement dropped it")
	}
	if _, ok := a.lookupOutputDict(sid, topic3); !ok {
		t.Fatal("topic3 still referenced in checkpoint replacement must be preserved")
	}
}

// (d) 딕셔너리 미스 시 세션 로그 정본 폴백 및 만료된 초대형 원문 안전 폴백
func TestRecallOutputFallbackOnDictMiss(t *testing.T) {
	storeDir := t.TempDir()
	st, err := jsonl.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	a1 := &App{store: st, bus: bus.New(), tools: builtin.Default(), states: map[session.SessionID]*sessionState{}}
	ctx := context.Background()
	sid := session.SessionID("s-fallback")
	cd, _ := json.Marshal(event.SessionCreatedData{Agent: "main"})
	a1.appendFact(ctx, sid, event.TypeSessionCreated, event.Actor{Kind: event.ActorSystem, ID: "app"}, cd)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	// 1) Normal non-capped large output logged to disk.
	normalBody := strings.Repeat("normal line\n", 400) + "TARGET_LOG_LINE\n" + strings.Repeat("tail\n", 200)
	normalPart := resultPart("c_norm", normalBody)
	normalTopic := outputTopic(normalPart.ToolResult)
	a1.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c_norm", "read", `{}`))
	a1.appendPart(ctx, sid, actor, "t1", session.RoleTool, normalPart)

	// 2) Oversized capped output stored in a1 memory and capped prefix logged to disk.
	bigRaw, _ := json.Marshal(strings.Repeat("oversized row\n", 5500))
	bigCapped := a1.capAndStoreToolResult(sid, "bash", "c_cap", bigRaw)
	bigTopic, _, _, ok := extractCappedMeta(decodeRawToolContent(bigCapped))
	if !ok {
		t.Fatal("expected capped topic")
	}
	a1.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, callPart("c_cap", "bash", `{}`))
	a1.appendPart(ctx, sid, actor, "t2", session.RoleTool, session.Part{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "c_cap", Content: bigCapped}})

	// Simulate process restart: brand-new App with empty outputDict reading the same JSONL store.
	aRestart := &App{store: st, bus: bus.New(), tools: builtin.Default(), states: map[session.SessionID]*sessionState{}}
	// Normal output must fall back seamlessly to canonical session log for both full and #find/#L recall.
	gotNorm, err := aRestart.recallContext(ctx, sid, normalTopic+"#find=TARGET_LOG_LINE", newRunGuard(nil))
	if err != nil || !strings.Contains(gotNorm, "401 | TARGET_LOG_LINE") {
		t.Fatalf("session log fallback failed: err=%v got=%q", err, gotNorm)
	}
	gotNormFull, err := aRestart.recallContext(ctx, sid, normalTopic, newRunGuard(nil))
	if err != nil || gotNormFull != normalBody {
		t.Fatalf("session log full fallback mismatch: err=%v len=%d", err, len(gotNormFull))
	}

	// Expired oversized capped output must return safe re-run guidance (no error/crash).
	gotExpired, err := aRestart.recallContext(ctx, sid, bigTopic+"#L5000-5005", newRunGuard(nil))
	if err != nil || !strings.Contains(gotExpired, "expired from memory") || !strings.Contains(gotExpired, "re-run") {
		t.Fatalf("expected safe re-run fallback for expired oversized output: err=%v got=%q", err, gotExpired)
	}

	// Unknown topic must still return an error (cross-session isolation).
	if _, err := aRestart.recallContext(ctx, sid, "output-000000000000000000000000", newRunGuard(nil)); err == nil {
		t.Fatal("unknown topic must return an error")
	}
}

// (e) 카운슬 councilPrefix / turnToolEvidence 정본 비접기 회귀 테스트
func TestCouncilReceivesCanonicalUnfoldedResultsAndRecallExcerpts(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	promptData, _ := json.Marshal(event.PromptSubmittedData{MessageID: "u1", Parts: []session.Part{{Kind: session.PartText, Text: "verify build"}}})
	a.appendFact(ctx, sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorUser, ID: "user"}, promptData)

	canonicalBody := "CANONICAL_EVIDENCE_HEAD_12345\n" + strings.Repeat("ok test line\n", 450) + "PASS all checks\n"
	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, callPart("c1", "bash", `{"command":"go test ./..."}`))
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, resultPart("c1", canonicalBody))

	// Assistant consumes c1 and calls recall_context; recalled excerpt is also recorded as PartToolResult.
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "checking details"})
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, callPart("c2", "recall_context", `{"topic":"output-test#L1-5"}`))
	a.appendPart(ctx, sid, actor, "t2", session.RoleTool, resultPart("c2", "1 | RECALLED_EXCERPT_EVIDENCE_67890\n"))
	a.appendPart(ctx, sid, actor, "a3", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "all verified"})

	evs, _ := a.store.Read(ctx, sid, 0)
	// Main model projection MUST fold c1 after use.
	tc := turnCtx{s: s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	req, _ := a.buildStepRequest(ctx, tc, evs, 3, 0)
	mainView, _ := findToolResultText(req.Messages, "c1")
	if !strings.Contains(mainView, "Tool result folded after use") || strings.Contains(mainView, "CANONICAL_EVIDENCE_HEAD_12345") {
		t.Fatalf("main model projection should have folded c1, got %q", mainView)
	}

	// Council prefix & turnToolEvidence MUST read canonical un-folded log directly + recall excerpt.
	prefix := councilPrefix(evs, 64<<10)
	if !strings.Contains(prefix, "CANONICAL_EVIDENCE_HEAD_12345") || strings.Contains(prefix, "Tool result folded after use") {
		t.Fatalf("councilPrefix must receive un-folded canonical evidence, got:\n%s", prefix)
	}
	if !strings.Contains(prefix, "RECALLED_EXCERPT_EVIDENCE_67890") {
		t.Fatalf("councilPrefix must include recall_context PartToolResult excerpt")
	}

	evidence := turnToolEvidence(evs, 20)
	if !strings.Contains(evidence, "CANONICAL_EVIDENCE_HEAD_12345") || strings.Contains(evidence, "Tool result folded after use") {
		t.Fatalf("turnToolEvidence must receive un-folded canonical evidence, got:\n%s", evidence)
	}
	if !strings.Contains(evidence, "RECALLED_EXCERPT_EVIDENCE_67890") {
		t.Fatalf("turnToolEvidence must include recall_context PartToolResult excerpt")
	}
}

// (f) 초대형(>64 KiB) 구조화 JSON의 활성 딕셔너리 JSON Pointer(#/path) 회상 및 중복 제거 앵커 보존
func TestOversizedJSONPointerRecallAndDedupAnchorPreservation(t *testing.T) {
	a, wd := newApp(t, &fakeLLM{}, Config{Permission: "allow"})
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sid)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	items := make([]map[string]any, 0, 900)
	for i := 0; i < 900; i++ {
		items = append(items, map[string]any{
			"id":      i,
			"summary": fmt.Sprintf("record-%04d %s", i, strings.Repeat("payload", 12)),
		})
	}
	rawJSON, _ := json.Marshal(map[string]any{"status": "ok", "items": items})
	if len(rawJSON) <= toolResultCap {
		t.Fatalf("precondition: json size %d must exceed toolResultCap", len(rawJSON))
	}
	capped := a.capAndStoreToolResult(sid, "mcp__srv__dump", "c_json", rawJSON)
	a.appendPart(ctx, sid, actor, "a1", session.RoleAssistant, mcpCallPart("c_json", "mcp__srv__dump", `{}`))
	a.appendPart(ctx, sid, actor, "t1", session.RoleTool, session.Part{
		Kind:       session.PartToolResult,
		ToolResult: &session.ToolResult{CallID: "c_json", Content: capped},
	})
	topic, _, _, ok := extractCappedMeta(decodeRawToolContent(capped))
	if !ok {
		t.Fatalf("expected capped structured topic, got %q", string(capped))
	}
	guard := newRunGuard(nil)
	gotPtr, err := a.recallContext(ctx, sid, topic+"#/items/850/summary", guard)
	if err != nil || !strings.Contains(gotPtr, "record-0850") {
		t.Fatalf("JSON pointer recall from active dict failed: err=%v got=%q", err, gotPtr)
	}

	// Dedup anchor call referenced by a later identical read must not be folded away.
	bigRead := strings.Repeat("anchor-line-value\n", 400) // > previewThreshold
	a.appendPart(ctx, sid, actor, "a2", session.RoleAssistant, callPart("r1", "read", "same.txt"))
	a.appendPart(ctx, sid, actor, "t2", session.RoleTool, resultPart("r1", bigRead))
	a.appendPart(ctx, sid, actor, "a3", session.RoleAssistant, callPart("r2", "read", "same.txt"))
	a.appendPart(ctx, sid, actor, "t3", session.RoleTool, resultPart("r2", bigRead))
	evs, _ := a.store.Read(ctx, sid, 0)
	tc := turnCtx{s: s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: guard}
	req, _ := a.buildStepRequest(ctx, tc, evs, 2, 0)
	gotR1, ok := findToolResultText(req.Messages, "r1")
	if !ok || gotR1 != bigRead {
		t.Fatalf("dedup anchor r1 must stay intact while r2 references it, got len=%d", len(gotR1))
	}
	gotR2, ok := findToolResultText(req.Messages, "r2")
	if !ok || !strings.Contains(gotR2, "same result as earlier read call r1") {
		t.Fatalf("r2 should reference r1, got %q", gotR2)
	}
}
