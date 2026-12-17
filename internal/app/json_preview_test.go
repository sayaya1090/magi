package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func mcpCallPart(callID, name, rawArgs string) session.Part {
	return session.Part{
		Kind: session.PartToolCall,
		ToolCall: &session.ToolCall{
			CallID: callID,
			Name:   name,
			Args:   json.RawMessage(rawArgs),
		},
	}
}

func rawResultPart(callID string, raw json.RawMessage) session.Part {
	return session.Part{
		Kind: session.PartToolResult,
		ToolResult: &session.ToolResult{
			CallID:  callID,
			Content: raw,
		},
	}
}

func findToolResultContent(msgs []session.Message, callID string) (json.RawMessage, bool) {
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.ToolResult != nil && p.ToolResult.CallID == callID {
				return p.ToolResult.Content, true
			}
		}
	}
	return nil, false
}

func buildLargeMCPObject(t *testing.T) ([]byte, string) {
	t.Helper()
	items := make([]map[string]any, 0, 120)
	for i := 0; i < 120; i++ {
		items = append(items, map[string]any{
			"seq":     i,
			"code":    fmt.Sprintf("ITEM-%03d", i),
			"summary": fmt.Sprintf("record %d payload %s", i, strings.Repeat("abcde", 24)),
		})
	}
	// Put the large array BEFORE compact metadata scalars to verify scalar
	// preservation does not depend on key ordering or hardcoded field names.
	var buf bytes.Buffer
	itemsRaw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	buf.WriteString(`{"records":`)
	buf.Write(itemsRaw)
	buf.WriteString(`,"state":"degraded","err_code":"E_RATE_LIMIT","record_uid":"UID-9981","total_count":120}`)
	return buf.Bytes(), "record 85 payload " + strings.Repeat("abcde", 24)
}

func TestMCPJSONPreviewStructuredAndWrapped(t *testing.T) {
	payload, want85 := buildLargeMCPObject(t)
	if len(payload) <= previewThreshold || len(payload) >= toolResultCap {
		t.Fatalf("unexpected fixture size %d", len(payload))
	}

	cases := []struct {
		name    string
		tool    string
		content json.RawMessage
	}{
		{
			name:    "structured_object",
			tool:    "mcp__acme__fetch_bundle",
			content: json.RawMessage(payload),
		},
		{
			name:    "string_wrapped_object",
			tool:    "mcp__arbitrary__dump",
			content: func() json.RawMessage { b, _ := json.Marshal(string(payload)); return b }(),
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			r := newRoutineRig(t, t.TempDir(), routineFile)
			ctx := context.Background()
			actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

			c := mcpCallPart("mcp1", tcCase.tool, `{}`)
			res := rawResultPart("mcp1", tcCase.content)
			r.a.appendPart(ctx, r.sid, actor, "m1", session.RoleAssistant, c)
			r.a.appendPart(ctx, r.sid, actor, "m2", session.RoleTool, res)

			evs, err := r.a.store.Read(ctx, r.sid, 0)
			if err != nil {
				t.Fatal(err)
			}
			tc := turnCtx{s: r.s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
			req, _ := r.a.buildStepRequest(ctx, tc, evs, 1, 0)

			rawOut, ok := findToolResultContent(req.Messages, "mcp1")
			if !ok {
				t.Fatal("missing mcp1 tool result")
			}
			var preview string
			if err := json.Unmarshal(rawOut, &preview); err != nil {
				t.Fatalf("expected preview string, got %v", err)
			}
			topic := outputTopic(res.ToolResult)

			if !utf8.ValidString(preview) {
				t.Fatal("preview is not valid UTF-8")
			}
			if len(rawOut) >= len(tcCase.content) {
				t.Fatalf("preview did not shrink payload: %d >= %d", len(rawOut), len(tcCase.content))
			}
			for _, want := range []string{
				"[JSON Preview:",
				topic,
				"\"state\": \"degraded\"",
				"\"err_code\": \"E_RATE_LIMIT\"",
				"\"record_uid\": \"UID-9981\"",
				"\"total_count\": 120",
				"#/records",
				"of 120 items omitted",
				"[Omitted paths",
			} {
				if !strings.Contains(preview, want) {
					t.Errorf("preview missing %q:\n%s", want, preview)
				}
			}
			if strings.Contains(preview, "ITEM-085") {
				t.Fatal("preview unexpectedly contained omitted middle array item")
			}

			// Recall exact nested string value via RFC 6901 JSON Pointer.
			got85, err := r.a.recallContext(ctx, r.sid, topic+"#/records/85/summary", tc.guard)
			if err != nil || got85 != want85 {
				t.Fatalf("pointer recall mismatch: err=%v got=%q want=%q", err, got85, want85)
			}
			// Same pointer again is deduplicated by runGuard.
			if again, err := r.a.recallContext(ctx, r.sid, topic+"#/records/85/summary", tc.guard); err != nil || !strings.Contains(again, "already recalled") {
				t.Fatalf("expected dedupe notice, got err=%v %q", err, again)
			}
			// Different pointer (array slice) on the same topic succeeds.
			sliceOut, err := r.a.recallContext(ctx, r.sid, topic+"#/records/10:13", tc.guard)
			if err != nil {
				t.Fatalf("slice recall failed: %v", err)
			}
			var sliceItems []map[string]any
			if err := json.Unmarshal([]byte(sliceOut), &sliceItems); err != nil || len(sliceItems) != 3 {
				t.Fatalf("slice json invalid (len=%d, err=%v): %s", len(sliceItems), err, sliceOut)
			}
			if sliceItems[0]["code"] != "ITEM-010" || sliceItems[2]["code"] != "ITEM-012" {
				t.Fatalf("unexpected slice items: %v", sliceItems)
			}
			// Full recall (empty fragment) matches original text.
			fullOut, err := r.a.recallContext(ctx, r.sid, topic+"#", tc.guard)
			if err != nil || fullOut != string(payload) {
				t.Fatalf("full recall mismatch: err=%v len=%d want=%d", err, len(fullOut), len(payload))
			}
			// Fallback literal search works too.
			findOut, err := r.a.recallContext(ctx, r.sid, topic+"#find=ITEM-099", tc.guard)
			if err != nil || !strings.Contains(findOut, "ITEM-099") {
				t.Fatalf("find recall failed: err=%v out=%q", err, findOut)
			}
			// Cross-session recall fails.
			if _, err := recallOutput(nil, topic+"#/records/0", nil); err == nil {
				t.Fatal("expected cross-session recall error")
			}
		})
	}
}

func TestMCPJSONPreviewTopLevelArray(t *testing.T) {
	arr := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		arr = append(arr, map[string]any{
			"idx":  i,
			"body": strings.Repeat("row-data-", 12),
		})
	}
	raw, _ := json.Marshal(arr)
	topic := "output-0123456789abcdef01234567"
	preview := previewJSON(raw, topic)
	if !strings.Contains(preview, "#/3:100") || !strings.Contains(preview, "of 100 items omitted") {
		t.Fatalf("unexpected top-level array preview:\n%s", preview)
	}
	got, err := selectJSONOutput(raw, "/77/idx")
	if err != nil || got != "77" {
		t.Fatalf("select top-level array item: err=%v got=%q", err, got)
	}
	sliceGot, err := selectJSONOutput(raw, "/98:100")
	if err != nil || !strings.Contains(sliceGot, "98") || !strings.Contains(sliceGot, "99") {
		t.Fatalf("select top-level array slice: err=%v got=%q", err, sliceGot)
	}
}

func TestMCPJSONPreviewDeepNestingWideObjectAndMultilingual(t *testing.T) {
	// 1. Deep nesting (> jsonPreviewMaxDepth) + RFC 6901 escaped multilingual keys.
	koreanText := strings.Repeat("한글과日本語와🚀이모지 테스트 문장입니다.\n", 260)
	deepDoc := map[string]any{
		"status": "ok",
		"files": map[string]any{
			"경로/파일~v1.md": koreanText,
		},
		"l1": map[string]any{
			"l2": map[string]any{
				"l3": map[string]any{
					"l4": map[string]any{
						"l5": map[string]any{
							"secret_leaf": "deep-value-42",
							"padding":     strings.Repeat("가나다라마", 80),
						},
					},
				},
			},
		},
	}
	rawDeep, err := json.Marshal(deepDoc)
	if err != nil {
		t.Fatal(err)
	}
	topic := "output-abcdef0123456789abcdef01"
	preview := previewJSON(rawDeep, topic)
	if preview == "" || !utf8.ValidString(preview) {
		t.Fatalf("invalid multilingual preview (len=%d)", len(preview))
	}
	escapedPtr := "#/files/경로~1파일~0v1.md"
	for _, want := range []string{escapedPtr, "#/l1/l2/l3/l4", "\"status\": \"ok\""} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview missing %q:\n%s", want, preview)
		}
	}
	gotKorean, err := selectJSONOutput(rawDeep, "/files/경로~1파일~0v1.md")
	if err != nil || gotKorean != koreanText {
		t.Fatalf("escaped multilingual pointer mismatch: err=%v len=%d want=%d", err, len(gotKorean), len(koreanText))
	}
	gotLeaf, err := selectJSONOutput(rawDeep, "/l1/l2/l3/l4/l5/secret_leaf")
	if err != nil || gotLeaf != "deep-value-42" {
		t.Fatalf("deep pointer mismatch: err=%v got=%q", err, gotLeaf)
	}

	// 2. Wide object (> jsonPreviewMaxObjectKeys) with trailing scalars.
	var wb bytes.Buffer
	wb.WriteByte(123)
	for i := 0; i < 30; i++ {
		if i > 0 {
			wb.WriteByte(44)
		}
		fmt.Fprintf(&wb, `"blob_%02d":{"text":%q}`, i, strings.Repeat("z", 320))
	}
	wb.WriteString(`,"final_status":"ready","final_id":777}`)
	widePreview := previewJSON(wb.Bytes(), topic)
	if !strings.Contains(widePreview, `"final_status": "ready"`) || !strings.Contains(widePreview, `"final_id": 777`) {
		t.Fatalf("wide object lost trailing scalars:\n%s", widePreview)
	}
	if !strings.Contains(widePreview, "more keys of 32 total omitted") {
		t.Fatalf("wide object missing omitted key count:\n%s", widePreview)
	}
	gotBlob29, err := selectJSONOutput(wb.Bytes(), "/blob_29/text")
	if err != nil || gotBlob29 != strings.Repeat("z", 320) {
		t.Fatalf("wide object omitted key recall failed: err=%v len=%d", err, len(gotBlob29))
	}
}

func TestMCPJSONPreviewInvalidSmallAndOver64KiBCapped(t *testing.T) {
	// 1. Invalid JSON (> previewThreshold) is never previewed.
	broken := `{"broken": [` + strings.Repeat(`"x",`, 2500)
	if _, ok := extractMCPJSON(json.RawMessage(broken)); ok {
		t.Fatal("invalid raw JSON should not be extracted")
	}
	brokenWrapped, _ := json.Marshal(broken)
	if _, ok := extractMCPJSON(brokenWrapped); ok {
		t.Fatal("invalid wrapped JSON should not be extracted")
	}

	// 2. Plain non-JSON text (> previewThreshold) is never previewed.
	plain, _ := json.Marshal(strings.Repeat("plain log line\n", 600))
	if _, ok := extractMCPJSON(plain); ok {
		t.Fatal("plain text should not be extracted as MCP JSON")
	}

	// 3. Small JSON (<= previewThreshold) is not previewed.
	small := json.RawMessage(`{"status":"ok","items":[1,2,3]}`)
	if _, ok := extractMCPJSON(small); ok {
		t.Fatal("small JSON should not be extracted")
	}

	// 4. Structured JSON > 64KiB truncated by capToolResult must NOT get a recall link.
	bigStruct := []byte(`{"big":"` + strings.Repeat("a", toolResultCap+4096) + `"}`)
	cappedStruct := capToolResult(bigStruct)
	if !isCappedToolResult(cappedStruct) {
		t.Fatalf("expected capped structured result to be detected: %s", string(cappedStruct))
	}
	if _, ok := extractMCPJSON(cappedStruct); ok {
		t.Fatal("capped structured result must not be extracted")
	}

	// 5. String-wrapped JSON > 64KiB truncated by capToolResult must NOT get a recall link.
	bigWrapped, _ := json.Marshal(string(bigStruct))
	cappedWrapped := capToolResult(bigWrapped)
	if !isCappedToolResult(cappedWrapped) {
		t.Fatalf("expected capped wrapped result to be detected")
	}
	if _, ok := extractMCPJSON(cappedWrapped); ok {
		t.Fatal("capped wrapped result must not be extracted")
	}

	// End-to-end buildStepRequest check for >64KiB capped results.
	r := newRoutineRig(t, t.TempDir(), routineFile)
	ctx := context.Background()
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	r.a.appendPart(ctx, r.sid, actor, "c1", session.RoleAssistant, mcpCallPart("cap1", "mcp__srv__huge", `{}`))
	r.a.appendPart(ctx, r.sid, actor, "r1", session.RoleTool, rawResultPart("cap1", cappedStruct))
	r.a.appendPart(ctx, r.sid, actor, "c2", session.RoleAssistant, mcpCallPart("cap2", "mcp__srv__huge2", `{}`))
	r.a.appendPart(ctx, r.sid, actor, "r2", session.RoleTool, rawResultPart("cap2", cappedWrapped))

	evs, _ := r.a.store.Read(ctx, r.sid, 0)
	tc := turnCtx{s: r.s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	req, _ := r.a.buildStepRequest(ctx, tc, evs, 1, 0)
	for _, id := range []string{"cap1", "cap2"} {
		got, ok := findToolResultContent(req.Messages, id)
		if !ok {
			t.Fatalf("missing %s", id)
		}
		if strings.Contains(string(got), "recall_context") || strings.Contains(string(got), "output-") {
			t.Fatalf("capped result %s must not emit recall link: %s", id, string(got))
		}
	}

	// 6. Normal MCP JSON that merely quotes the truncation marker inside a field is NOT capped.
	quotedDoc, _ := json.Marshal(map[string]any{
		"note":    capTruncatedPrefix + "10 of 20 bytes" + capTruncatedSuffix,
		"payload": strings.Repeat("real-content-", 700),
	})
	if isCappedToolResult(quotedDoc) {
		t.Fatal("JSON object mentioning truncation text inside a field was falsely flagged as capped")
	}
	if _, ok := extractMCPJSON(quotedDoc); !ok {
		t.Fatal("valid JSON object mentioning truncation text should still extract")
	}
}

func TestMCPJSONPreviewWhenRecallDisallowedOrDeferred(t *testing.T) {
	payload, _ := buildLargeMCPObject(t)

	setup := func(t *testing.T, deny []string) (*routineRig, []event.Event, turnCtx) {
		t.Helper()
		r := newRoutineRig(t, t.TempDir(), routineFile)
		if len(deny) > 0 {
			r.a.policy = newPolicy(nil, deny, nil)
		}
		ctx := context.Background()
		actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
		r.a.appendPart(ctx, r.sid, actor, "c1", session.RoleAssistant, mcpCallPart("m1", "mcp__srv__query", `{}`))
		r.a.appendPart(ctx, r.sid, actor, "r1", session.RoleTool, rawResultPart("m1", json.RawMessage(payload)))
		evs, _ := r.a.store.Read(ctx, r.sid, 0)
		tc := turnCtx{s: r.s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
		return r, evs, tc
	}

	// 1. Restricted agent without recall_context (and without load_tool): keeps raw JSON.
	t.Run("agent_without_recall_context", func(t *testing.T) {
		r, evs, tc := setup(t, nil)
		tc.agent = AgentSpec{Name: "restricted", Tools: []string{"read"}}
		req, _ := r.a.buildStepRequest(context.Background(), tc, evs, 1, 0)
		got, _ := findToolResultContent(req.Messages, "m1")
		if !bytes.Equal(got, payload) {
			t.Fatalf("expected untouched original JSON when recall_context unavailable")
		}
	})

	// 2. Agent with recall_context allowed WITHOUT dummy_plug: MCP JSON IS previewed.
	t.Run("recall_without_dummy_plug", func(t *testing.T) {
		r, evs, tc := setup(t, nil)
		tc.agent = AgentSpec{Name: "mcp-only", Tools: []string{"recall_context(*)"}}
		req, _ := r.a.buildStepRequest(context.Background(), tc, evs, 1, 0)
		got, _ := findToolResultContent(req.Messages, "m1")
		if !strings.Contains(string(got), "[JSON Preview:") {
			t.Fatalf("expected MCP JSON preview even without dummy_plug, got len=%d", len(got))
		}
	})

	// 3. Policy denies recall_context: keeps raw JSON (never emits dead link).
	t.Run("policy_denies_recall_context", func(t *testing.T) {
		r, evs, tc := setup(t, []string{"recall_context(*)"})
		req, _ := r.a.buildStepRequest(context.Background(), tc, evs, 1, 0)
		got, _ := findToolResultContent(req.Messages, "m1")
		if !bytes.Equal(got, payload) {
			t.Fatalf("expected untouched original JSON when policy denies recall_context")
		}
	})

	// 4. Policy denies load_tool when recall_context is only deferred behind load_tool.
	t.Run("policy_denies_load_tool_for_deferred_recall", func(t *testing.T) {
		r, _, _ := setup(t, []string{"load_tool(*)"})
		deferredSpecs := []port.ToolSpec{{
			Name:        "load_tool",
			Description: "Enable deferred tools. Available: bash_output, recall_context.",
		}}
		avail := contextToolNames(deferredSpecs)
		if r.a.recallAllowed(deferredSpecs, avail) {
			t.Fatal("recallAllowed should be false when load_tool is denied by policy")
		}
		r.a.policy = newPolicy(nil, nil, nil)
		if !r.a.recallAllowed(deferredSpecs, avail) {
			t.Fatal("recallAllowed should be true when recall_context is loadable and not denied")
		}
	})

	// 5. preserveContext agent: keeps raw JSON.
	t.Run("preserve_context_agent", func(t *testing.T) {
		r, evs, tc := setup(t, nil)
		tc.agent.preserveContext = true
		req, _ := r.a.buildStepRequest(context.Background(), tc, evs, 1, 0)
		got, _ := findToolResultContent(req.Messages, "m1")
		if !bytes.Equal(got, payload) {
			t.Fatalf("expected untouched original JSON when preserveContext is true")
		}
	})
}

func TestMCPJSONPreviewBudgetConsistencyAndIsolation(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	ctx := context.Background()
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}

	// Add a user prompt so council turnToolEvidence includes this turn.
	pd, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "u1",
		Parts:     []session.Part{{Kind: session.PartText, Text: "inspect mcp result"}},
	})
	if err := r.a.appendFact(ctx, r.sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorUser, ID: "u"}, pd); err != nil {
		t.Fatal(err)
	}

	payload, _ := buildLargeMCPObject(t)
	r.a.appendPart(ctx, r.sid, actor, "a1", session.RoleAssistant, mcpCallPart("m1", "mcp__srv__large", `{"id":"CASE-261"}`))
	r.a.appendPart(ctx, r.sid, actor, "t1", session.RoleTool, rawResultPart("m1", json.RawMessage(payload)))

	evs, err := r.a.store.Read(ctx, r.sid, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Compute expected cached preview.
	rawMsgs := reconstruct(evs)
	previewCache := make(resultPreviews)
	previewCache.applyAllowed(rawMsgs, true, true)
	wantPreview, ok := findToolResultContent(rawMsgs, "m1")
	if !ok || !strings.Contains(string(wantPreview), "[JSON Preview:") {
		t.Fatalf("expected preview in cache")
	}

	// Set a tight context window: raw payload (~20KB -> ~5k+ tokens) exceeds the
	// trigger, while the preview (~2.5KB) stays below it. If compaction sizing
	// mistakenly measured the raw payload, maybeCompact would fire.
	rawTokens := estimateTokens("", reconstruct(evs))
	previewTokens := estimateTokens("", rawMsgs)
	if rawTokens <= previewTokens+500 {
		t.Fatalf("fixture did not create enough token gap: raw=%d preview=%d", rawTokens, previewTokens)
	}
	// Pick window so trigger (80% of budget) sits strictly between preview and raw.
	// Add headroom for system prompt + tool specs so preview stays under trigger.
	tc := turnCtx{s: r.s, agent: AgentSpec{Name: "mcp-only", Tools: []string{"recall_context(*)"}}, runStart: time.Now(), guard: newRunGuard(nil)}
	specs := r.a.sessionToolSpecs(r.sid, tc.agent)
	sys := r.a.stepSystemFor(r.sid, tc.agent, r.s.Workdir, evs, contextToolNames(specs), 0)
	previewTotal := estimateTokens(sys, rawMsgs) + toolSpecTokens(specs)
	rawTotal := estimateTokens(sys, reconstruct(evs)) + toolSpecTokens(specs)
	if rawTotal <= previewTotal+500 {
		t.Fatalf("unexpected total token gap: raw=%d preview=%d", rawTotal, previewTotal)
	}
	// compactBudget = window - reserve; trigger = compactBudget * CompactAt (0.8).
	// Target trigger midpoint between previewTotal and rawTotal.
	midTrigger := (previewTotal + rawTotal) / 2
	if r.a.cfg.CompactRatio <= 0 { r.a.cfg.CompactRatio = 0.8 }
	r.a.cfg.ContextTokens = int(float64(midTrigger) / r.a.cfg.CompactRatio)

	req, refreshed := r.a.buildStepRequest(ctx, tc, evs, 1, 0)

	// 1. Compaction did NOT fire because budget sizing used the preview.
	for _, e := range refreshed {
		if e.Type == event.TypeCompaction {
			t.Fatal("unexpected compaction: budget sizing did not use preview")
		}
	}

	// 2. Live request uses the EXACT same preview bytes.
	gotLive, ok := findToolResultContent(req.Messages, "m1")
	if !ok || !bytes.Equal(gotLive, wantPreview) {
		t.Fatalf("live request preview differs from budget preview")
	}

	// 3. Event log still stores the original verbatim MCP JSON (no preview mixed in).
	storedEvs, err := r.a.store.Read(ctx, r.sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	storedMsgs := reconstruct(storedEvs)
	gotStored, ok := findToolResultContent(storedMsgs, "m1")
	if !ok || !bytes.Equal(gotStored, payload) {
		t.Fatalf("event log was mutated or corrupted (len=%d want=%d)", len(gotStored), len(payload))
	}
	if strings.Contains(string(gotStored), "[JSON Preview:") {
		t.Fatal("model preview leaked into event log")
	}

	// 4. Council evidence reads the original event log, never the model preview.
	evidence := turnToolEvidence(storedEvs, 10)
	if strings.Contains(evidence, "[JSON Preview:") || strings.Contains(evidence, "recall_context topic") {
		t.Fatalf("model preview leaked into council evidence:\n%s", evidence)
	}
	if !strings.Contains(evidence, "mcp__srv__large") || !strings.Contains(evidence, "ITEM-000") {
		t.Fatalf("council evidence missing original MCP tool payload:\n%s", evidence)
	}
}

func TestSelectJSONOutputErrors(t *testing.T) {
	doc := []byte(`{"status":"ok","items":[{"id":1},{"id":2}]}`)
	badSelectors := []string{
		"/missing",
		"/items/5",
		"/items/01",
		"/items/-1",
		"/items/2:1",
		"/items/5:6",
		"/items/0:1/id",
		"/status/nested",
	}
	for _, sel := range badSelectors {
		if _, err := selectJSONOutput(doc, sel); err == nil {
			t.Errorf("expected error for selector %q", sel)
		}
	}
}
