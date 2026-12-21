package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestCouncilReaderCapabilities(t *testing.T) {
	a, dir := newApp(t, &fakeLLM{}, Config{})
	s := session.Session{ID: "review", Workdir: dir}
	for path, body := range map[string]string{"proof.txt": "confirmed", ".env": "confirmed-secret"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := json.Marshal("first\nsecond\nthird")
	part := session.Part{Kind: session.PartToolResult, ToolResult: &session.ToolResult{CallID: "abc", Content: data}}
	evs := []event.Event{prefixPart(1, part), {Seq: 2, Type: event.TypeTurnFinished}, prefixPart(3, part)}
	before := councilPrefix(evs, 5000)
	r := a.councilReader(s, evs)
	if r == nil || len(r.Tools) != 5 {
		t.Fatalf("tools %v", r)
	}
	for _, tt := range []struct{ name, args, want string }{
		{"list", "{}", "proof.txt"}, {"glob", `{"pattern":"*.txt"}`, "proof.txt"}, {"grep", `{"pattern":"confirmed"}`, "confirmed"},
		{"read", `{"path":"proof.txt"}`, "confirmed"}, {"recall_context", `{"topic":"result-3#L2-2"}`, "second"}, {"recall_context", `{"topic":"result-3#find=third"}`, "third"},
		{"recall_context", `{"topic":"result-1"}`, ""}, {"read", `{"path":"../escape"}`, ""}, {"read", `{"path":".env"}`, ""}, {"bash", "{}", ""}, {"write", "{}", ""}, {"explore", "{}", ""},
	} {
		res := a.councilReader(s, evs).Execute(context.Background(), session.ToolCall{Name: tt.name, Args: json.RawMessage(tt.args), CallID: "x"})
		if res.CallID != "x" || res.IsError != (tt.want == "") || !strings.Contains(string(res.Content), tt.want) || strings.Contains(string(res.Content), "confirmed-secret") {
			t.Errorf("%s %s: %s", tt.name, tt.args, res.Content)
		}
	}
	for i := 0; i <= port.CouncilReadLimit; i++ {
		out := r.Execute(context.Background(), session.ToolCall{Name: "list", Args: json.RawMessage("{}")})
		if out.IsError != (i == port.CouncilReadLimit) {
			t.Fatal(i, string(out.Content))
		}
	}
	if councilPrefix(evs, 5000) != before {
		t.Fatal("review mutated journal")
	}
}
