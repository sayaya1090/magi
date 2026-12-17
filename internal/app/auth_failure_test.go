package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/llm/openai"
	luaplugin "github.com/sayaya1090/magi/internal/adapter/plugin/lua"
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

// runFakeAgyAppMatrix drives the full App -> OpenAI adapter -> Lua plugin host -> magi.pipe -> fake agy
// path across startup auth failure, auth-gate suppression, recovery, mid-write exits, pre-response EOF,
// delivery_uncertain, secret redaction, and conversation/tool-result preservation.
func runFakeAgyAppMatrix(t *testing.T, manifest, initLua string) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	fastTransient(t)

	tmp := t.TempDir()
	modeFile := filepath.Join(tmp, "mode")
	spawnFile := filepath.Join(tmp, "spawns")
	modelsOKFile := filepath.Join(tmp, "models_ok")
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	secrets := []string{
		"sk-appe2ecred999999",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhcHBlMmUifQ.YXBwZTJlc2ln",
		"CANARY_APP_E2E_STDERR_263",
		"bob-secret-login@example.invalid",
	}

	fakeScript := fmt.Sprintf(`#!/bin/bash
case " $* " in
  *" --version "*) echo "fake-agy 0.0"; exit 0;;
  *" models "*)
    if [[ -f %q ]]; then
      printf 'gemini\tGemini 3.8 Flash (High)\n'
      exit 0
    fi
    echo "keychain lookup timed out; non-interactive login unavailable %s" 1>&2
    exit 41
    ;;
esac
echo x >> %q
count=$(wc -l < %q | tr -d ' ')
mode=$(cat %q 2>/dev/null || echo ok)
case "$mode" in
  auth_immediate)
    echo "keychain lookup timed out; automatic authentication failed; non-interactive login unavailable; token=%s Bearer %s %s %s" 1>&2
    exit 41
    ;;
  auth_midwrite)
    sleep 0.05
    echo "oauth login required; keychain denied; token=%s %s" 1>&2
    exit 42
    ;;
  unknown_midwrite_then_ok)
    if [[ "$count" -eq 1 ]]; then
      echo "CANARY_APP_E2E_STDERR_263 worker crashed mid-write" 1>&2
      exit 7
    fi
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    while IFS= read -r _line; do
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"midwrite_recovered"}}'
      echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"midwrite_recovered","num_turns":1,"usage":{"input_tokens":5,"output_tokens":2,"cache_read_tokens":0}}}'
    done
    ;;
  unknown_eof_then_ok)
    if [[ "$count" -eq 1 ]]; then
      echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
      echo "CANARY_APP_E2E_STDERR_263 transient eof" 1>&2
      exit 3
    fi
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    while IFS= read -r _line; do
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"eof_recovered"}}'
      echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"eof_recovered","num_turns":1,"usage":{"input_tokens":5,"output_tokens":2,"cache_read_tokens":0}}}'
    done
    ;;
  after_accept_eof)
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    IFS= read -r _line
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo "CANARY_APP_E2E_STDERR_263 crashed after accept" 1>&2
    exit 9
    ;;
  ok)
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    while IFS= read -r _line; do
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
      echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"recovered_ok"}}'
      echo '{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"recovered_ok","num_turns":1,"usage":{"input_tokens":5,"output_tokens":2,"cache_read_tokens":0}}}'
    done
    ;;
esac
`, modelsOKFile, secrets[2], spawnFile, spawnFile, modeFile, secrets[0], secrets[1], secrets[2], secrets[3], secrets[0], secrets[2])

	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsOKFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	plugDir := filepath.Join(tmp, "plugin")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "init.lua"), []byte(initLua), 0o644); err != nil {
		t.Fatal(err)
	}

	var logMu sync.Mutex
	var logBuf strings.Builder
	h := luaplugin.NewHostWithConfig(luaplugin.HostConfig{
		Runtime: luaplugin.RuntimeInfo{Workdir: t.TempDir()},
		PluginConfigs: map[string]map[string]any{
			"antigravity": {
				"defer_to_claude":   false,
				"model":             "Gemini 3.8 Flash (High)",
				"auth_cooldown_sec": 30,
			},
		},
		Logf: func(s string) {
			logMu.Lock()
			logBuf.WriteString(s + "\n")
			logMu.Unlock()
		},
	})
	if _, err := h.Load(context.Background(), plugDir); err != nil {
		t.Fatalf("Load plugin: %v", err)
	}
	defer func() { _ = h.Unload("antigravity") }()

	getLogs := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuf.String()
	}
	var portNum int
	for _, line := range strings.Split(getLogs(), "\n") {
		if i := strings.Index(line, "shim on 127.0.0.1:"); i >= 0 {
			fmt.Sscanf(line[i:], "shim on 127.0.0.1:%d", &portNum)
		}
	}
	if portNum == 0 {
		t.Fatalf("plugin shim did not start; logs:\n%s", getLogs())
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d/v1", portNum)

	setMode := func(m string) {
		t.Helper()
		if err := os.WriteFile(modeFile, []byte(m), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resetSpawns := func() { _ = os.Remove(spawnFile) }
	spawns := func() int {
		b, err := os.ReadFile(spawnFile)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "x")
	}
	assertNoSecrets := func(where, s string) {
		t.Helper()
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				t.Fatalf("secret %q leaked in %s: %s", sec, where, s)
			}
		}
	}

	newApp := func() (*App, session.SessionID) {
		store, err := jsonl.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		a := closeAfter(t, New(store, openai.New(baseURL, ""), builtin.Default(), bus.New(), nil, Config{Permission: "allow"}))
		sid, err := a.CreateSession(context.Background(), command.CreateSession{Workdir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return a, sid
	}

	// 1. Immediate startup auth failure: no 6-retry loop, non-resumable auth error, user action,
	// prior conversation & tool result preserved, no secrets leaked, and repeat requests suppressed.
	resetSpawns()
	setMode("auth_immediate")
	a, sid := newApp()
	ctx := context.Background()
	pd, _ := json.Marshal(event.PromptSubmittedData{
		MessageID: "u_prev",
		Parts:     []session.Part{{Kind: session.PartText, Text: "prior user question"}},
	})
	if err := a.appendFact(ctx, sid, event.TypePromptSubmitted, event.Actor{Kind: event.ActorUser, ID: "u"}, pd); err != nil {
		t.Fatal(err)
	}
	actor := event.Actor{Kind: event.ActorAgent, ID: "main"}
	a.appendPart(ctx, sid, actor, "a_prev", session.RoleAssistant, session.Part{
		Kind:     session.PartToolCall,
		ToolCall: &session.ToolCall{CallID: "call_done_e2e", Name: "read", Args: json.RawMessage(`{"path":"README.md"}`)},
	})
	resRaw, _ := json.Marshal("completed_tool_output_preserved_e2e")
	a.appendPart(ctx, sid, actor, "t_prev", session.RoleTool, session.Part{
		Kind:       session.PartToolResult,
		ToolResult: &session.ToolResult{CallID: "call_done_e2e", Content: resRaw},
	})
	a.Submit(ctx, command.SubmitPrompt{SessionID: sid, Parts: []session.Part{{Kind: session.PartText, Text: "continue"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	evs := waitForTerminal(t, a, sid)
	if n := spawns(); n != 1 {
		t.Fatalf("confirmed startup auth failure must spawn 1 child (no 6-retry loop): got %d", n)
	}
	var foundAuth, foundPrompt, foundTool bool
	for _, ev := range evs {
		raw := string(ev.Data)
		assertNoSecrets("startup_auth_event", raw)
		if strings.Contains(raw, "prior user question") {
			foundPrompt = true
		}
		if strings.Contains(raw, "completed_tool_output_preserved_e2e") {
			foundTool = true
		}
		if ev.Type == event.TypeError {
			var ed event.ErrorData
			if err := json.Unmarshal(ev.Data, &ed); err != nil {
				t.Fatal(err)
			}
			if ed.Kind == string(port.KindAuth) && !ed.Resumable && strings.Contains(ed.Message, "/antigravity-login") {
				foundAuth = true
			}
		}
	}
	if !foundAuth || !foundPrompt || !foundTool {
		t.Fatalf("auth=%v prompt=%v tool=%v; events=%v", foundAuth, foundPrompt, foundTool, typesOf(evs))
	}

	// Second request during auth cooldown must NOT spawn another child.
	a2, sid2 := newApp()
	a2.Submit(ctx, command.SubmitPrompt{SessionID: sid2, Parts: []session.Part{{Kind: session.PartText, Text: "second request"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	_ = waitForTerminal(t, a2, sid2)
	if n := spawns(); n != 1 {
		t.Fatalf("repeat request during auth failure must not respawn agy: got %d spawns, want 1", n)
	}

	// 2. Auth recovery -> new request succeeds normally.
	setMode("ok")
	if msg, ok, err := h.RunCommand("s1", "antigravity-login", nil); err != nil || !ok || strings.Contains(msg, "not signed in") {
		t.Fatalf("antigravity-login failed: msg=%q ok=%v err=%v", msg, ok, err)
	}
	a3, sid3 := newApp()
	a3.Submit(ctx, command.SubmitPrompt{SessionID: sid3, Parts: []session.Part{{Kind: session.PartText, Text: "after recovery"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	evs3 := waitForTerminal(t, a3, sid3)
	if countType(evs3, event.TypeError) != 0 {
		t.Fatalf("expected clean run after auth recovery, events=%v", typesOf(evs3))
	}
	if n := spawns(); n != 2 {
		t.Fatalf("expected 2 total spawns after recovery, got %d", n)
	}

	// 3. Mid-write auth failure on large prompt -> 1 spawn, non-retryable auth error, no secret leak.
	resetSpawns()
	setMode("auth_midwrite")
	a4, sid4 := newApp()
	bigPrompt := strings.Repeat("p", 280000)
	a4.Submit(ctx, command.SubmitPrompt{SessionID: sid4, Parts: []session.Part{{Kind: session.PartText, Text: bigPrompt}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	evs4 := waitForTerminal(t, a4, sid4)
	if n := spawns(); n != 1 {
		t.Fatalf("mid-write auth failure must not retry: got %d spawns, want 1", n)
	}
	for _, ev := range evs4 {
		assertNoSecrets("midwrite_auth_event", string(ev.Data))
	}
	// Clear gate for next cases.
	_, _, _ = h.RunCommand("s1", "antigravity-login", nil)

	// 4. Unknown mid-write broken pipe -> NOT misclassified as auth; retries and recovers.
	resetSpawns()
	setMode("unknown_midwrite_then_ok")
	a5, sid5 := newApp()
	a5.Submit(ctx, command.SubmitPrompt{SessionID: sid5, Parts: []session.Part{{Kind: session.PartText, Text: bigPrompt}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	evs5 := waitForTerminal(t, a5, sid5)
	if n := spawns(); n != 2 {
		t.Fatalf("unknown mid-write broken pipe should recover on retry: got %d spawns, want 2", n)
	}
	if countType(evs5, event.TypeError) != 0 {
		t.Fatalf("recovered mid-write should have no terminal error, events=%v", typesOf(evs5))
	}

	// 5. Unknown pre-response EOF -> NOT misclassified as auth; retries and recovers.
	resetSpawns()
	setMode("unknown_eof_then_ok")
	a6, sid6 := newApp()
	a6.Submit(ctx, command.SubmitPrompt{SessionID: sid6, Parts: []session.Part{{Kind: session.PartText, Text: "hello eof"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	evs6 := waitForTerminal(t, a6, sid6)
	if n := spawns(); n != 2 {
		t.Fatalf("unknown pre-response EOF should recover on retry: got %d spawns, want 2", n)
	}
	if countType(evs6, event.TypeError) != 0 {
		t.Fatalf("recovered pre-response EOF should have no terminal error, events=%v", typesOf(evs6))
	}

	// 6. Exit after user_input acceptance -> delivery_uncertain, 1 spawn (prevents duplicate execution).
	resetSpawns()
	setMode("after_accept_eof")
	a7, sid7 := newApp()
	a7.Submit(ctx, command.SubmitPrompt{SessionID: sid7, Parts: []session.Part{{Kind: session.PartText, Text: "deploy once"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "u"}})
	_ = waitForTerminal(t, a7, sid7)
	if n := spawns(); n != 1 {
		t.Fatalf("post-acceptance exit must not duplicate execution: got %d spawns, want 1", n)
	}

	assertNoSecrets("plugin_logs", getLogs())
}

// TestRealAntigravityPluginFakeAgyEndToEnd runs the full App->OpenAI->Lua->fake-agy matrix
// against the local plugins/antigravity plugin when present (or MAGI_ANTIGRAVITY_PLUGIN_DIR).
func TestRealAntigravityPluginFakeAgyEndToEnd(t *testing.T) {
	root := os.Getenv("MAGI_ANTIGRAVITY_PLUGIN_DIR")
	if root == "" {
		var err error
		root, err = filepath.Abs(filepath.Join("..", "..", "plugins", "antigravity"))
		if err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(root, "plugin.toml"))
	if err != nil {
		t.Skipf("plugins/antigravity is not checked out here: %v", err)
	}
	initLua, err := os.ReadFile(filepath.Join(root, "init.lua"))
	if err != nil {
		t.Fatal(err)
	}
	runFakeAgyAppMatrix(t, string(manifest), string(initLua))
}

// TestPipeShimFakeAgyEndToEnd always runs in CI (even when plugins/antigravity is excluded) and
// exercises the exact Go bridge_pipe -> OpenAI adapter -> App retry/auth/delivery_uncertain path
// with a real fake agy subprocess.
func TestPipeShimFakeAgyEndToEnd(t *testing.T) {
	manifest := "name = \"antigravity\"\ncapabilities = [\"command\"]\npermissions = [\"net:listen\", \"exec:agy\"]\n"
	initLua := `
local AUTH_COOLDOWN_SEC = tonumber(magi.store_get('auth_cooldown_sec', 15)) or 15
local authGate = nil
local function nowUnix() return tonumber(magi.time('unix')) or 0 end
local function clearAuth() authGate = nil end
local function recordAuth(f) authGate = { until_ts = nowUnix() + AUTH_COOLDOWN_SEC, exit_code = f and f.exit_code or nil } end
local function authEnv(f)
  local suf = (f and f.exit_code ~= nil) and (' (exit status ' .. tostring(f.exit_code) .. ')') or ''
  return { error = { type = 'authentication_error', code = 'auth_required', message = 'Antigravity (agy) authentication failed' .. suf .. '. Run agy in a terminal or /antigravity-login.' } }
end
local function httpAuth(f)
  return { status = 401, headers = { ['Content-Type'] = 'application/json' }, body = magi.json_encode(authEnv(f)) }
end
local function classify(raw)
  local m = (raw or ''):lower()
  if m:find('authentication failed', 1, true) or m:find('non-interactive login', 1, true) or m:find('oauth login required', 1, true) or m:find('keychain', 1, true) then
    return 'auth'
  end
  return 'unknown'
end
local function inspect(pipe, errText)
  local info = pipe.exit_info()
  local raw = tostring(info.stderr or '') .. '\n' .. tostring(info.error or '') .. '\n' .. tostring(errText or '')
  local code = (type(info.exit_code) == 'number' and info.exit_code >= 0) and info.exit_code or nil
  local detail = code and ('exit status ' .. tostring(code)) or 'process exited'
  return { kind = classify(raw), exit_code = code, safe_detail = detail }
end
local function frame(j) return 'data: ' .. j .. '\n\n' end
local function handle(req)
  if req.method == 'POST' and req.path:find('/chat/completions', 1, true) then
    if authGate and nowUnix() < authGate.until_ts then return httpAuth(authGate) end
    local p = magi.pipe('agy', {'--input-format', 'stream-json', '--output-format', 'stream-json'}, { neutral_dir = true })
    local ok, werr = p.write(req.body)
    if not ok then
      local f = inspect(p, werr)
      p.close()
      magi.log('[antigravity] write failed kind=' .. f.kind .. ' detail=' .. f.safe_detail)
      if f.kind == 'auth' then recordAuth(f); return httpAuth(f) end
      return { status = 502, headers = { ['Content-Type'] = 'application/json' }, body = magi.json_encode({ error = { message = 'agy did not take the message (' .. f.safe_detail .. ')' } }) }
    end
    local accepted, done = false, false
    local body = function()
      if done then return nil end
      local line, rerr = p.read({ timeout = '20ms' })
      if line == nil then
        if rerr ~= nil or not p.alive() then
          local f = inspect(p, rerr)
          done = true
          p.close()
          magi.log('[antigravity] read eof kind=' .. f.kind .. ' detail=' .. f.safe_detail)
          if f.kind == 'auth' then
            recordAuth(f)
            return frame(magi.json_encode(authEnv(f))) .. 'data: [DONE]\n\n'
          end
          if accepted then
            return frame(magi.json_encode({ error = { type = 'delivery_uncertain', code = 'delivery_uncertain', message = 'agy exited after accepting (' .. f.safe_detail .. ')' } })) .. 'data: [DONE]\n\n'
          end
          return frame(magi.json_encode({ error = { message = 'agy exited before answering (' .. f.safe_detail .. ')' } })) .. 'data: [DONE]\n\n'
        end
        return ''
      end
      local ev = magi.json_decode(line)
      if type(ev) == 'table' and ev.event == 'step_update' and type(ev.step_update) == 'table' then
        accepted = true
        if ev.step_update.step_type == 'agent_response' then
          clearAuth()
          return frame(magi.json_encode({ object = 'chat.completion.chunk', choices = {{ index = 0, delta = { role = 'assistant', content = ev.step_update.text_delta }, finish_reason = nil }} }))
        end
      elseif type(ev) == 'table' and ev.event == 'result' then
        clearAuth()
        done = true
        p.close()
        return frame(magi.json_encode({ object = 'chat.completion.chunk', choices = {{ index = 0, delta = {}, finish_reason = 'stop' }} })) .. 'data: [DONE]\n\n'
      end
      return ''
    end
    return { status = 200, headers = { ['Content-Type'] = 'text/event-stream' }, body = body }
  end
  return { status = 404, body = '{}' }
end
magi.register_command{
  name = 'antigravity-login',
  description = 'check login',
  execute = function(_)
    local r = magi.exec('agy', {'models'}, { timeout = '5s' })
    if r and r.code == 0 then clearAuth(); return end
    return 'not signed in'
  end,
}
local srv = magi.serve({ port = 0, handler = handle })
magi.log('[antigravity] shim on 127.0.0.1:' .. tostring(srv.port))
`
	runFakeAgyAppMatrix(t, manifest, initLua)
}
