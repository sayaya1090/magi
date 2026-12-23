package llm

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

type readerProvider struct {
	preparingProvider
	events []port.ProviderEvent
}

func (p *readerProvider) StreamChat(ctx context.Context, q port.ChatRequest) (<-chan port.ProviderEvent, error) {
	if len(p.reqs) == 0 {
		p.reqs = append(p.reqs, q)
		return streamOf(p.events...), nil
	}
	return p.panelProvider.StreamChat(ctx, q)
}

func TestCouncilReaderPrivatePanelAndBudget(t *testing.T) {
	call := func(id string) port.ProviderEvent {
		return port.ProviderEvent{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{Name: "glob", CallID: id, Args: json.RawMessage("{}")}}
	}
	finish := port.ProviderEvent{Type: port.ProviderFinish, FinishReason: "tool_calls"}
	for _, tc := range []struct {
		name   string
		events []port.ProviderEvent
		want   int
	}{
		{"complete", []port.ProviderEvent{call("a"), call("b"), finish}, 2},
		{"incomplete", []port.ProviderEvent{call("a")}, 0},
		{"duplicate", []port.ProviderEvent{call("a"), call("a"), finish}, 0},
		{"cut", []port.ProviderEvent{call("a"), {Type: port.ProviderFinish, FinishReason: "length"}}, 0},
		{"error", []port.ProviderEvent{call("a"), finish, {Type: port.ProviderError, Err: errors.New("failed")}}, 0},
		{"over", []port.ProviderEvent{call("a"), call("b"), call("c"), finish}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &readerProvider{events: tc.events}
			p.reply = func(n int) string {
				if n == 1 {
					return replyWith([3]string{"Melchior", "correctness", "done"}, [3]string{"Balthasar", "verification", "done"}, [3]string{"Casper", "completeness", "done"})
				}
				return `{"decision":"done","rationale":"holds"}`
			}
			used := 0
			r := &port.CouncilReader{Tools: []port.ToolSpec{{Name: "glob"}}, Remaining: func() int { return 2 - used }, Execute: func(ctx context.Context, c session.ToolCall) session.ToolResult {
				used++
				return session.ToolResult{CallID: c.CallID, Content: json.RawMessage(`"file"`)}
			}}
			c := New(func(string) port.LLMProvider { return p }, "m")
			req := port.DeliberationRequest{Reader: r, Members: council.DefaultMembers(), EvidencePrefix: "journal"}
			if err := c.Prepare(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Deliberate(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if used != tc.want {
				t.Fatal(used)
			}
			if used > 0 {
				if len(p.reqs) != 3 {
					t.Fatal(len(p.reqs))
				}
				for i, q := range p.reqs {
					if !reflect.DeepEqual(q.Tools, p.prepared[0].Tools) || q.System != p.prepared[0].System {
						t.Fatal("cache head differs")
					}
					if i > 0 && (q.Messages[2].Parts[0].ToolResult.CallID != "a" || q.Messages[3].Parts[0].ToolResult.CallID != "b") {
						t.Fatal(q.Messages)
					}
				}
			}
		})
	}
}

func TestProgressReaderSingleLookup(t *testing.T) {
	for _, n := range []int{1, 2} {
		p := &readerProvider{}
		for _, id := range []string{"a", "b"}[:n] {
			p.events = append(p.events, port.ProviderEvent{Type: port.ProviderToolCall, ToolCall: &session.ToolCall{Name: "glob", CallID: id, Args: json.RawMessage("{}")}})
		}
		p.events = append(p.events, port.ProviderEvent{Type: port.ProviderFinish, FinishReason: "tool_calls"})
		p.reply = func(int) string { return `{"status":"ok"}` }
		used := 0
		r := &port.CouncilReader{Tools: []port.ToolSpec{{Name: "glob"}}, Remaining: func() int { return 3 - used }, Execute: func(ctx context.Context, c session.ToolCall) session.ToolResult {
			used++
			return session.ToolResult{CallID: c.CallID, Content: json.RawMessage(`"file"`)}
		}}
		c := New(func(string) port.LLMProvider { return p }, "m")
		_, err := c.ReviewProgress(context.Background(), port.DeliberationRequest{Reader: r, Members: council.DefaultMembers(), EvidencePrefix: "journal"})
		if n == 1 && (err != nil || used != 1 || len(p.reqs) != 2) || n == 2 && (err == nil || used != 0) {
			t.Fatal(n, used, err)
		}
	}
}
