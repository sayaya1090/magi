package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func TestResultPreviewAndRecall(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	ctx := context.Background()
	body := "exit 1\noutput: original.log (12000 bytes — all of it is above)\n" + strings.Repeat("테스트 진행\n", 500) + "important hidden text\nline before\nFAIL sample\nline after\n" + strings.Repeat("완료\n", 900) + "end"
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	c := callPart("one", "bash", "")
	result := resultPart("one", body)
	result.ToolResult.IsError = true
	r.a.appendPart(ctx, r.sid, actor, "one", session.RoleAssistant, c)
	r.a.appendPart(ctx, r.sid, actor, "two", session.RoleTool, result)
	evs, _ := r.a.store.Read(ctx, r.sid, 0)
	tc := turnCtx{s: r.s, agent: AgentSpec{Name: "main"}, runStart: time.Now(), guard: newRunGuard(nil)}
	// Before used (no following assistant message), the model sees the full output.
	reqBefore, _ := r.a.buildStepRequest(ctx, tc, evs, 1, 0)
	var unread string
	for _, m := range reqBefore.Messages {
		for _, p := range m.Parts {
			if x := p.ToolResult; x != nil {
				json.Unmarshal(x.Content, &unread)
			}
		}
	}
	if unread != body {
		t.Fatalf("unread result should not be folded before use: got %d bytes, want %d", len(unread), len(body))
	}
	// Once an assistant response consumes the result, main-model projection folds it into a short stub + recall link.
	r.a.appendPart(ctx, r.sid, actor, "three", session.RoleAssistant, session.Part{Kind: session.PartText, Text: "saw the failure"})
	evs, _ = r.a.store.Read(ctx, r.sid, 0)
	req, _ := r.a.buildStepRequest(ctx, tc, evs, 2, 0)
	topic := outputTopic(result.ToolResult)
	var preview string
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if x := p.ToolResult; x != nil {
				if !x.IsError {
					t.Fatal("lost exit status")
				}
				json.Unmarshal(x.Content, &preview)
			}
		}
	}
	if !utf8.ValidString(preview) || strings.Contains(preview, "important hidden text") || !strings.Contains(preview, topic) || !strings.Contains(preview, "recall_context") || len(preview) > 512 {
		t.Fatalf("folded stub %d bytes: %.250s", len(preview), preview)
	}
	got, err := r.a.recallContext(ctx, r.sid, topic, tc.guard)
	if err != nil || got != body {
		t.Fatalf("recall: %v %.100s", err, got)
	}
	if again, _ := r.a.recallContext(ctx, r.sid, topic, tc.guard); !strings.Contains(again, "already recalled") {
		t.Fatal("dedupe")
	}
	if _, err := recallOutput(nil, topic, nil); err == nil {
		t.Fatal("cross-session output")
	}
	tc.agent = AgentSpec{Name: "restricted", Tools: []string{"bash", "dummy_plug"}}
	req, _ = r.a.buildStepRequest(ctx, tc, evs, 2, 0)
	buf, _ := json.Marshal(req.Messages)
	if !strings.Contains(string(buf), "important hidden text") {
		t.Fatal("restricted agent lost original")
	}
}

func TestDummyPlugSelectLines(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	out, _, bad := r.call(t, "lines", "dummy_plug", map[string]any{"script": `local text="x.1\nx21\nx.3"
 local lines,n=select_lines(text,"x.",1)
 assert(n==2 and lines=="x.1")
 local none,total=select_lines(text,"x",0)
 assert(total==3 and none=="")
 print(lines,n)`}, "allow")
	if bad || !strings.Contains(out, "x.1") {
		t.Fatal(out)
	}
}

// Opt-in replay. No tools or model calls are made. One assistant message
// approximates one request. First delivery is priced at 1 and repeats at .1.
// Replays preserve historical elision and compaction boundaries.
func TestResultPreviewReplayLocal(t *testing.T) {
	paths := filepath.SplitList(os.Getenv("MAGI_ROUTINE_REPLAY"))
	if len(paths) == 0 {
		t.Skip("set MAGI_ROUTINE_REPLAY")
	}
	var total, gross, restore, window, extra, overhead float64
	for i, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(f)
		type saving struct {
			seq                      int64
			bytes, original, partial int
			delivered                bool
		}
		live := map[string]*saving{}
		calls := map[string]session.Part{}
		seen := map[string]bool{}
		var first, cached, repeats, selected, selectedRepeats, count, original, input, output, hit, requests int
		for {
			var e event.Event
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			switch e.Type {
			case event.TypeTurnFinished:
				var d event.TurnFinishedData
				json.Unmarshal(e.Data, &d)
				input += d.Usage.In
				output += d.Usage.Out
				hit += d.Usage.Cached
			case event.TypeCompaction:
				var d event.CompactionData
				if json.Unmarshal(e.Data, &d) == nil && !event.CompactionSummaryError(d.Summary) {
					for id, v := range live {
						if v.seq <= d.ReplacesUpToSeq {
							delete(live, id)
						}
					}
				}
			case event.TypeResultElided:
				var d event.ResultElidedData
				json.Unmarshal(e.Data, &d)
				delete(live, d.CallID)
			case event.TypePartAppended:
				var d event.PartAppendedData
				if json.Unmarshal(e.Data, &d) != nil {
					continue
				}
				p := d.Part
				if c := p.ToolCall; c != nil {
					if c.Parent != "" {
						continue
					}
					calls[c.CallID] = p
				}
				if d.Role == session.RoleAssistant && d.MessageID != "" && !seen[d.MessageID] {
					seen[d.MessageID] = true
					requests++
					for _, v := range live {
						if v.delivered {
							cached += v.bytes
							repeats += v.original
							selectedRepeats += v.partial
						} else {
							first += v.bytes
							original += v.original
							selected += v.partial
							count++
							v.delivered = true
						}
					}
				}
				if r := p.ToolResult; r != nil && d.Role == session.RoleTool {
					delete(live, r.CallID)
					msgs := []session.Message{{Role: session.RoleAssistant, Parts: []session.Part{calls[r.CallID]}}, {Role: session.RoleTool, Parts: []session.Part{p}}}
					resultPreviews{}.apply(msgs)
					if after := msgs[1].Parts[0].ToolResult; after != r {
						a, b := len(resultText(r.Content)), len(resultText(after.Content))
						text := resultText(r.Content)
						start := max(1, (lineCount(text)-20)/2+1)
						part, err := selectOutput(text, fmt.Sprintf("L%d-%d", start, start+19))
						if err != nil {
							t.Fatal(err)
						}
						live[r.CallID] = &saving{e.Seq, a - b, a, len(part), false}
					}
				}
			}
		}
		f.Close()
		// Sensitivity model. Four bytes per token, cache at 10%, output at 5x.
		// A restored output stays as long as the original. An extra model step
		// costs the historical mean for this session. Budget 112 extra prompt
		// tokens per step for the helper and lookup instructions.
		if requests == 0 {
			continue
		}
		cost := float64(input+5*output) - 0.9*float64(hit)
		total += cost
		gross += (float64(first) + 0.1*float64(cached)) / 4
		restore += (float64(original) + 0.1*float64(repeats)) / 4
		extra += cost * float64(count) / float64(requests)
		window += (float64(selected) + .1*float64(selectedRepeats)) / 4
		overhead += 112 * float64(requests)
		t.Logf("project=%d previews=%d requests=%d selected=%d original=%d first_saved=%d repeat_saved=%d repeats=%d input=%d cached=%d output=%d", i, count, requests, selected, original, first, cached, repeats, input, hit, output)
	}
	if total <= 0 || gross <= 0 {
		return
	}
	for _, steps := range []float64{1, 2} {
		for _, mode := range []string{"full", "20-lines"} {
			penalty := restore + steps*extra
			if mode == "20-lines" {
				penalty = window + steps*extra
			}
			for _, rate := range []float64{0, .05, .10, .20} {
				net := gross - rate*penalty
				t.Logf("mode=%s extra_steps=%.0f recall=%.0f%% net=%.3f..%.3f%% break_even=%.2f..%.2f%%", mode, steps, rate*100, 100*(net-overhead)/total, 100*(net-.1*overhead)/total, 100*(gross-overhead)/penalty, 100*(gross-.1*overhead)/penalty)
			}
		}
	}

}

func TestPreviewScope(t *testing.T) {
	text := strings.Repeat("x", previewThreshold+1)
	for _, tc := range []struct {
		name, body                      string
		background, inner, used, folded bool
	}{
		{"bash", text, false, false, false, false},
		{"bash", text, false, false, true, true},
		{"bash", text + "\noutput: path", true, false, true, false},
		{"read", text, false, false, false, false},
		{"read", text, false, false, true, true},
		{"dummy_plug", text, false, true, true, false},
		{"dummy_plug", "short", false, false, true, false},
		{"dummy_plug", text, false, false, true, true},
		{"run_routine", `{"data":"` + text + `"}`, false, false, true, true},
		{"run_routine", text, false, false, true, true},
	} {
		c := callPart("call", tc.name, "")
		if tc.inner {
			c.ToolCall.Parent = "outer"
		}
		p := resultPart("call", tc.body)
		p.ToolResult.Background = tc.background
		msgs := []session.Message{{Role: session.RoleAssistant, Parts: []session.Part{c}}, {Role: session.RoleTool, Parts: []session.Part{p}}}
		if tc.used {
			msgs = append(msgs, session.Message{Role: session.RoleAssistant, Parts: []session.Part{{Kind: session.PartText, Text: "noted"}}})
		}
		resultPreviews{}.apply(msgs)
		if (msgs[1].Parts[0].ToolResult != p.ToolResult) != tc.folded {
			t.Errorf("unexpected fold=%v (want %v) for %s used=%v", msgs[1].Parts[0].ToolResult != p.ToolResult, tc.folded, tc.name, tc.used)
		}
	}
}

func TestPreviewRestoresElidedOutputThroughTool(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	ctx := context.Background()
	actor := event.Actor{Kind: event.ActorAgent, ID: "coder"}
	r.a.appendPart(ctx, r.sid, actor, "script-call", session.RoleAssistant, callPart("script", "dummy_plug", ""))
	body, _, bad := r.call(t, "script", "dummy_plug", map[string]any{"script": `print(string.rep("item\n",2000))`}, "allow")
	if bad || len(body) <= previewThreshold {
		t.Fatalf("script failed: %v, size=%d", bad, len(body))
	}
	evs, err := r.a.store.Read(ctx, r.sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs := reconstruct(evs)
	var topic string
	for p := range allRecallCandidates(msgs) {
		topic = outputTopic(p.ToolResult)
	}
	if topic == "" {
		t.Fatal("missing script result")
	}
	data, _ := json.Marshal(event.ResultElidedData{CallID: "script", Bytes: len(body)})
	if err := r.a.appendFact(ctx, r.sid, event.TypeResultElided, actor, data); err != nil {
		t.Fatal(err)
	}
	r.a.activateTools(r.sid, []string{"recall_context"})
	got, _, bad := r.call(t, "restore", "recall_context", map[string]any{"topic": topic}, "allow")
	if bad || got != body {
		t.Fatalf("restore failed: %v, %.100s", bad, got)
	}
}

func TestPartialPreviewRecall(t *testing.T) {
	body := strings.Repeat("x\n", 4000) + "a.b\naxb\na.b\nend\n"
	r := newRoutineRig(t, t.TempDir(), routineFile)
	ctx := context.Background()
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	result := resultPart("out", body)
	r.a.appendPart(ctx, r.sid, actor, "a", session.RoleAssistant, callPart("out", "dummy_plug", ""))
	r.a.appendPart(ctx, r.sid, actor, "b", session.RoleTool, result)
	topic := outputTopic(result.ToolResult)
	guard := newRunGuard(nil)
	for selector, want := range map[string]string{
		"#L4002-4003": "4002 | axb\n4003 | a.b\n",
		"#find=a.b":   "4000 | x\n4001 | a.b\n4002 | axb\n4003 | a.b\n4004 | end\n[2 matching lines]",
		"#find=none":  "[0 matching lines]",
		"":            body,
	} {
		got, err := r.a.recallContext(ctx, r.sid, topic+selector, guard)
		if err != nil || got != want {
			t.Fatalf("%s %v %.150s", selector, err, got)
		}
	}
	for _, bad := range []string{"L2-1", "L0", "L999999", "find=", "all"} {
		if _, err := selectOutput(body, bad); err == nil {
			t.Fatal(bad)
		}
	}
	got, _ := selectOutput(strings.Repeat("가", 4000), "L1")
	if len(got) > 4096 || !utf8.ValidString(got) || !strings.Contains(got, "cut at line") {
		t.Fatal(len(got))
	}
}

func TestDummyPlugCallEach(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.put(t, "docs/a.txt", []byte("some needle"))
	r.put(t, "docs/b.txt", []byte("other"))
	out, _, bad := r.call(t, "each", "dummy_plug", map[string]any{"script": `
local paths=json_decode(assert(call_tool("glob",{path="docs",pattern="*.txt"})))
assert(#paths==2)
paths[3]="docs/missing"
local rows=call_each(paths,"read",function(p) return {path=p} end)
assert(#rows==3 and not rows[3].ok and rows[3].error)
for i,row in ipairs(rows) do
 if row.ok then
  local _,n=select_lines(row.text,"needle",0)
  if n>0 then print(paths[i],n) end
 end
end
assert(#call_each({},"read",function() error("empty") end)==0)
assert(not pcall(call_each,{[2]="b"},"read",function(p) return {path=p} end))
`}, "allow")
	if bad || !strings.Contains(out, "a.txt") || strings.Contains(out, "b.txt") {
		t.Fatal(out)
	}
}
