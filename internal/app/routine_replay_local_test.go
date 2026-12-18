package app

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func eventsForReplay(q string, turn int) []event.Event {
	data, _ := json.Marshal(event.PromptSubmittedData{Parts: []session.Part{{Kind: session.PartText, Text: q}}})
	return []event.Event{{Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser}, Seq: int64(turn), Data: data}}
}

type replayRoutineReport struct {
	Name                  string
	FirstTurn             int
	FollowupTurns         int
	NaturalEligible       int
	NaturalShown          int
	NaturalRelevantShown  int
	NaturalRepeated       int
	NaturalMatched        int
	Loaded                int
	Called                int
	DirectExec            int
	Succeeded             int
	Failed                int
	OriginQuery           bool
	OriginRank            int
	EstSavedCalls         int
	EstExposureTokens     int
	EstAuthoringTokens    int
	EstNetPerRunTokens    int
	ActualRuns            int
	ActualFailed          int
	MeasuredCohorts       int
	ActualAuthoringTokens int
	ActualNetTokens       string
}

type replaySummary struct {
	Turns     int
	Steps     int
	Saved     int
	Skills    int
	PeakBytes int
	Routines  map[string]*replayRoutineReport
	StatsLog  string
}

func parseStatsKV(line string) map[string]string {
	out := map[string]string{}
	for _, field := range strings.Fields(line) {
		if k, v, ok := strings.Cut(field, "="); ok {
			out[k] = v
		}
	}
	return out
}

func parseStatsInt(m map[string]string, key string) int {
	var v int
	fmt.Sscanf(m[key], "%d", &v)
	return v
}

func replayRoutineEvents(t *testing.T, events []event.Event) replaySummary {
	t.Helper()
	prompts := map[int]string{}
	for _, e := range events {
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			prompts[len(prompts)+1] = lastUserPromptText([]event.Event{e})
		}
	}
	steps := stepsOfMode(events, false, true)
	if len(steps) == 0 {
		return replaySummary{Routines: map[string]*replayRoutineReport{}}
	}
	responses := map[string]int{}
	for _, s := range steps {
		responses[s.ResponseID]++
	}
	steps = steps[max(0, len(steps)-300):]
	data := t.TempDir()
	r := newRoutineRig(t, data, routineFile)
	defer r.host.Unload("dummy-plug")
	reports := map[string]*replayRoutineReport{}
	count, peakBytes := 0, 0
	for turn := steps[0].Turn; turn <= len(prompts); turn++ {
		count++
		q := prompts[turn]
		r.fire("user_message", "text", q)
		r.a.resetTurnPrompt(r.sid)
		allSkills := r.a.availableSkills(r.s.Workdir)
		ranked := r.a.rankRoutines(r.sid, r.s.Workdir, q, allSkills)
		eligibleSet := map[string]bool{}
		for _, m := range ranked {
			eligibleSet[m.name] = true
		}
		hints := r.a.stepSystemFor(r.sid, AgentSpec{Name: "main"}, r.s.Workdir, eventsForReplay(q, turn), map[string]bool{"skill": true, "run_routine": true}, 0)
		if start := strings.LastIndex(hints, "\n\n# Available routine skills"); start >= 0 {
			peakBytes = max(peakBytes, len(hints)-start)
		}
		var shownPairs []string
		var eligibleNames []string
		for name := range reports {
			if eligibleSet[name] {
				eligibleNames = append(eligibleNames, name)
			}
			if idx := strings.Index(hints, "\n- "+name+".routine:"); idx >= 0 {
				rest := hints[idx+1:]
				if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
					rest = rest[:nl]
				}
				shownPairs = append(shownPairs, fmt.Sprintf("%s=%d", name, len(rest)+1))
			}
		}
		if len(eligibleNames) > 0 || len(shownPairs) > 0 {
			r.fire("routine_impressions", "request", fmt.Sprint(turn), "eligible", strings.Join(eligibleNames, ","), "shown", strings.Join(shownPairs, ","))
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
		for name, item := range reports {
			item.FollowupTurns++
			eligible := eligibleSet[name]
			shown := strings.Contains(hints, name+".routine:")
			if eligible {
				item.NaturalEligible++
			}
			if shown {
				item.NaturalShown++
			}
			if eligible && shown {
				item.NaturalRelevantShown++
			}
			if trace.Direct[name] {
				item.NaturalRepeated++
				if shown {
					item.NaturalMatched++
				}
			}
		}
		for _, s := range r.a.availableSkills(r.s.Workdir) {
			name := strings.TrimSuffix(s.Name, ".routine")
			if routineSkillFile(s) && reports[name] == nil {
				reports[name] = &replayRoutineReport{Name: name, FirstTurn: turn, ActualNetTokens: "none"}
			}
		}
	}
	if strings.Contains(r.logs.text(), "on(tool_finished):") {
		t.Fatal("tool observer error")
	}
	// Probe originating requests separately after natural replay ends.
	finalSkills := r.a.availableSkills(r.s.Workdir)
	for name, item := range reports {
		ranked := r.a.rankRoutines(r.sid, r.s.Workdir, prompts[item.FirstTurn], finalSkills)
		for idx, h := range ranked {
			if h.name == name {
				item.OriginQuery = true
				item.OriginRank = idx + 1
				break
			}
		}
	}
	// Collect routine-stats to separate replay estimates from actual execution records.
	statsLog := ""
	if err := r.command(t, "routine-stats"); err == nil {
		statsLog = r.logs.text()
		for _, line := range strings.Split(statsLog, "\n") {
			line = strings.TrimPrefix(strings.TrimSpace(line), "[dummy-plug] ")
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			item := reports[fields[0]]
			if item == nil {
				continue
			}
			kv := parseStatsKV(line)
			item.Loaded = parseStatsInt(kv, "loaded")
			item.Called = parseStatsInt(kv, "called")
			item.DirectExec = parseStatsInt(kv, "direct_exec")
			item.Succeeded = parseStatsInt(kv, "succeeded")
			item.Failed = parseStatsInt(kv, "failed")
			item.EstSavedCalls = parseStatsInt(kv, "est_saved_calls")
			item.EstExposureTokens = parseStatsInt(kv, "est_exposure_tokens")
			item.EstAuthoringTokens = parseStatsInt(kv, "est_authoring_tokens")
			item.EstNetPerRunTokens = parseStatsInt(kv, "est_net_per_run_tokens")
			item.ActualRuns = parseStatsInt(kv, "actual_runs")
			item.ActualFailed = parseStatsInt(kv, "failed")
			item.MeasuredCohorts = parseStatsInt(kv, "measured_cohorts")
			item.ActualAuthoringTokens = parseStatsInt(kv, "actual_authoring_tokens")
			if v, ok := kv["estimated_net_input_tokens"]; ok {
				item.ActualNetTokens = v
			}
		}
	}
	routines, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/*/routine.md"))
	return replaySummary{
		Turns:     count,
		Steps:     len(steps),
		Saved:     len(routines),
		Skills:    len(reports),
		PeakBytes: peakBytes,
		Routines:  reports,
		StatsLog:  statsLog,
	}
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
			dec := json.NewDecoder(file)
			for {
				var e event.Event
				if err := dec.Decode(&e); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				events = append(events, e)
			}
			sum := replayRoutineEvents(t, events)
			if sum.Steps == 0 {
				t.Skip("no tool calls")
			}
			t.Logf("turns=%d steps=%d saved=%d skills=%d peak_bytes=%d", sum.Turns, sum.Steps, sum.Saved, sum.Skills, sum.PeakBytes)
			names := make([]string, 0, len(sum.Routines))
			for name := range sum.Routines {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				item := sum.Routines[name]
				t.Logf("%s first=%d followup_turns=%d natural_eligible=%d natural_shown=%d natural_relevant_shown=%d natural_repeated=%d natural_matched=%d loaded=%d called=%d direct_exec=%d succeeded=%d failed=%d origin_query=%t origin_rank=%d est_saved_calls=%d est_exposure_tokens=%d est_authoring_tokens=%d est_net_per_run_tokens=%d actual_runs=%d measured_cohorts=%d actual_net_tokens=%s",
					name, item.FirstTurn, item.FollowupTurns,
					item.NaturalEligible, item.NaturalShown, item.NaturalRelevantShown, item.NaturalRepeated, item.NaturalMatched,
					item.Loaded, item.Called, item.DirectExec, item.Succeeded, item.Failed,
					item.OriginQuery, item.OriginRank,
					item.EstSavedCalls, item.EstExposureTokens, item.EstAuthoringTokens, item.EstNetPerRunTokens,
					item.ActualRuns, item.MeasuredCohorts, item.ActualNetTokens)
			}
		})
	}
}
