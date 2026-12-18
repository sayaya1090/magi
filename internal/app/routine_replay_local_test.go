package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	luaplugin "github.com/sayaya1090/magi/internal/adapter/plugin/lua"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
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

type routineReplaySummary struct {
	Turns     int
	Steps     int
	Saved     int
	Skills    int
	PeakBytes int
	Routines  map[string]*replayRoutineReport
	StatsLog  string
}

type replaySkillStats struct {
	First                    int
	Shown, Repeated, Matched int
}

type replayRoutine struct {
	Name            string
	Source          string
	Binding         string // "bound" or "manual"
	Tools           string
	RequiredInputs  int
	SavedRoundTrips int
	Path            string
}

type replayDiagnostic struct {
	ID                  string   `json:"id"`
	Kind                string   `json:"kind"`
	Tools               []string `json:"tools"`
	Edges               []string `json:"edges"`
	Status              string   `json:"status"`
	Reason              string   `json:"reason"`
	Routine             string   `json:"routine"`
	Occurrences         int      `json:"occurrences"`
	SavedRoundTrips     int      `json:"saved_round_trips"`
	RequiredInputs      int      `json:"required_inputs"`
	UnboundArgs         int      `json:"unbound_args"`
	SkippedExplorations int      `json:"skipped_explorations"`
}

type replaySummary struct {
	Turns                int
	Steps                int
	Saved                int
	BoundSaved           int
	ManualSaved          int
	Skills               int
	PeakBytes            int
	TotalSavedRoundTrips int
	TotalRequiredInputs  int
	Routines             []replayRoutine
	Reports              map[string]*replayRoutineReport
	StatsLog             string
	Diagnostics          []replayDiagnostic
	DropReasons          map[string]int
	Observed             map[string]*replaySkillStats
	Prompts              map[int]string
	DataDir              string
	Workdir              string
	Rig                  *routineRig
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

func parseRoutineSummary(path string, savings map[string]struct{ Steps int }) replayRoutine {
	raw, err := os.ReadFile(path)
	if err != nil {
		return replayRoutine{Path: path}
	}
	text := string(raw)
	head, _, _ := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---")
	meta := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	name := filepath.Base(filepath.Dir(path))
	reqInputs := 0
	binding := "bound"
	if meta["inputs"] != "" {
		var schema struct {
			Required   []string       `json:"required"`
			Properties map[string]any `json:"properties"`
		}
		if json.Unmarshal([]byte(meta["inputs"]), &schema) == nil {
			reqInputs = len(schema.Required)
			if _, hasStep2 := schema.Properties["step2"]; hasStep2 && !strings.HasPrefix(meta["description"], "Write and read the same file:") {
				binding = "manual"
			}
		}
	}
	savedRT := max(0, savings[name].Steps-1)
	if strings.HasPrefix(meta["description"], "Parallel readers:") {
		savedRT = 0
	}
	return replayRoutine{
		Name:            name,
		Source:          meta["source"],
		Binding:         binding,
		Tools:           meta["tools"],
		RequiredInputs:  reqInputs,
		SavedRoundTrips: savedRT,
		Path:            path,
	}
}

func replayRoutineEvents(t *testing.T, events []event.Event) routineReplaySummary {
	t.Helper()
	sum := replaySessionEvents(t, events, nil)
	return routineReplaySummary{
		Turns:     sum.Turns,
		Steps:     sum.Steps,
		Saved:     sum.Saved,
		Skills:    sum.Skills,
		PeakBytes: sum.PeakBytes,
		Routines:  sum.Reports,
		StatsLog:  sum.StatsLog,
	}
}

// replaySessionEvents performs a forward-only, observation-only replay of a
// recorded event stream. No recorded command or external write is ever run.
func replaySessionEvents(t *testing.T, events []event.Event, readOnlyTools map[string]bool) replaySummary {
	t.Helper()
	prompts := map[int]string{}
	for _, e := range events {
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			prompts[len(prompts)+1] = lastUserPromptText([]event.Event{e})
		}
	}
	steps := stepsOfMode(events, false, true)
	if len(steps) == 0 {
		return replaySummary{
			Prompts:     prompts,
			Reports:     map[string]*replayRoutineReport{},
			DropReasons: map[string]int{},
			Observed:    map[string]*replaySkillStats{},
		}
	}
	for i := range steps {
		if readOnlyTools[steps[i].Name] {
			steps[i].ReadOnly = true
		}
	}
	responses := map[string]int{}
	for _, s := range steps {
		if s.ResponseID != "" {
			responses[s.ResponseID]++
		}
	}
	steps = steps[max(0, len(steps)-300):]
	data := t.TempDir()

	// Build rig with forward-only RecentSteps (never exposes future turns).
	a, sid, _ := newWorkflowApp(t, nil, &scriptPlatform{}, Config{Permission: "ask", Interactive: true, AnswerWait: 5 * time.Second})
	ctx := context.Background()
	s := a.sessionInfo(ctx, sid)
	logs := &logBuf{}
	currentTurn := 0
	recent := func(context.Context, string, int) ([]port.SessionSteps, error) {
		var prefix []port.ChildStep
		for _, st := range steps {
			if st.Turn <= currentTurn {
				prefix = append(prefix, st)
			}
		}
		return []port.SessionSteps{{Session: string(sid), Steps: prefix}}, nil
	}
	host := luaplugin.NewHostWithConfig(luaplugin.HostConfig{
		ToolSink:    a.tools.(luaplugin.ToolSink),
		DataDir:     data,
		Runtime:     luaplugin.RuntimeInfo{Workdir: s.Workdir},
		Logf:        logs.add,
		ContextReg:  a,
		Notify:      a.PluginNote,
		RecentSteps: recent,
	})
	if _, err := host.Load(ctx, filepath.Join("..", "..", "plugins", "dummy-plug")); err != nil {
		t.Fatal(err)
	}
	r := &routineRig{a: a, sid: sid, s: s, host: host, logs: logs}
	r.write(t, routineFile)
	t.Cleanup(func() { r.host.Unload("dummy-plug") })

	observed := map[string]*replaySkillStats{}
	reports := map[string]*replayRoutineReport{}
	count, peakBytes := 0, 0
	maxTurn := len(prompts)
	for _, st := range steps {
		if st.Turn > maxTurn {
			maxTurn = st.Turn
		}
	}
	for turn := steps[0].Turn; turn <= maxTurn; turn++ {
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
		for _, st := range steps {
			if st.Turn != turn || st.Pending || st.ResponseID == "" {
				continue
			}
			width := responses[st.ResponseID]
			batch := ""
			if width > 1 {
				batch = st.ResponseID
			}
			items := ""
			if st.Name == "glob" || st.Name == "grep" {
				items = observedSearchItems(r.s.Workdir, st.Name, session.ToolResult{Content: json.RawMessage(st.Output)})
			}
			inRefs, outRefs := "", ""
			if !st.Failed {
				outJSON, _ := json.Marshal(st.Output)
				inRefs, outRefs = observedCallRefs(r.s.Workdir, st.Args, outJSON)
			}
			r.fire("tool_finished",
				"tool", st.Name,
				"order_known", fmt.Sprint(width == 1),
				"ok", fmt.Sprint(!st.Failed),
				"args", string(st.Args),
				"response_id", st.ResponseID,
				"parallel_batch", batch,
				"parallel_size", fmt.Sprint(width),
				"call_id", fmt.Sprint(st.CallOrder),
				"glob_items", items,
				"input_refs", inRefs,
				"output_refs", outRefs,
			)
		}
		currentTurn = turn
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
		for name, item := range observed {
			shown := strings.Contains(hints, name+".routine:")
			if shown {
				item.Shown++
			}
			if trace.Direct[name] {
				item.Repeated++
				if shown {
					item.Matched++
				}
			}
		}
		for _, sk := range r.a.availableSkills(r.s.Workdir) {
			name := strings.TrimSuffix(sk.Name, ".routine")
			if routineSkillFile(sk) {
				if reports[name] == nil {
					reports[name] = &replayRoutineReport{Name: name, FirstTurn: turn, ActualNetTokens: "none"}
				}
				if observed[name] == nil {
					observed[name] = &replaySkillStats{First: turn}
				}
			}
		}
	}
	if strings.Contains(r.logs.text(), "on(tool_finished):") || strings.Contains(r.logs.text(), "on(turn_finished):") {
		t.Fatalf("plugin observer error: %s", r.logs.text())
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

	// Read argument-free diagnostics and savings from plugin store.
	wdHash := fmt.Sprintf("%x", sha256.Sum256([]byte(r.s.Workdir)))
	rawStore, _ := os.ReadFile(filepath.Join(data, "plugin-data", "dummy-plug.json"))
	var state map[string]json.RawMessage
	_ = json.Unmarshal(rawStore, &state)
	var diagState struct {
		Order   []string                    `json:"order"`
		Entries map[string]replayDiagnostic `json:"entries"`
	}
	if rawDiag, ok := state["routine_diagnostics:"+wdHash]; ok {
		_ = json.Unmarshal(rawDiag, &diagState)
	}
	var savings map[string]struct{ Steps int }
	saveKey := "routine_saving:" + wdHash
	savePart := filepath.Join(data, "plugin-data", "dummy-plug.json.d", fmt.Sprintf("%x.json", sha256.Sum256([]byte(saveKey))))
	if rawSave, err := os.ReadFile(savePart); err == nil {
		_ = json.Unmarshal(rawSave, &savings)
	} else if rawSave, ok := state[saveKey]; ok {
		_ = json.Unmarshal(rawSave, &savings)
	}
	if savings == nil {
		savings = map[string]struct{ Steps int }{}
	}

	dropReasons := map[string]int{}
	var diags []replayDiagnostic
	for _, id := range diagState.Order {
		if entry, ok := diagState.Entries[id]; ok {
			diags = append(diags, entry)
			if entry.Status == "dropped" && entry.Reason != "" {
				dropReasons[entry.Reason]++
			}
		}
	}
	sort.Slice(diags, func(i, j int) bool {
		if diags[i].Status != diags[j].Status {
			return diags[i].Status > diags[j].Status
		}
		if diags[i].Reason != diags[j].Reason {
			return diags[i].Reason < diags[j].Reason
		}
		return strings.Join(diags[i].Tools, ">") < strings.Join(diags[j].Tools, ">")
	})

	paths, _ := filepath.Glob(filepath.Join(r.s.Workdir, ".magi/routines/*/routine.md"))
	sort.Strings(paths)
	var routines []replayRoutine
	boundSaved, manualSaved, totalRT, totalReq := 0, 0, 0, 0
	for _, p := range paths {
		rr := parseRoutineSummary(p, savings)
		routines = append(routines, rr)
		if rr.Binding == "bound" {
			boundSaved++
		} else {
			manualSaved++
		}
		totalRT += rr.SavedRoundTrips
		totalReq += rr.RequiredInputs
	}
	return replaySummary{
		Turns:                count,
		Steps:                len(steps),
		Saved:                len(routines),
		BoundSaved:           boundSaved,
		ManualSaved:          manualSaved,
		Skills:               len(reports),
		PeakBytes:            peakBytes,
		TotalSavedRoundTrips: totalRT,
		TotalRequiredInputs:  totalReq,
		Routines:             routines,
		Reports:              reports,
		StatsLog:             statsLog,
		Diagnostics:          diags,
		DropReasons:          dropReasons,
		Observed:             observed,
		Prompts:              prompts,
		DataDir:              data,
		Workdir:              r.s.Workdir,
		Rig:                  r,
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
			sum := replaySessionEvents(t, events, nil)
			if sum.Steps == 0 {
				t.Skip("no tool calls")
			}
			t.Logf("turns=%d steps=%d saved=%d bound=%d manual=%d skills=%d peak_bytes=%d total_saved_round_trips=%d total_required_inputs=%d",
				sum.Turns, sum.Steps, sum.Saved, sum.BoundSaved, sum.ManualSaved, sum.Skills, sum.PeakBytes, sum.TotalSavedRoundTrips, sum.TotalRequiredInputs)
			for _, rr := range sum.Routines {
				t.Logf("routine=%s binding=%s saved_round_trips=%d required_inputs=%d tools=%s",
					rr.Name, rr.Binding, rr.SavedRoundTrips, rr.RequiredInputs, rr.Tools)
			}
			names := make([]string, 0, len(sum.Reports))
			for name := range sum.Reports {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				item := sum.Reports[name]
				t.Logf("%s first=%d followup_turns=%d natural_eligible=%d natural_shown=%d natural_relevant_shown=%d natural_repeated=%d natural_matched=%d loaded=%d called=%d direct_exec=%d succeeded=%d failed=%d origin_query=%t origin_rank=%d est_saved_calls=%d est_exposure_tokens=%d est_authoring_tokens=%d est_net_per_run_tokens=%d actual_runs=%d measured_cohorts=%d actual_net_tokens=%s",
					name, item.FirstTurn, item.FollowupTurns,
					item.NaturalEligible, item.NaturalShown, item.NaturalRelevantShown, item.NaturalRepeated, item.NaturalMatched,
					item.Loaded, item.Called, item.DirectExec, item.Succeeded, item.Failed,
					item.OriginQuery, item.OriginRank,
					item.EstSavedCalls, item.EstExposureTokens, item.EstAuthoringTokens, item.EstNetPerRunTokens,
					item.ActualRuns, item.MeasuredCohorts, item.ActualNetTokens)
			}
			if len(sum.DropReasons) > 0 {
				var reasons []string
				for k := range sum.DropReasons {
					reasons = append(reasons, k)
				}
				sort.Strings(reasons)
				var parts []string
				for _, k := range reasons {
					parts = append(parts, fmt.Sprintf("%s=%d", k, sum.DropReasons[k]))
				}
				t.Logf("drop_reasons: %s", strings.Join(parts, " "))
			}
			for _, d := range sum.Diagnostics {
				t.Logf("candidate status=%s kind=%s reason=%s tools=%s edges=%s occ=%d saved_round_trips=%d required_inputs=%d unbound_args=%d skipped_exploration=%d",
					d.Status, d.Kind, d.Reason, strings.Join(d.Tools, ">"), strings.Join(d.Edges, ","), d.Occurrences, d.SavedRoundTrips, d.RequiredInputs, d.UnboundArgs, d.SkippedExplorations)
			}
		})
	}
}
