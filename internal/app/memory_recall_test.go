package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestMemoryQueryFollowsUserOnly(t *testing.T) {
	u := event.Actor{Kind: event.ActorUser}
	tool := func(name string) event.Event {
		b, _ := json.Marshal(event.PartAppendedData{Part: session.Part{Kind: session.PartToolCall, ToolCall: &session.ToolCall{Name: name, Args: json.RawMessage(`{"path":"private/settings.go","command":"sensitive"}`)}}})
		return event.Event{Type: event.TypePartAppended, Actor: event.Actor{Kind: event.ActorAgent}, Data: b}
	}
	evs := []event.Event{promptFrom(t, u, "1", "설정 저장 방식 수정"), tool("read"), promptFrom(t, event.Actor{Kind: event.ActorSystem}, "2", "system feedback"), promptFrom(t, u, "3", "ㄱㄱ"), tool("bash")}
	if q := memoryQuery("ㄱㄱ", evs); q != "설정 저장 방식 수정 settings.go" {
		t.Fatal(q)
	}
	if q := memoryQuery("ㄱㄱ", evs[1:]); q != "" {
		t.Fatal(q)
	}
	if q := memoryQuery("new unrelated question", evs); q != "new unrelated question" {
		t.Fatal(q)
	}
}

type passageStore struct {
	countingExperience
	excerpt string
}

func (s *passageStore) Retrieve(context.Context, string, []string) ([]port.Memory, []port.Skill, error) {
	return []port.Memory{{ID: "a", Excerpt: s.excerpt}}, nil, nil
}
func TestMemoryPassagesAcknowledgedOnAssembly(t *testing.T) {
	s := &passageStore{excerpt: "first passage"}
	a := &App{cfg: Config{Experience: s}}
	run := func(q string) string {
		return a.volatileContext(context.Background(), session.Session{ID: "s"}, AgentSpec{}, []event.Event{evPromptText("1", q)}, nil, 1, 0, 0, map[string]bool{"recall_memory": true})
	}
	if !strings.Contains(run("one"), "first passage") || !strings.Contains(run("one"), "first passage") {
		t.Fatal("unstable in-turn cache")
	}
	if strings.Contains(run("two"), "first passage") {
		t.Fatal("repeated excerpt")
	}
	if !strings.Contains(run("reminder"), s.excerpt) {
		t.Fatal("suppression outlived the previous delivery")
	}
	s.excerpt = "corrected passage"
	if !strings.Contains(run("three"), s.excerpt) {
		t.Fatal("missed correction")
	}
	a.resetMemoryDelivery("s")
	if !strings.Contains(run("four"), s.excerpt) {
		t.Fatal("missing after compaction")
	}
	var mems []port.Memory
	for _, id := range []string{"a", "b", "c", "d"} {
		mems = append(mems, port.Memory{ID: id, Excerpt: strings.Repeat("근거", 800)})
	}
	body, _ := selectPassages(mems, nil)
	if len(body) > 1800 || !utf8.ValidString(body) {
		t.Fatal("invalid bounded passage")
	}
}
