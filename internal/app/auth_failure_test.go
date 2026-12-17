package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/llm/openai"
	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Confirmed auth failures (HTTP 401 or SSE authentication_error) must never exhaust the 6-retry
// transient ladder, must redact any credentials before recording errors, and must keep existing
// conversation history and completed tool results intact.
func TestAuthFailureDoesNotRetryAndPreservesConversationAndTools(t *testing.T) {
	fastTransient(t)
	secrets := []string{
		"sk-testsecret99999999",
		"ya29.a0testGoogleOAuthSecretToken",
		"rf_super_secret_refresh_value",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.sigSecretPayload",
	}
	cases := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "http_401_auth_required",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":{"type":"authentication_error","code":"auth_required","message":"Antigravity authentication failed. Run agy auth login. leak=%s Bearer %s refresh_token=%s jwt=%s"}}`,
					secrets[0], secrets[1], secrets[2], secrets[3])
			},
		},
		{
			name: "sse_authentication_error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, `data: {"error":{"type":"authentication_error","code":"auth_required","message":"Antigravity authentication failed. Run agy auth login. token=%s access_token=%s refresh_token=%s jwt=%s"}}`+"\n\ndata: [DONE]\n\n",
					secrets[0], secrets[1], secrets[2], secrets[3])
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tc.handler(w, r)
			}))
			defer srv.Close()

			store, err := jsonl.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a := closeAfter(t, New(store, openai.New(srv.URL, ""), builtin.Default(), bus.New(), nil, Config{Permission: "allow"}))
			ctx := context.Background()
			sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}

			// Seed prior conversation history and a completed tool result.
			pd, _ := json.Marshal(event.PromptSubmittedData{
				MessageID: "u_prev",
				Parts:     []session.Part{{Kind: session.PartText, Text: "prior user question"}},
			})
			if err := a.appendFact(ctx, sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorUser, ID: "u"}, pd); err != nil {
				t.Fatal(err)
			}
			actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
			a.appendPart(ctx, sid, actor, "a_prev", session.RoleAssistant, session.Part{
				Kind: session.PartToolCall,
				ToolCall: &session.ToolCall{
					CallID: "call_done_1",
					Name:   "read",
					Args:   json.RawMessage(`{"path":"README.md"}`),
				},
			})
			resRaw, _ := json.Marshal("completed_tool_output_preserved_263")
			a.appendPart(ctx, sid, actor, "t_prev", session.RoleTool, session.Part{
				Kind:       session.PartToolResult,
				ToolResult: &session.ToolResult{CallID: "call_done_1", Content: resRaw},
			})

			// Submit a new turn that hits the auth failure.
			a.Submit(ctx, command.SubmitPrompt{
				SessionID: sid,
				Parts:     []session.Part{{Kind: session.PartText, Text: "continue work"}},
				Actor:     event.Actor{Kind: event.ActorUser, ID: "u"},
			})

			evs := waitForTerminal(t, a, sid)
			if n := calls.Load(); n != 1 {
				t.Fatalf("confirmed auth failure must not retry: got %d backend calls, want 1", n)
			}

			var foundAuthErr bool
			var foundPriorPrompt, foundToolResult bool
			for _, ev := range evs {
				raw := string(ev.Data)
				for _, sec := range secrets {
					if strings.Contains(raw, sec) {
						t.Fatalf("secret %q leaked into session event %s: %s", sec, ev.Type, raw)
					}
				}
				if strings.Contains(raw, "prior user question") {
					foundPriorPrompt = true
				}
				if strings.Contains(raw, "completed_tool_output_preserved_263") {
					foundToolResult = true
				}
				if ev.Type == event.TypeError {
					var ed event.ErrorData
					if err := json.Unmarshal(ev.Data, &ed); err != nil {
						t.Fatal(err)
					}
					if ed.Kind == string(port.KindAuth) && !ed.Resumable {
						foundAuthErr = true
					}
					if !strings.Contains(ed.Message, "agy auth login") {
						t.Errorf("expected user action hint in error message, got: %q", ed.Message)
					}
				}
			}
			if !foundAuthErr {
				t.Fatalf("expected non-resumable auth error event, events=%v", typesOf(evs))
			}
			if !foundPriorPrompt || !foundToolResult {
				t.Fatalf("expected prior conversation and completed tool result to be preserved (prompt=%v tool=%v)", foundPriorPrompt, foundToolResult)
			}
		})
	}
}

// Unknown exits before answering stay retryable so transient failures recover, while an exit
// after request acceptance (delivery_uncertain) is never auto-retried to prevent duplicate execution.
func TestUnknownExitRecoversAndDeliveryUncertainDoesNotDuplicate(t *testing.T) {
	fastTransient(t)

	t.Run("unknown_pre_response_exit_recovers", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprint(w, `data: {"error":{"message":"agy exited before answering: exit status 3"}}`+"\n\ndata: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"recovered ok"}}]}`+"\n\n"+`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		store, _ := jsonl.New(t.TempDir())
		a := closeAfter(t, New(store, openai.New(srv.URL, ""), builtin.Default(), bus.New(), nil, Config{Permission: "allow"}))
		ctx := context.Background()
		sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
		a.Submit(ctx, command.SubmitPrompt{
			SessionID: sid,
			Parts:     []session.Part{{Kind: session.PartText, Text: "hello"}},
			Actor:     event.Actor{Kind: event.ActorUser, ID: "u"},
		})
		evs := waitForTerminal(t, a, sid)
		if calls.Load() != 2 {
			t.Fatalf("expected 2 calls (1 transient failure + 1 recovery), got %d", calls.Load())
		}
		if countType(evs, event.TypeError) != 0 {
			t.Fatalf("recovered transient failure should not record terminal error, events=%v", typesOf(evs))
		}
	})

	t.Run("delivery_uncertain_does_not_retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"error":{"type":"delivery_uncertain","code":"delivery_uncertain","message":"agy exited after accepting the request; request may have been delivered (broken pipe)"}}`+"\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		store, _ := jsonl.New(t.TempDir())
		a := closeAfter(t, New(store, openai.New(srv.URL, ""), builtin.Default(), bus.New(), nil, Config{Permission: "allow"}))
		ctx := context.Background()
		sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
		a.Submit(ctx, command.SubmitPrompt{
			SessionID: sid,
			Parts:     []session.Part{{Kind: session.PartText, Text: "deploy"}},
			Actor:     event.Actor{Kind: event.ActorUser, ID: "u"},
		})
		_ = waitForTerminal(t, a, sid)
		if n := calls.Load(); n != 1 {
			t.Fatalf("delivery_uncertain must not auto-retry (duplicate execution risk): got %d calls, want 1", n)
		}
	})
}
