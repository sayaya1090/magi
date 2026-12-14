package app

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func eventsForReplay(q string, turn int) []event.Event {
	data, _ := json.Marshal(event.PromptSubmittedData{Parts: []session.Part{{Kind: session.PartText, Text: q}}})
	return []event.Event{{Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser}, Seq: int64(turn), Data: data}}
}

// TestRoutineReplayLocal is an opt-in, forward-only diagnostic. The rig only
// receives observations. Never execute recorded scripts or print prompt text.
// Probe the originating request separately after measuring natural retrieval.
func TestRoutineReplayLocal(t *testing.T) {
	paths := filepath.SplitList(os.Getenv("MAGI_ROUTINE_REPLAY"))
	if len(paths) == 0 {
		t.Skip("supply one or more session JSONL files in MAGI_ROUTINE_REPLAY")
	}
	for i, path := range paths {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var events []event.Event
			prompts := map[int]string{}
			dec := json.NewDecoder(file)
			for {
				var e event.Event
				if err := dec.Decode(&e); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				events = append(events, e)
				if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
					prompts[len(prompts)+1] = lastUserPromptText([]event.Event{e})
				}
			}
			steps := stepsOfMode(events, false, true)
			if len(steps) == 0 {
				t.Skip("no tool calls")
			}
			responses := map[string]int{}
			for _, s := range steps {
				responses[s.ResponseID]++
			}
			steps = steps[max(0, len(steps)-300):]
			data := t.TempDir()
			r := newRoutineRig(t, data, routineFile)
			defer r.host.Unload("dummy-plug")
			type stats struct {
				first                    int
				shown, repeated, matched int
			}
			observed := map[string]*stats{}
			count, peakBytes := 0, 0
			for turn := steps[0].Turn; turn <= len(prompts); turn++ {
				count++
				q := prompts[turn]
				r.fire("user_message", "text", q)
				r.a.resetTurnPrompt(r.sid)
				hints := r.a.stepSystemFor(r.sid, AgentSpec{Name: "main"}, r.s.Workdir, eventsForReplay(q, turn), map[string]bool{"skill": true, "run_routine": true}, 0)
				if start := strings.LastIndex(hints, "\n\n# Available routine skills"); start >= 0 {
					peakBytes = max(peakBytes, len(hints)-start)
				}
				for _, s := range steps {
					if s.Turn != turn || s.Pending || s.ResponseID == "" {
						continue
					}
					width := responses[s.ResponseID]
					batch := ""
					if width > 1 {
						batch = s.ResponseID
					}
					items := ""
					if s.Name == "glob" || s.Name == "grep" {
						items = observedSearchItems(r.s.Workdir, s.Name, session.ToolResult{Content: json.RawMessage(s.Output)})
					}
					r.fire("tool_finished", "tool", s.Name, "order_known", fmt.Sprint(width == 1), "ok", fmt.Sprint(!s.Failed), "args", string(s.Args), "response_id", s.ResponseID, "parallel_batch", batch, "parallel_size", fmt.Sprint(width), "call_id", fmt.Sprint(s.CallOrder), "glob_items", items)
				}
				r.fire("turn_finished")
				raw, err := os.ReadFile(filepath.Join(data, "plugin-data", "dummy-plug.json"))
				if err != nil {
					t.Fatal(err)
				}
				var state map[string]json.RawMessage
				if err := json.Unmarshal(raw, &state); err != nil {
					t.Fatal(err)
				}
				var trace struct{ Direct map[string]bool }
				if err := json.Unmarshal(state["routine_trace:"+string(r.sid)], &trace); err != nil {
					t.Fatal(err)
				}
				for name, item := range observed {
					shown := strings.Contains(hints, name+".routine:")
					if shown {
						item.shown++
					}
					if trace.Direct[name] {
						item.repeated++
						if shown {
							item.matched++
						}
					}
				}
				for _, s := range r.a.availableSkills(r.s.Workdir) {
					name := strings.TrimSuffix(s.Name, ".routine")
					if routineSkillFile(s) && observed[name] == nil {
						observed[name] = &stats{first: turn}
					}
				}
			}
			if strings.Contains(r.logs.text(), "on(tool_finished):") {
				t.Fatal("tool observer error")
			}
			routines, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/*/routine.md"))
			t.Logf("turns=%d steps=%d saved=%d skills=%d peak_bytes=%d", count, len(steps), len(routines), len(observed), peakBytes)
			for name, item := range observed {
				probe := false
				for _, h := range r.a.rankRoutines(r.sid, r.s.Workdir, prompts[item.first], r.a.availableSkills(r.s.Workdir)) {
					if h.name == name {
						probe = true
					}
				}
				t.Logf("%s first=%d shown=%d repeated=%d matched=%d origin_query=%t", name, item.first, item.shown, item.repeated, item.matched, probe)
			}
		})
	}
}
