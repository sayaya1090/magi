package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// One Harbor task per log. Stop at the first final review. No live tools,
// workspace snapshot, posterior verdict or provider history enters replay.
type progressPoint struct {
	Through int64  `json:"through"`
	Percent int    `json:"percent"`
	Task    string `json:"task"`
	Prefix  string `json:"prefix"`
	Actions string `json:"actions"`
}

func replayPoints(events []event.Event, emit func(progressPoint, []event.Event, map[int64]bool)) {
	var goal string
	var cuts []int
	for i, e := range events {
		if e.Type == event.TypeCouncilConvened || e.Type == event.TypeCouncilDecided || e.Type == event.TypeTurnFinished {
			break
		}
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			if goal != "" {
				break
			}
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) != nil {
				return
			}
			for _, p := range d.Parts {
				if p.Kind == session.PartText {
					goal += p.Text
				}
			}
		}
		if e.Type != event.TypePartAppended || goal == "" {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		if c := d.Part.ToolCall; c != nil && c.Name == "council" {
			break
		}
		if r := d.Part.ToolResult; r != nil && !r.Background && d.Role == session.RoleTool {
			cuts = append(cuts, i)
		}
	}
	var last int64
	for pct := 20; pct <= 80 && len(cuts) > 0; pct += 20 {
		end := cuts[(len(cuts)*pct+99)/100-1]
		evs := events[: end+1 : end+1]
		if evs[end].Seq <= last {
			continue
		}
		fresh := freshResults(evs, last)
		last = evs[end].Seq
		if len(fresh) == 0 {
			continue
		}
		prefix := councilPrefix(evs, councilPrefixCapFor(1048576))
		emit(progressPoint{last, pct, goal, prefix, progressContext(evs, fresh, strings.Contains(prefix, councilHistoryOmitted))}, evs, fresh)
	}
}

func TestProgressReplayBoundary(t *testing.T) {
	evs := []event.Event{{Seq: 1, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser}, Data: json.RawMessage(`{"parts":[{"kind":"text","text":"goal"}]}`)}}
	for i := 1; i <= 5; i++ {
		data, _ := json.Marshal(event.PartAppendedData{Role: session.RoleTool, Part: resultPart("x", fmt.Sprintf("observation-%d", i))})
		evs = append(evs, event.Event{Seq: int64(i + 1), Type: event.TypePartAppended, Data: data})
	}
	evs = append(evs, event.Event{Seq: 7, Type: event.TypeCouncilDecided, Data: json.RawMessage(`{"decision":"future"}`)})
	count := 0
	replayPoints(evs, func(p progressPoint, part []event.Event, fresh map[int64]bool) {
		count++
		if p.Percent != count*20 || cap(part) != count+1 || len(fresh) != 1 || !fresh[p.Through] || strings.Contains(p.Prefix, "future") || strings.Contains(p.Prefix, fmt.Sprintf("observation-%d", count+1)) {
			t.Fatal(p)
		}
	})
	if count != 4 {
		t.Fatal(count)
	}
}

// MAGI_REPLAY_INPUT contains one JSON object per line: id and the path
// of a canonical session log. IDs must not encode reward or failure labels.
// Optional replies are keyed by id/percent and go through the live validator.
func TestProgressReplayLocal(t *testing.T) {
	src := os.Getenv("MAGI_REPLAY_INPUT")
	if src == "" {
		t.Skip("local replay only")
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	replies := map[string]string{}
	if file := os.Getenv("MAGI_REPLAY_REPLIES"); file != "" {
		if err := json.Unmarshal(read(file), &replies); err != nil {
			t.Fatal(err)
		}
	}
	out, err := os.OpenFile(os.Getenv("MAGI_REPLAY_OUTPUT"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(read(src))), "\n") {
		var in struct{ ID, Path string }
		if err := json.Unmarshal([]byte(line), &in); err != nil || in.ID == "" {
			t.Fatal(line, err)
		}
		var events []event.Event
		for _, row := range strings.Split(strings.TrimSpace(string(read(in.Path))), "\n") {
			var e event.Event
			if err := json.Unmarshal([]byte(row), &e); err != nil {
				t.Fatal(err)
			}
			if e.Seq > 0 {
				events = append(events, e)
			}
		}
		replayPoints(events, func(p progressPoint, part []event.Event, fresh map[int64]bool) {
			key := fmt.Sprintf("%s/%d", in.ID, p.Percent)
			record := map[string]any{"id": key, "point": p}
			if raw, ok := replies[key]; ok {
				status, hint := progressAdvice(raw, p.Prefix, p.Task, fresh, part)
				record = map[string]any{"id": key, "status": status, "advice": hint}
			}
			if err := enc.Encode(record); err != nil {
				t.Fatal(err)
			}
			n++
		})
	}
	if n == 0 {
		t.Fatal("no replay points")
	}
	t.Logf("%d replay points", n)
}
