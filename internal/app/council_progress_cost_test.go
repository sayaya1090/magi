package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

func TestProgressHistoryBudgetAndPreparedPrefix(t *testing.T) {
	evs := []event.Event{prefixPart(1, session.Part{Kind: session.PartText, Text: "claim"})}
	fresh := map[int64]bool{}
	for i := int64(2); i <= 26; i++ {
		content := fmt.Sprintf("start%d %s end%d", i, strings.Repeat("한", 1500), i)
		data, err := json.Marshal(map[string]any{"role": "tool", "part": map[string]any{"kind": "tool-result", "toolResult": map[string]any{"callId": "id", "content": content, "isError": true}}})
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, event.Event{Seq: i, Type: event.TypePartAppended, Data: data})
		if i > 2 {
			fresh[i] = true
		}
	}
	full := councilPrefix(evs, 256<<10)
	var w *councilPreparation
	cold, mode := w.progressHistory(context.Background(), evs, fresh, 256<<10)
	if mode != "recent" || len(cold) > progressHistoryBudget || !utf8.ValidString(cold) || strings.Contains(cold, "## 2 Tool") || strings.Count(cold, "[error]") != 24 || !strings.Contains(cold, "claim") {
		t.Fatal(mode, len(cold), cold[:min(280, len(cold))])
	}
	for i := range fresh {
		if !strings.Contains(cold, fmt.Sprintf("end%d", i)) {
			t.Fatal(i)
		}
	}
	w = &councilPreparation{prepared: full}
	if got, m := w.progressHistory(context.Background(), evs, fresh, 256<<10); m != "prepared" || got != full {
		t.Fatal(m)
	}
	w.prepared = full[:100]
	if got, _ := w.progressHistory(context.Background(), evs, fresh, 256<<10); got != cold {
		t.Fatal("excessive uncached suffix")
	}
	w.prepared = "stale"
	if got, _ := w.progressHistory(context.Background(), evs, fresh, 256<<10); got != cold || councilPrefix(evs, 256<<10) != full {
		t.Fatal("stale or mutated")
	}
}
func TestProgressExecutionRecordParallelReplies(t *testing.T) {
	var evs []event.Event
	part := func(id string, role session.Role, p session.Part) {
		b, _ := json.Marshal(event.PartAppendedData{MessageID: id, Role: role, Part: p})
		evs = append(evs, event.Event{Seq: int64(len(evs) + 1), Type: event.TypePartAppended, Data: b})
	}
	part("a", session.RoleAssistant, callPart("x", "read", "one.txt"))
	part("a", session.RoleAssistant, callPart("y", "read", "two.txt"))
	part("b", session.RoleTool, resultPart("y", "two"))
	part("c", session.RoleTool, resultPart("x", "one"))
	got := executionRecord(evs, 2048)
	if !strings.Contains(got, "1 read \"one.txt\" ok@4\n1 read \"two.txt\" ok@3") {
		t.Fatal(got)
	}
	evs = append(evs, event.Event{Seq: 6, Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser}})
	if executionRecord(evs, 2048) != "" {
		t.Fatal("cross-turn leakage")
	}
}
