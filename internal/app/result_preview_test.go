package app

import (
	"context"
	"encoding/json"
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
	req, _ := r.a.buildStepRequest(ctx, tc, evs, 1, 0)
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
	if !utf8.ValidString(preview) || strings.Contains(preview, "important hidden text") || !strings.Contains(preview, "line before\nFAIL sample\nline after") || !strings.Contains(preview, topic) || !strings.HasSuffix(preview, "end") || len(preview) > 4000 {
		t.Fatalf("preview %d bytes: %.250s", len(preview), preview)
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
	var total, gross, restore, extra, overhead float64
	for i, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(f)
		type saving struct {
			seq             int64
			bytes, original int
			delivered       bool
		}
		live := map[string]*saving{}
		calls := map[string]session.Part{}
		seen := map[string]bool{}
		var first, cached, repeats, count, original, input, output, hit, requests int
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
						} else {
							first += v.bytes
							original += v.original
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
						live[r.CallID] = &saving{e.Seq, a - b, a, false}
					}
				}
			}
		}
		f.Close()
		// Sensitivity model. Four bytes per token, cache at 10%, output at 5x.
		// A restored output stays as long as the original. An extra model step
		// costs the historical mean for this session. Budget 64 extra prompt
		// tokens per step for the helper and lookup instructions.
		if requests == 0 {
			continue
		}
		cost := float64(input+5*output) - 0.9*float64(hit)
		total += cost
		gross += (float64(first) + 0.1*float64(cached)) / 4
		restore += (float64(original) + 0.1*float64(repeats)) / 4
		extra += cost * float64(count) / float64(requests)
		overhead += 64 * float64(requests)
		t.Logf("project=%d previews=%d requests=%d original=%d first_saved=%d repeat_saved=%d repeats=%d input=%d cached=%d output=%d", i, count, requests, original, first, cached, repeats, input, hit, output)
	}
	if total <= 0 || gross <= 0 {
		return
	}
	for _, steps := range []float64{1, 2} {
		penalty := restore + steps*extra
		for _, rate := range []float64{0, .05, .10, .20} {
			net := gross - rate*penalty
			t.Logf("extra_steps=%.0f recall=%.0f%% net=%.3f..%.3f%% break_even=%.2f..%.2f%%", steps, rate*100, 100*(net-overhead)/total, 100*(net-.1*overhead)/total, 100*(gross-overhead)/penalty, 100*(gross-.1*overhead)/penalty)
		}
	}
}

func TestPreviewScope(t *testing.T) {
	text := strings.Repeat("x", previewThreshold+1)
	for _, tc := range []struct {
		name, body                 string
		background, inner, preview bool
	}{
		{"bash", text, false, false, false},
		{"bash", text + "\n@@ -1 +2 @@\n+change\noutput: path", false, false, false},
		{"bash", "diff --git a/a b/a\n" + text + "\noutput: path", false, false, false},
		{"bash", text + "\noutput: path", true, false, false},
		{"read", text, false, false, false},
		{"dummy_plug", text, false, true, false},
		{"dummy_plug", "short", false, false, false},
		{"dummy_plug", text, false, false, true},
		{"run_routine", `{"data":"` + text + `"}`, false, false, false},
		{"run_routine", text, false, false, true},
	} {
		c := callPart("call", tc.name, "")
		if tc.inner {
			c.ToolCall.Parent = "outer"
		}
		p := resultPart("call", tc.body)
		p.ToolResult.Background = tc.background
		msgs := []session.Message{{Role: session.RoleAssistant, Parts: []session.Part{c}}, {Role: session.RoleTool, Parts: []session.Part{p}}}
		resultPreviews{}.apply(msgs)
		if (msgs[1].Parts[0].ToolResult != p.ToolResult) != tc.preview {
			t.Errorf("unexpected preview for %s", tc.name)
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
	for p := range previewCandidates(msgs) {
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
