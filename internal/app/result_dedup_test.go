package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

type dedupCapturingLLM struct {
	mu       sync.Mutex
	steps    [][]port.ProviderEvent
	requests []port.ChatRequest
	call     int
}

func (f *dedupCapturingLLM) StreamChat(ctx context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	ch := make(chan port.ProviderEvent, 16)
	var evs []port.ProviderEvent
	if f.call < len(f.steps) {
		evs = f.steps[f.call]
	} else {
		evs = []port.ProviderEvent{{Type: port.ProviderText, Text: "done"}, {Type: port.ProviderFinish}}
	}
	f.call++
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

type dedupProbeTool struct {
	name     string
	readOnly bool
	mu       sync.Mutex
	calls    int
	fn       func(callIdx int, args json.RawMessage) (session.ToolResult, error)
}

func (p *dedupProbeTool) Name() string            { return p.name }
func (p *dedupProbeTool) Description() string     { return "test probe tool" }
func (p *dedupProbeTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p *dedupProbeTool) ReadOnly() bool          { return p.readOnly }

func (p *dedupProbeTool) Execute(_ context.Context, args json.RawMessage, _ port.ToolEnv) (session.ToolResult, error) {
	p.mu.Lock()
	p.calls++
	idx := p.calls
	p.mu.Unlock()
	return p.fn(idx, args)
}

func (p *dedupProbeTool) CallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func dedupToolCallStep(callID, name, args string) []port.ProviderEvent {
	return []port.ProviderEvent{
		{Type: port.ProviderText, Text: "step " + callID},
		{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{CallID: callID, Name: name, Args: json.RawMessage(args)}},
		{Type: port.ProviderFinish},
	}
}

func toolResultsByCallID(msgs []session.Message) map[string]*session.ToolResult {
	out := map[string]*session.ToolResult{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.ToolResult != nil {
				out[p.ToolResult.CallID] = p.ToolResult
			}
		}
	}
	return out
}

func dedupResultText(t *testing.T, r *session.ToolResult) string {
	t.Helper()
	if r == nil {
		t.Fatal("nil tool result")
	}
	var s string
	if err := json.Unmarshal(r.Content, &s); err == nil {
		return s
	}
	return string(r.Content)
}

func newDedupTestApp(t *testing.T, storeDir string, llm port.LLMProvider, extra ...port.Tool) (*App, string) {
	t.Helper()
	store, err := jsonl.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	reg := builtin.Default()
	for _, tool := range extra {
		reg.Register(tool)
	}
	a := New(store, llm, reg, bus.New(), nil, Config{Permission: "allow"})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Close(ctx)
	})
	return a, t.TempDir()
}

func TestDedupAABSequenceAndCanonicalLog(t *testing.T) {
	payloadA := "status=RUNNING\n" + strings.Repeat("node-healthy worker-ok queue-depth=0\n", 40)
	payloadB := "status=COMPLETED\n" + strings.Repeat("node-healthy worker-done queue-depth=0\n", 40)

	statusProbe := &dedupProbeTool{
		name:     "status_probe",
		readOnly: true,
		fn: func(callIdx int, _ json.RawMessage) (session.ToolResult, error) {
			text := payloadA
			if callIdx == 3 {
				text = payloadB
			}
			b, _ := json.Marshal(text)
			return session.ToolResult{Content: b}, nil
		},
	}
	mutateProbe := &dedupProbeTool{
		name:     "mutate_probe",
		readOnly: false,
		fn: func(_ int, _ json.RawMessage) (session.ToolResult, error) {
			b, _ := json.Marshal(payloadA)
			return session.ToolResult{Content: b}, nil
		},
	}

	llm := &dedupCapturingLLM{
		steps: [][]port.ProviderEvent{
			dedupToolCallStep("c1", "status_probe", `{"id":"case-1","verbose":true}`),
			dedupToolCallStep("c2", "status_probe", `{"verbose": true, "id": "case-1"}`),
			dedupToolCallStep("c3", "status_probe", `{"id":"case-1","verbose":true}`),
			dedupToolCallStep("m1", "mutate_probe", `{"id":"case-1"}`),
			dedupToolCallStep("m2", "mutate_probe", `{"id":"case-1"}`),
			textStep("completed"),
		},
	}
	a, workdir := newDedupTestApp(t, t.TempDir(), llm, statusProbe, mutateProbe)
	ctx := context.Background()
	sID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sID)
	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: s.ID, Parts: []session.Part{{Kind: session.PartText, Text: "poll status until done"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}}); err != nil {
		t.Fatal(err)
	}
	waitForTerminal(t, a, s.ID)

	if got := statusProbe.CallCount(); got != 3 {
		t.Fatalf("status_probe executed %d times, want 3 (must always execute)", got)
	}
	if got := mutateProbe.CallCount(); got != 2 {
		t.Fatalf("mutate_probe executed %d times, want 2", got)
	}
	if len(llm.requests) < 6 {
		t.Fatalf("expected at least 6 model requests, got %d", len(llm.requests))
	}

	// After A -> A (request index 2): c1 keeps full A, c2 is shortened referencing c1.
	reqAfterAA := toolResultsByCallID(llm.requests[2].Messages)
	if got := dedupResultText(t, reqAfterAA["c1"]); got != payloadA {
		t.Fatalf("c1 must remain full A, got len=%d", len(got))
	}
	if got := dedupResultText(t, reqAfterAA["c2"]); !strings.HasPrefix(got, dedupRefPrefix) || !strings.Contains(got, "c1") {
		t.Fatalf("c2 must be deduplicated referencing c1, got %q", got)
	}

	// After A -> A -> B (request index 3): only c2 is shortened; c1 has A and c3 has B.
	reqAfterAAB := toolResultsByCallID(llm.requests[3].Messages)
	if got := dedupResultText(t, reqAfterAAB["c1"]); got != payloadA {
		t.Fatalf("c1 lost full A on A->A->B")
	}
	if got := dedupResultText(t, reqAfterAAB["c2"]); !strings.HasPrefix(got, dedupRefPrefix) || !strings.Contains(got, "c1") {
		t.Fatalf("c2 must stay deduplicated on A->A->B, got %q", got)
	}
	if got := dedupResultText(t, reqAfterAAB["c3"]); got != payloadB {
		t.Fatalf("c3 must keep full B, got %q", got)
	}

	// Non-read-only tool results are never deduplicated.
	finalReq := toolResultsByCallID(llm.requests[5].Messages)
	if got := dedupResultText(t, finalReq["m1"]); got != payloadA {
		t.Fatalf("m1 must keep full content")
	}
	if got := dedupResultText(t, finalReq["m2"]); got != payloadA {
		t.Fatalf("non-read-only m2 must not be deduplicated, got %q", got)
	}

	// Event log keeps full canonical output for every single call.
	evs, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	logResults := toolResultsByCallID(reconstruct(evs))
	if dedupResultText(t, logResults["c1"]) != payloadA ||
		dedupResultText(t, logResults["c2"]) != payloadA ||
		dedupResultText(t, logResults["c3"]) != payloadB {
		t.Fatal("event log must preserve canonical results for c1, c2, and c3")
	}
}

func TestDedupSamePrefixDifferentTailAfterCap(t *testing.T) {
	commonPrefix := strings.Repeat("HEADER-LINE-IDENTICAL-BYTES-0123456789\n", 2000) // ~78 KiB > 64 KiB cap
	payload1 := commonPrefix + "TAIL-STATE-ALPHA-0001\n"
	payload2 := commonPrefix + "TAIL-STATE-BRAVO-0002\n" // exact same length & first 64 KiB, different tail
	if len(payload1) != len(payload2) {
		t.Fatalf("test setup requires equal lengths: %d vs %d", len(payload1), len(payload2))
	}

	bigProbe := &dedupProbeTool{
		name:     "big_probe",
		readOnly: true,
		fn: func(callIdx int, _ json.RawMessage) (session.ToolResult, error) {
			var out string
			switch callIdx {
			case 1, 3:
				out = payload1
			case 2:
				out = payload2
			}
			b, _ := json.Marshal(out)
			return session.ToolResult{Content: b}, nil
		},
	}
	bigErrProbe := &dedupProbeTool{
		name:     "big_err_probe",
		readOnly: true,
		fn: func(callIdx int, _ json.RawMessage) (session.ToolResult, error) {
			switch callIdx {
			case 1, 3:
				return session.ToolResult{}, errors.New(payload1)
			default:
				return session.ToolResult{}, errors.New(payload2)
			}
		},
	}

	llm := &dedupCapturingLLM{
		steps: [][]port.ProviderEvent{
			dedupToolCallStep("b1", "big_probe", `{"q":"all"}`),
			dedupToolCallStep("b2", "big_probe", `{"q":"all"}`),
			dedupToolCallStep("b3", "big_probe", `{"q":"all"}`),
			dedupToolCallStep("e1", "big_err_probe", `{"q":"err"}`),
			dedupToolCallStep("e2", "big_err_probe", `{"q":"err"}`),
			dedupToolCallStep("e3", "big_err_probe", `{"q":"err"}`),
			textStep("done"),
		},
	}
	a, workdir := newDedupTestApp(t, t.TempDir(), llm, bigProbe, bigErrProbe)
	ctx := context.Background()
	sID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sID)
	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: s.ID, Parts: []session.Part{{Kind: session.PartText, Text: "run big probes"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}}); err != nil {
		t.Fatal(err)
	}
	waitForTerminal(t, a, s.ID)

	// Verify persisted pre-cap SHA-256 digests in the canonical log.
	evs, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	logRes := toolResultsByCallID(reconstruct(evs))
	if logRes["b1"].ContentSHA256 == "" || logRes["b2"].ContentSHA256 == "" {
		t.Fatal("capped results must record pre-cap ContentSHA256")
	}
	if logRes["b1"].ContentSHA256 == logRes["b2"].ContentSHA256 {
		t.Fatal("different tails must produce different ContentSHA256")
	}
	if logRes["b1"].ContentSHA256 != logRes["b3"].ContentSHA256 {
		t.Fatal("identical full outputs must produce equal ContentSHA256")
	}
	// Truncated text prefixes before the marker are byte-identical while the embedded
	// recall topic & ContentSHA256 distinguish the full pre-cap payloads.
	b1Prefix, _, b1HasMarker := strings.Cut(dedupResultText(t, logRes["b1"]), capTruncMarker)
	b2Prefix, _, b2HasMarker := strings.Cut(dedupResultText(t, logRes["b2"]), capTruncMarker)
	if !b1HasMarker || !b2HasMarker || b1Prefix != b2Prefix {
		t.Fatal("expected capped text prefixes of b1 and b2 before the truncation marker to be byte-identical")
	}

	// Model request must NOT deduplicate b2 (same prefix, different tail), MUST deduplicate b3 -> b1.
	finalReq := toolResultsByCallID(llm.requests[len(llm.requests)-1].Messages)
	if strings.HasPrefix(dedupResultText(t, finalReq["b1"]), dedupRefPrefix) {
		t.Fatal("b1 must keep full capped content")
	}
	if strings.HasPrefix(dedupResultText(t, finalReq["b2"]), dedupRefPrefix) {
		t.Fatal("b2 has different tail and must NOT be deduplicated from truncated prefix")
	}
	if got := dedupResultText(t, finalReq["b3"]); !strings.HasPrefix(got, dedupRefPrefix) || !strings.Contains(got, "b1") {
		t.Fatalf("b3 has identical full output and must reference b1, got %.120q", got)
	}

	// Same guarantee for oversized Go errors.
	if strings.HasPrefix(dedupResultText(t, finalReq["e2"]), dedupRefPrefix) {
		t.Fatal("e2 error has different tail and must NOT be deduplicated")
	}
	if got := dedupResultText(t, finalReq["e3"]); !strings.HasPrefix(got, dedupRefPrefix) || !strings.Contains(got, "e1") {
		t.Fatalf("e3 identical oversized error must reference e1, got %.120q", got)
	}

	// Legacy truncated result without ContentSHA256 must never be deduplicated.
	truncatedNoDigest, _ := json.Marshal("prefix" + strings.Repeat("x", 500) + capTruncMarker + "500 of 90000 bytes]")
	legacyMsgs := []session.Message{
		{Role: session.RoleAssistant, Parts: []session.Part{{Kind: session.PartToolCall, ToolCall: &session.ToolCall{CallID: "l1", Name: "read", Args: json.RawMessage(`{"path":"a"}`)}}}},
		{Role: session.RoleTool, Parts: []session.Part{{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "l1", Content: truncatedNoDigest}}}},
		{Role: session.RoleAssistant, Parts: []session.Part{{Kind: session.PartToolCall, ToolCall: &session.ToolCall{CallID: "l2", Name: "read", Args: json.RawMessage(`{"path":"a"}`)}}}},
		{Role: session.RoleTool, Parts: []session.Part{{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "l2", Content: truncatedNoDigest}}}},
	}
	stats := dedupToolResultsWith(legacyMsgs, func(string) bool { return true })
	if stats.Deduplicated != 0 {
		t.Fatalf("legacy truncated result without ContentSHA256 must not deduplicate, got %+v", stats)
	}
}

func TestDedupStatusWarningAndSemanticArgs(t *testing.T) {
	bigBody, _ := json.Marshal(strings.Repeat("diagnostic-or-status-line\n", 30))
	shortBody, _ := json.Marshal("ok")

	mkCall := func(id, name, args string) session.Message {
		return session.Message{
			Role: session.RoleAssistant,
			Parts: []session.Part{{
				Kind:     session.PartToolCall,
				ToolCall: &session.ToolCall{CallID: id, Name: name, Args: json.RawMessage(args)},
			}},
		}
	}
	mkRes := func(id string, content json.RawMessage, isErr, advisory bool) session.Message {
		return session.Message{
			Role: session.RoleTool,
			Parts: []session.Part{{
				Kind: session.PartToolResult,
				ToolResult: &session.ToolResult{
					CallID:   id,
					Content:  content,
					IsError:  isErr,
					Advisory: advisory,
				},
			}},
		}
	}

	msgs := []session.Message{
		// 1. Success baseline
		mkCall("ok1", "read", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("ok1", bigBody, false, false),
		// 2. Semantically equivalent args (key order + float integral 10.0/50.0 + whitespace) -> DEDUP -> ok1
		mkCall("ok2", "read", `{ "limit": 50.0, "offset": 10.0, "path": "a.go" }`),
		mkRes("ok2", bigBody, false, false),
		// 3. Same content/args but Error state -> NOT deduped
		mkCall("err1", "read", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("err1", bigBody, true, false),
		// 4. Same Error state again -> DEDUP -> err1 (preserving IsError=true)
		mkCall("err2", "read", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("err2", bigBody, true, false),
		// 5. Advisory warning state -> NOT deduped against ok1 or err1
		mkCall("adv1", "read", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("adv1", bigBody, true, true),
		// 6. Same Advisory warning state again -> DEDUP -> adv1 (preserving Advisory=true)
		mkCall("adv2", "read", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("adv2", bigBody, true, true),
		// 7. Different args, same content -> NOT deduped
		mkCall("diffArg", "read", `{"path":"b.go","offset":10,"limit":50}`),
		mkRes("diffArg", bigBody, false, false),
		// 8. Different tool name, same args & content -> NOT deduped
		mkCall("diffTool", "grep", `{"path":"a.go","offset":10,"limit":50}`),
		mkRes("diffTool", bigBody, false, false),
		// 9. Empty/null/{} semantic equivalence
		mkCall("noarg1", "list", ""),
		mkRes("noarg1", bigBody, false, false),
		mkCall("noarg2", "list", "null"),
		mkRes("noarg2", bigBody, false, false),
		mkCall("noarg3", "list", `{ }`),
		mkRes("noarg3", bigBody, false, false),
		// 10. Tiny payload below min savings -> NOT deduped
		mkCall("tiny1", "read", `{"path":"tiny.txt"}`),
		mkRes("tiny1", shortBody, false, false),
		mkCall("tiny2", "read", `{"path":"tiny.txt"}`),
		mkRes("tiny2", shortBody, false, false),
		// 11. Nested/child execution scope (Parent != "") -> isolated from top-level scope
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{{
				Kind:     session.PartToolCall,
				ToolCall: &session.ToolCall{CallID: "child1", Parent: "parent_dp", Name: "read", Args: json.RawMessage(`{"path":"a.go","offset":10,"limit":50}`)},
			}},
		},
		mkRes("child1", bigBody, false, false),
		{
			Role: session.RoleAssistant,
			Parts: []session.Part{{
				Kind:     session.PartToolCall,
				ToolCall: &session.ToolCall{CallID: "child2", Parent: "parent_dp", Name: "read", Args: json.RawMessage(`{"path":"child-only.go"}`)},
			}},
		},
		mkRes("child2", bigBody, false, false),
		mkCall("topAfterChild", "read", `{"path":"child-only.go"}`),
		mkRes("topAfterChild", bigBody, false, false),
	}

	stats := dedupToolResultsWith(msgs, func(name string) bool {
		return name == "read" || name == "grep" || name == "list"
	})
	byID := toolResultsByCallID(msgs)

	checkFull := func(id string) {
		t.Helper()
		if strings.HasPrefix(dedupResultText(t, byID[id]), dedupRefPrefix) {
			t.Errorf("%s should stay full, got %q", id, dedupResultText(t, byID[id]))
		}
	}
	checkRef := func(id, target string) {
		t.Helper()
		got := dedupResultText(t, byID[id])
		if !strings.HasPrefix(got, dedupRefPrefix) || !strings.Contains(got, "call "+target+" (") {
			t.Errorf("%s should reference %s, got %q", id, target, got)
		}
	}

	checkFull("ok1")
	checkRef("ok2", "ok1")
	checkFull("err1")
	checkRef("err2", "err1")
	if !byID["err2"].IsError || byID["err2"].Advisory {
		t.Errorf("err2 lost status flags: isError=%v advisory=%v", byID["err2"].IsError, byID["err2"].Advisory)
	}
	checkFull("adv1")
	checkRef("adv2", "adv1")
	if !byID["adv2"].IsError || !byID["adv2"].Advisory {
		t.Errorf("adv2 lost advisory flags: isError=%v advisory=%v", byID["adv2"].IsError, byID["adv2"].Advisory)
	}
	checkFull("diffArg")
	checkFull("diffTool")
	checkFull("noarg1")
	checkRef("noarg2", "noarg1")
	checkRef("noarg3", "noarg1")
	checkFull("tiny1")
	checkFull("tiny2")
	checkFull("child1")
	checkFull("child2")
	checkFull("topAfterChild")
	if stats.Deduplicated != 5 || stats.SavedBytes <= 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestDedupReferenceExpiryCompactionElisionAndCheckpoint(t *testing.T) {
	a, workdir := newDedupTestApp(t, t.TempDir(), &dedupCapturingLLM{})
	ctx := context.Background()
	sID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sID)
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	payload := strings.Repeat("watch-status-line=healthy\n", 120) // ~3 KB
	payloadJSON, _ := json.Marshal(payload)

	appendCallAndResult := func(msgPrefix, callID string) int64 {
		a.appendPart(ctx, s.ID, actor, msgPrefix+"_a", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: callID, Name: "read", Args: json.RawMessage(`{"path":"status.log"}`)},
		})
		a.appendPart(ctx, s.ID, actor, msgPrefix+"_t", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: callID, Content: payloadJSON},
		})
		evs, _ := a.store.Read(ctx, s.ID, 0)
		return evs[len(evs)-1].Seq
	}

	seq1 := appendCallAndResult("m1", "c1")
	appendCallAndResult("m2", "c2")
	appendCallAndResult("m3", "c3")

	tc := turnCtx{s: s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}

	// Baseline: c1 full, c2 & c3 reference c1.
	evs, _ := a.store.Read(ctx, s.ID, 0)
	req, _ := a.buildStepRequest(ctx, tc, evs, 1, 0)
	byID := toolResultsByCallID(req.Messages)
	if dedupResultText(t, byID["c1"]) != payload {
		t.Fatal("baseline c1 must be full")
	}
	if !strings.Contains(dedupResultText(t, byID["c2"]), "call c1 (") ||
		!strings.Contains(dedupResultText(t, byID["c3"]), "call c1 (") {
		t.Fatal("baseline c2 and c3 must reference c1")
	}

	// Elision anchor protection: elideResultsToTarget must skip c1 while c2/c3 reference it.
	raw := reconstruct(evs)
	a.dedupToolResults(raw)
	if n, _ := a.elideResultsToTarget(ctx, s, actor, evs, raw, 500, 500); n != 0 {
		t.Fatalf("elideResultsToTarget must not elide referenced anchor c1, elided %d", n)
	}

	// 1. Explicit elision of c1 -> c2 regains full content and c3 references c2.
	elideData, _ := json.Marshal(event.ResultElidedData{CallID: "c1", Bytes: len(payloadJSON)})
	if err := a.appendFact(ctx, s.ID, event.TypeResultElided, actor, elideData); err != nil {
		t.Fatal(err)
	}
	evs, _ = a.store.Read(ctx, s.ID, 0)
	req, _ = a.buildStepRequest(ctx, tc, evs, 2, 0)
	byID = toolResultsByCallID(req.Messages)
	if !strings.HasPrefix(dedupResultText(t, byID["c1"]), elideStubPrefix) {
		t.Fatalf("c1 should be elided, got %q", dedupResultText(t, byID["c1"]))
	}
	if dedupResultText(t, byID["c2"]) != payload {
		t.Fatalf("c2 must recover full payload when c1 is elided, got %q", dedupResultText(t, byID["c2"]))
	}
	if !strings.Contains(dedupResultText(t, byID["c3"]), "call c2 (") {
		t.Fatalf("c3 must now reference c2, got %q", dedupResultText(t, byID["c3"]))
	}

	// 2. Compaction drops c1 (fresh session without elision).
	s2ID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s2 := a.sessionInfo(ctx, s2ID)
	appendFor := func(sid session.SessionID, prefix, callID string) int64 {
		a.appendPart(ctx, sid, actor, prefix+"_a", session.RoleAssistant, session.Part{
			Kind:     session.PartToolCall,
			ToolCall: &session.ToolCall{CallID: callID, Name: "read", Args: json.RawMessage(`{"path":"status.log"}`)},
		})
		a.appendPart(ctx, sid, actor, prefix+"_t", session.RoleTool, session.Part{
			Kind:       session.PartToolResult,
			ToolResult: &session.ToolResult{CallID: callID, Content: payloadJSON},
		})
		evs, _ := a.store.Read(ctx, sid, 0)
		return evs[len(evs)-1].Seq
	}
	compSeq1 := appendFor(s2.ID, "k1", "k1")
	_ = seq1
	appendFor(s2.ID, "k2", "k2")
	appendFor(s2.ID, "k3", "k3")
	compData, _ := json.Marshal(event.CompactionData{ReplacesUpToSeq: compSeq1, Summary: "earlier status checked"})
	if err := a.appendFact(ctx, s2.ID, event.TypeCompaction, event.Actor{Kind: event.ActorSystem, ID: "compactor"}, compData); err != nil {
		t.Fatal(err)
	}
	tc2 := turnCtx{s: s2, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	evs, _ = a.store.Read(ctx, s2.ID, 0)
	req, _ = a.buildStepRequest(ctx, tc2, evs, 1, 0)
	byID = toolResultsByCallID(req.Messages)
	if byID["k1"] != nil {
		t.Fatal("k1 should be compacted out of model request")
	}
	if dedupResultText(t, byID["k2"]) != payload {
		t.Fatalf("k2 must recover full payload after compaction drops k1, got %q", dedupResultText(t, byID["k2"]))
	}
	if !strings.Contains(dedupResultText(t, byID["k3"]), "call k2 (") {
		t.Fatalf("k3 must reference k2 after k1 is compacted away, got %q", dedupResultText(t, byID["k3"]))
	}

	// 3. Checkpoint replacement drops earlier call -> next call keeps full content.
	s3ID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s3 := a.sessionInfo(ctx, s3ID)
	appendFor(s3.ID, "p1", "p1")
	cpBody, _ := json.Marshal(event.CheckpointContextData{
		Messages: []session.Message{{
			ID:    "branch-summary",
			Role:  session.RoleAssistant,
			Parts: []session.Part{{Kind: session.PartText, Text: "resumed from selected branch"}},
		}},
		SourceSession: "child-branch",
		Digest:        "digest-1",
		Replace:       true,
	})
	if err := a.appendFact(ctx, s3.ID, event.TypeCheckpointContext, event.Actor{Kind: event.ActorSystem, ID: "checkpoint"}, cpBody); err != nil {
		t.Fatal(err)
	}
	appendFor(s3.ID, "p2", "p2")
	tc3 := turnCtx{s: s3, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	evs, _ = a.store.Read(ctx, s3.ID, 0)
	req, _ = a.buildStepRequest(ctx, tc3, evs, 1, 0)
	byID = toolResultsByCallID(req.Messages)
	if byID["p1"] != nil {
		t.Fatal("p1 should be replaced by checkpoint context")
	}
	if dedupResultText(t, byID["p2"]) != payload {
		t.Fatalf("p2 must keep full payload after checkpoint replacement drops p1, got %q", dedupResultText(t, byID["p2"]))
	}
}

func TestDedupSessionRestartPersistence(t *testing.T) {
	storeDir := t.TempDir()
	workdir := t.TempDir()
	payload := strings.Repeat("restart-status-check=green\n", 40)
	commonPrefix := strings.Repeat("RESTART-CAP-PREFIX-0123456789\n", 2500) // >64 KiB
	big1 := commonPrefix + "TAIL-ONE-1111\n"
	big2 := commonPrefix + "TAIL-TWO-2222\n"

	probe := &dedupProbeTool{
		name:     "restart_probe",
		readOnly: true,
		fn: func(callIdx int, _ json.RawMessage) (session.ToolResult, error) {
			var out string
			switch callIdx {
			case 1, 2:
				out = payload
			case 3, 5:
				out = big1
			case 4:
				out = big2
			}
			b, _ := json.Marshal(out)
			return session.ToolResult{Content: b}, nil
		},
	}

	llm1 := &dedupCapturingLLM{
		steps: [][]port.ProviderEvent{
			dedupToolCallStep("r1", "restart_probe", `{"k":"small"}`),
			dedupToolCallStep("r2", "restart_probe", `{"k":"small"}`),
			dedupToolCallStep("b1", "restart_probe", `{"k":"big"}`),
			dedupToolCallStep("b2", "restart_probe", `{"k":"big"}`),
			dedupToolCallStep("b3", "restart_probe", `{"k":"big"}`),
			textStep("done"),
		},
	}
	store1, err := jsonl.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	reg1 := builtin.Default()
	reg1.Register(probe)
	a1 := New(store1, llm1, reg1, bus.New(), nil, Config{Permission: "allow"})
	ctx := context.Background()
	sID, err := a1.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a1.sessionInfo(ctx, sID)
	if err := a1.Submit(ctx, command.SubmitPrompt{SessionID: s.ID, Parts: []session.Part{{Kind: session.PartText, Text: "run probes"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}}); err != nil {
		t.Fatal(err)
	}
	waitForTerminal(t, a1, s.ID)
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a1.Close(closeCtx); err != nil {
		t.Fatal(err)
	}

	// Simulate full process restart: brand-new store & App on the same storeDir.
	probeAfterRestart := &dedupProbeTool{name: "restart_probe", readOnly: true}
	a2, _ := newDedupTestApp(t, storeDir, &dedupCapturingLLM{}, probeAfterRestart)
	reloaded := a2.sessionInfo(ctx, s.ID)
	evs, err := a2.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	tc := turnCtx{s: reloaded, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	req, _ := a2.buildStepRequest(ctx, tc, evs, 1, 0)
	byID := toolResultsByCallID(req.Messages)

	if dedupResultText(t, byID["r1"]) != payload {
		t.Fatal("after restart r1 must remain full")
	}
	if !strings.Contains(dedupResultText(t, byID["r2"]), "call r1 (") {
		t.Fatalf("after restart r2 must still reference r1, got %q", dedupResultText(t, byID["r2"]))
	}
	if strings.HasPrefix(dedupResultText(t, byID["b2"]), dedupRefPrefix) {
		t.Fatal("after restart b2 (different tail) must NOT be deduplicated")
	}
	if !strings.Contains(dedupResultText(t, byID["b3"]), "call b1 (") {
		t.Fatalf("after restart b3 (identical full output) must reference b1, got %.120q", dedupResultText(t, byID["b3"]))
	}
}

func TestDedupCouncilReceivesCanonicalResults(t *testing.T) {
	payload := "release-gate=PENDING-APPROVAL\n" + strings.Repeat("check=ci-green\n", 30)
	probe := &dedupProbeTool{
		name:     "gate_probe",
		readOnly: true,
		fn: func(_ int, _ json.RawMessage) (session.ToolResult, error) {
			b, _ := json.Marshal(payload)
			return session.ToolResult{Content: b}, nil
		},
	}
	llm := &dedupCapturingLLM{
		steps: [][]port.ProviderEvent{
			dedupToolCallStep("g1", "gate_probe", `{"release":"REL-1"}`),
			dedupToolCallStep("g2", "gate_probe", `{"release":"REL-1"}`),
			textStep("still pending"),
		},
	}
	a, workdir := newDedupTestApp(t, t.TempDir(), llm, probe)
	ctx := context.Background()
	sID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sID)
	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: s.ID, Parts: []session.Part{{Kind: session.PartText, Text: "check release gate"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}}); err != nil {
		t.Fatal(err)
	}
	waitForTerminal(t, a, s.ID)

	// Model request deduplicated g2.
	reqRes := toolResultsByCallID(llm.requests[len(llm.requests)-1].Messages)
	if !strings.HasPrefix(dedupResultText(t, reqRes["g2"]), dedupRefPrefix) {
		t.Fatalf("expected g2 to be deduplicated in model request, got %q", dedupResultText(t, reqRes["g2"]))
	}

	// Council evidence reads canonical events directly and sees both full results.
	evs, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	evidence := turnToolEvidence(evs, 16)
	if strings.Contains(evidence, dedupRefPrefix) {
		t.Fatalf("council evidence must never contain dedup stubs:\n%s", evidence)
	}
	if count := strings.Count(evidence, "release-gate=PENDING-APPROVAL"); count != 2 {
		t.Fatalf("council evidence must preserve both canonical calls, got count=%d:\n%s", count, evidence)
	}
}

// TestDedupReplayBeforeAfterComparison measures cumulative model input bytes and
// additional lookup counts across a multi-step polling trace (and optionally replays
// real JSONL session logs when MAGI_DEDUP_REPLAY is set).
func TestDedupReplayBeforeAfterComparison(t *testing.T) {
	payloadA := "state=WAIT_APPROVAL\n" + strings.Repeat("service=magi healthy=true detail=steady-state-snapshot\n", 300) // ~16.5 KB
	payloadB := "state=APPROVED\n" + strings.Repeat("service=magi healthy=true detail=released-state-snapshot\n", 300)

	seqPayloads := []string{payloadA, payloadA, payloadA, payloadA, payloadB, payloadB}
	probe := &dedupProbeTool{
		name:     "poll_status",
		readOnly: true,
		fn: func(callIdx int, _ json.RawMessage) (session.ToolResult, error) {
			b, _ := json.Marshal(seqPayloads[callIdx-1])
			return session.ToolResult{Content: b}, nil
		},
	}
	var steps [][]port.ProviderEvent
	for i := range seqPayloads {
		steps = append(steps, dedupToolCallStep(fmt.Sprintf("p%d", i+1), "poll_status", `{"target":"release-42"}`))
	}
	steps = append(steps, textStep("release approved"))

	llm := &dedupCapturingLLM{steps: steps}
	a, workdir := newDedupTestApp(t, t.TempDir(), llm, probe)
	ctx := context.Background()
	sID, err := a.CreateSession(ctx, command.CreateSession{Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	s := a.sessionInfo(ctx, sID)
	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: s.ID, Parts: []session.Part{{Kind: session.PartText, Text: "watch release-42"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}}); err != nil {
		t.Fatal(err)
	}
	waitForTerminal(t, a, s.ID)

	evs, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Replay prefix-by-prefix at every assistant step: compare raw vs deduped input bytes.
	var baselineBytes, dedupedBytes, totalDedupHits int
	var baselineToolCalls, dedupToolCalls int
	for i, ev := range evs {
		if ev.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(ev.Data, &d) != nil || d.Role != session.RoleTool || d.Part.ToolResult == nil {
			continue
		}
		prefix := evs[:i+1]
		baseMsgs := reconstruct(prefix)
		dedupMsgs := reconstruct(prefix)
		stats := a.dedupToolResults(dedupMsgs)
		baseRaw, _ := json.Marshal(baseMsgs)
		dedupRaw, _ := json.Marshal(dedupMsgs)
		baselineBytes += len(baseRaw)
		dedupedBytes += len(dedupRaw)
		totalDedupHits += stats.Deduplicated
		baselineToolCalls++
		dedupToolCalls++
	}

	savedBytes := baselineBytes - dedupedBytes
	reductionPct := float64(savedBytes) / float64(baselineBytes) * 100
	extraLookups := probe.CallCount() - len(seqPayloads)
	t.Logf("replay comparison (6 polls A,A,A,A,B,B): baseline=%d B deduped=%d B saved=%d B (%.1f%%) tool_calls=%d extra_lookups=%d step_dedup_hits=%d",
		baselineBytes, dedupedBytes, savedBytes, reductionPct, probe.CallCount(), extraLookups, totalDedupHits)

	if savedBytes <= 0 || reductionPct < 45.0 {
		t.Fatalf("expected substantial replay savings, got saved=%d B (%.1f%%)", savedBytes, reductionPct)
	}
	if extraLookups != 0 || baselineToolCalls != dedupToolCalls {
		t.Fatalf("dedup must not add extra lookups: extra=%d baseline=%d dedup=%d", extraLookups, baselineToolCalls, dedupToolCalls)
	}

	// Optional local real-session JSONL replay when MAGI_DEDUP_REPLAY is set.
	for _, path := range filepath.SplitList(os.Getenv("MAGI_DEDUP_REPLAY")) {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var fileEvs []event.Event
		dec := json.NewDecoder(f)
		for {
			var e event.Event
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				f.Close()
				t.Fatal(err)
			}
			fileEvs = append(fileEvs, e)
		}
		f.Close()
		baseMsgs := reconstruct(fileEvs)
		dedupMsgs := reconstruct(fileEvs)
		stats := dedupToolResultsWith(dedupMsgs, func(name string) bool {
			return readOnlyTools[name] || strings.Contains(name, "overview") || strings.Contains(name, "list") || strings.Contains(name, "inspect")
		})
		b0, _ := json.Marshal(baseMsgs)
		b1, _ := json.Marshal(dedupMsgs)
		t.Logf("local replay %s: baseline=%d B deduped=%d B saved=%d B hits=%d",
			filepath.Base(path), len(b0), len(b1), len(b0)-len(b1), stats.Deduplicated)
	}
}
