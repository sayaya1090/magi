package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

const sampleHowToWorkPrompt = "# How to work\n" +
	"Follow this loop for any task that changes code, without being asked:\n" +
	"1. UNDERSTAND — read the relevant files and existing conventions before writing. Match the surrounding style.\n" +
	"2. PLAN — for any multi-step task, call todowrite to lay out the steps first, then work them one at a time, " +
	"marking each in_progress/completed as you go. Skip the todo list only for trivial one-shot edits.\n" +
	"3. IMPLEMENT — LOCALIZE first.\n" +
	"4. VERIFY — run tests.\n" +
	"5. SUMMARIZE — brief summary.\n" +
	"6. DECLARE IT — call council.\n"

type captureToolCallLLM struct {
	mu        sync.Mutex
	calls     int
	seenSys   string
	seenTools []port.ToolSpec
}

func (l *captureToolCallLLM) StreamChat(_ context.Context, req port.ChatRequest) (<-chan port.ProviderEvent, error) {
	l.mu.Lock()
	l.calls++
	call := l.calls
	if call == 1 {
		l.seenSys = req.System
		l.seenTools = append([]port.ToolSpec(nil), req.Tools...)
	}
	l.mu.Unlock()

	ch := make(chan port.ProviderEvent, 8)
	var evs []port.ProviderEvent
	if call == 1 {
		evs = toolStep("todowrite", `{"todos":[{"content":"step 1","status":"in_progress"}]}`)
	} else {
		evs = textStep("done")
	}
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch, nil
}

func TestDisabledTodoWriteExcludedFromToolSpecsExecutionAndPrompt(t *testing.T) {
	reg := builtin.Default()
	reg.Disable([]string{"TodoWrite"})

	store, err := jsonl.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	llm := &captureToolCallLLM{}
	a := closeAfter(t, New(store, llm, reg, bus.New(), nil, Config{
		Permission: "allow",
		System:     sampleHowToWorkPrompt,
	}))
	ctx := context.Background()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Submit(ctx, command.SubmitPrompt{
		SessionID: sid,
		Parts:     []session.Part{{Kind: session.PartText, Text: "hello"}},
		Actor:     event.Actor{Kind: event.ActorUser, ID: "test"},
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	evs := waitForTerminal(t, a, sid)

	llm.mu.Lock()
	seenTools := llm.seenTools
	seenSys := llm.seenSys
	llm.mu.Unlock()

	// 1. todowrite must not appear in the LLM tool list.
	for _, spec := range seenTools {
		if spec.Name == "todowrite" {
			t.Fatalf("todowrite should be excluded from LLM tool specs")
		}
	}
	// 2. System prompt must omit the todowrite planning directive and renumber cleanly.
	if strings.Contains(seenSys, "todowrite") || strings.Contains(seenSys, "2. PLAN") {
		t.Errorf("system prompt should omit todowrite plan guidance when disabled:\n%s", seenSys)
	}
	for _, want := range []string{"1. UNDERSTAND", "2. IMPLEMENT —", "3. VERIFY —", "4. SUMMARIZE —", "5. DECLARE IT —"} {
		if !strings.Contains(seenSys, want) {
			t.Errorf("system prompt missing renumbered step %q:\n%s", want, seenSys)
		}
	}
	// 3. Attempting to invoke todowrite must fail as unknown and never emit todos.changed.
	sawUnknownErr := false
	for _, ev := range evs {
		if ev.Type == event.TypeTodosChanged {
			t.Fatalf("disabled todowrite must never emit todos.changed")
		}
		if ev.Type == event.TypePartAppended {
			var pa event.PartAppendedData
			if json.Unmarshal(ev.Data, &pa) == nil && pa.Part.Kind == session.PartToolResult && pa.Part.ToolResult != nil && pa.Part.ToolResult.IsError {
				if strings.Contains(string(pa.Part.ToolResult.Content), "unknown tool") || strings.Contains(string(pa.Part.ToolResult.Content), "todowrite") {
					sawUnknownErr = true
				}
			}
		}
	}
	if !sawUnknownErr {
		t.Fatal("expected tool result error when model calls disabled todowrite")
	}
	if len(a.Todos(sid)) != 0 {
		t.Fatalf("expected empty todos, got %+v", a.Todos(sid))
	}
}

func TestSystemPromptKeepsTodoWriteGuidanceWhenEnabled(t *testing.T) {
	a := New(nil, nil, builtin.Default(), bus.New(), nil, Config{System: sampleHowToWorkPrompt})
	sys := a.systemFor(AgentSpec{System: sampleHowToWorkPrompt}, t.TempDir())
	if !strings.Contains(sys, "2. PLAN — for any multi-step task, call todowrite") {
		t.Fatalf("enabled todowrite should keep plan guidance:\n%s", sys)
	}
	if !strings.Contains(sys, "6. DECLARE IT —") {
		t.Fatalf("enabled todowrite should preserve original numbering:\n%s", sys)
	}
}

func TestVolatileContextOmitsPlanWhenTodoWriteUnavailable(t *testing.T) {
	a := &App{states: map[session.SessionID]*sessionState{
		"s1": {todos: []session.Todo{{Content: "stale step", Status: "in_progress"}}},
	}}
	s := session.Session{ID: "s1"}
	out := a.volatileContext(context.Background(), s, AgentSpec{}, nil, nil, 0, 0, 0, map[string]bool{"read": true})
	if strings.Contains(out, "# Current plan (TODOs)") || strings.Contains(out, "stale step") {
		t.Fatalf("volatileContext should omit plan when todowrite is unavailable, got %q", out)
	}
}
