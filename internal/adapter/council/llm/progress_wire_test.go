package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/llm/openai"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func TestCouncilWirePrefix(t *testing.T) {
	bodies := make(chan []byte, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- b
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("MAGI_REASONING_EFFORT", "low")
	p := openai.New(server.URL+"/v1", "", openai.WithPromptCache())
	c := New(func(string) port.LLMProvider { return p }, "test")
	for _, e := range []string{"history A", "history A B"} {
		r := port.DeliberationRequest{Members: council.DefaultMembers(), DefaultModel: "test", Task: "PRIVATE_GOAL", EvidencePrefix: e}
		if _, err := c.ReviewProgress(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		raw := <-bodies
		var v struct {
			MaxTokens int    `json:"max_tokens"`
			Effort    string `json:"reasoning_effort"`
			Messages  []struct {
				Role    string
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		if len(v.Messages) != 2 || v.Messages[0].Role != "system" || len(v.Messages[1].Content) != 2 {
			t.Fatal(string(raw))
		}
		if v.MaxTokens != 4096 || v.Effort != "low" || v.Messages[0].Content[0].Text != cacheSystem || v.Messages[1].Content[0].Text != e || !strings.Contains(v.Messages[1].Content[1].Text, "PRIVATE_GOAL") {
			t.Fatal("review settings or prefix changed on the wire", string(raw))
		}
	}
}

func TestBatchedReviewRejectsTruncatedJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"{\"status\":\"ok\"}"},"finish_reason":"length"}]}

data: [DONE]

`)
	}))
	defer server.Close()
	p := openai.New(server.URL+"/v1", "")
	c := New(func(string) port.LLMProvider { return p }, "test")
	reply, err := c.ReviewProgress(context.Background(), port.DeliberationRequest{Members: council.DefaultMembers(), EvidencePrefix: "history"})
	if !errors.Is(err, port.ErrReviewTruncated) || reply != "" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
}

func TestCouncilReaderWireVerdictIsNotAMalformedToolCall(t *testing.T) {
	var n atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"tools":[`) {
			t.Error("missing tools")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch n.Add(1) {
		case 1:
			io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"read1","type":"function","function":{"name":"list","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
			return
		case 2:
			if !strings.Contains(string(b), "PRIVATE_LIST") || !strings.Contains(string(b), `"tool_call_id":"read1"`) {
				t.Error(string(b))
			}
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"{\"status\":\"ok\"}"},"finish_reason":"stop"}]}

data: [DONE]

`)
			return
		}
		if strings.Contains(string(b), "PRIVATE_LIST") {
			t.Error("interim observation leaked")
		}
		reply := replyWith([3]string{"Melchior", "correctness", "done"}, [3]string{"Balthasar", "verification", "done"}, [3]string{"Casper", "completeness", "done"})
		if n.Load() == 4 {
			reply = `{"decision":"done","rationale":"holds"}`
		}
		data, _ := json.Marshal(reply)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", data)
	}))
	defer server.Close()
	p := openai.New(server.URL+"/v1", "")
	c := New(func(string) port.LLMProvider { return p }, "test")
	reader := &port.CouncilReader{Tools: []port.ToolSpec{{Name: "list", Schema: json.RawMessage(`{"type":"object"}`)}}, Remaining: func() int { return 2 }, Execute: func(_ context.Context, tc session.ToolCall) session.ToolResult {
		return session.ToolResult{CallID: tc.CallID, Content: json.RawMessage(`"PRIVATE_LIST"`)}
	}}
	req := port.DeliberationRequest{Reader: reader, Members: council.DefaultMembers(), EvidencePrefix: "history", Task: "check"}
	if raw, err := c.ReviewProgress(context.Background(), req); err != nil || raw != `{"status":"ok"}` {
		t.Fatal(raw, err)
	}
	if _, err := c.Deliberate(context.Background(), req); err != nil || n.Load() != 4 {
		t.Fatal(n.Load(), err)
	}
}
