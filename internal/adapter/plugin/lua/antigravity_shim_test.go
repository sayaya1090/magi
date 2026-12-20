package lua

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/testenv"
)

// The antigravity shim, end to end, against a fake `agy` that speaks the stream-json dialect
// measured on 2026-09-05. Three things it must do that the `agy --print`-per-request shim did not:
//  1. stream — the first content frame arrives before the child's last line;
//  2. keep one child per conversation — a request whose messages extend the last one is a second
//     turn of the SAME child (the fake answers "turnN"), not a fresh process;
//  3. keep TOOL_CALL lines out of the prose and hand them back as tool_calls.
//
// Thinking arrives as reasoning_content, and usage (with cache reads) closes the stream.
func TestAntigravityShimStreamsAndKeepsOneChildPerConversation(t *testing.T) {
	testenv.NeedSymlink(t)
	root := os.Getenv("MAGI_ANTIGRAVITY_PLUGIN_DIR")
	if root == "" {
		var err error
		root, err = filepath.Abs(filepath.Join("..", "..", "..", "..", "plugins", "antigravity"))
		if err != nil {
			t.Fatal(err)
		}
	}
	// The plugin lives outside the repository on purpose (.git/info/exclude) — where it is absent
	// this test has nothing to measure and says so rather than failing.
	manifest, err := os.ReadFile(filepath.Join(root, "plugin.toml"))
	if err != nil {
		t.Skipf("plugins/antigravity is not checked out here: %v", err)
	}
	initLua, err := os.ReadFile(filepath.Join(root, "init.lua"))
	if err != nil {
		t.Fatal(err)
	}
	fake, _ := filepath.Abs(filepath.Join("testdata", "fake-agy.sh"))
	bin := t.TempDir()
	if err := os.Symlink(fake, filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	reg := &stubBaseReg{}
	h, out := loadHost(t, HostConfig{BaseReg: reg, PluginConfigs: map[string]map[string]any{
		"antigravity": {"defer_to_claude": false, "model": "Gemini 3.8 Flash (High)"},
	}}, string(manifest), string(initLua))
	defer func() { _ = h.Unload("antigravity") }()
	var port int
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "shim on 127.0.0.1:"); i >= 0 {
			fmt.Sscanf(line[i:], "shim on 127.0.0.1:%d", &port)
		}
	}
	if port == 0 {
		t.Fatalf("the shim did not start; logs:\n%s", out)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port)

	ask := func(body string) (frames []string, firstAt, lastAt time.Duration) {
		t.Helper()
		start := time.Now()
		resp, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			if firstAt == 0 {
				firstAt = time.Since(start)
			}
			frames = append(frames, strings.TrimPrefix(line, "data: "))
		}
		lastAt = time.Since(start)
		return
	}
	joined := func(frames []string) string { return strings.Join(frames, "\n") }

	// 1. first turn: streams, thinks, closes with usage.
	// Every request ends with magi's one-request user message ("# Runtime context …") that the next
	// request no longer has — it must not count as part of the conversation's identity.
	f1, first, last := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"system","content":"now it is early"},{"role":"user","content":"hi"},{"role":"user","content":"# Runtime context (your live plan): step 1"}]}`)
	all := joined(f1)
	if !strings.Contains(all, `"content":"hello "`) || !strings.Contains(all, `"content":"turn1"`) {
		t.Fatalf("prose did not stream as content frames:\n%s", all)
	}
	if !strings.Contains(all, `"reasoning_content":"hmm"`) {
		t.Fatalf("thinking did not arrive as reasoning_content:\n%s", all)
	}
	if !strings.Contains(all, `"cached_tokens":4`) || !strings.Contains(all, `"finish_reason":"stop"`) {
		t.Fatalf("no usage / finish frame:\n%s", all)
	}
	if last-first < 200*time.Millisecond {
		t.Fatalf("the whole answer arrived at once (first %v, last %v) — not streamed", first, last)
	}

	// 2. second turn on the same conversation: the child remembers (turn2), no new process — even
	// though magi rebuilt the system message with a different context block (it does, every turn).
	f2, _, _ := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"system","content":"now it is later"},{"role":"user","content":"hi"},{"role":"assistant","content":"hello turn1 (as magi re-renders it)"},{"role":"user","content":"again"},{"role":"user","content":"# Runtime context (your live plan): step 2"}]}`)
	if !strings.Contains(joined(f2), `"content":"turn2"`) {
		t.Fatalf("second request did not continue the same child (expected turn2):\n%s", joined(f2))
	}

	// 3. a different conversation gets its own child (turn1 again), and a TOOL_CALL becomes tool_calls.
	f3, _, _ := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"please CALLME"}],"tools":[{"type":"function","function":{"name":"list_slides","description":"x","parameters":{"type":"object"}}}]}`)
	all3 := joined(f3)
	if !strings.Contains(all3, `"name":"list_slides"`) || !strings.Contains(all3, `"finish_reason":"tool_calls"`) {
		t.Fatalf("TOOL_CALL did not become a tool_calls frame:\n%s", all3)
	}
	if strings.Contains(all3, `TOOL_CALL`) {
		t.Fatalf("the TOOL_CALL line leaked into the prose:\n%s", all3)
	}
	if !strings.Contains(all3, `"content":"Sure.\n"`) {
		t.Fatalf("the prose before the call was lost:\n%s", all3)
	}

	// 4. Council queries run (one-shot, no tools, judging instructions).
	// They must not evict conversation 3's child or be confused with it.
	for _, member := range []string{"Melchior", "Balthasar", "Casper"} {
		fc, _, _ := ask(fmt.Sprintf(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"system","content":"You are %s, judging through the correctness lens."},{"role":"user","content":"check evidence"}]}`, member))
		if !strings.Contains(joined(fc), `"content":"turn1"`) {
			t.Fatalf("council call %s did not get its own child: %s", member, joined(fc))
		}
	}

	// 5. Turn 4 on conversation 3 continues the SAME child as f3 (turn2), NOT a new child!
	f4, _, _ := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"please CALLME"},{"role":"assistant","content":"Sure.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_slides","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"slides: [1, 2]"},{"role":"user","content":"next step"}],"tools":[{"type":"function","function":{"name":"list_slides","description":"x","parameters":{"type":"object"}}}]}`)
	all4 := joined(f4)
	if !strings.Contains(all4, `"content":"turn2"`) {
		t.Fatalf("turn 4 on conversation 3 did not continue the same child (expected turn2 after council queries):\n%s", all4)
	}

	// 6. Intermediate turns handled by another provider (assistant prose + tool_calls) are fed in
	// renderTail when switching back to agy on the same child (caught_up_turn3).
	f5, _, _ := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"please CALLME"},{"role":"assistant","content":"Sure.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_slides","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"slides: [1, 2]"},{"role":"user","content":"next step"},{"role":"assistant","content":"hello turn2"},{"role":"user","content":"switched away"},{"role":"assistant","content":"OTHER_PROVIDER_ANSWER","tool_calls":[{"id":"call_other","type":"function","function":{"name":"list_slides","arguments":"{\"filter\":\"OTHER_PROVIDER_ARG\"}"}}]},{"role":"tool","tool_call_id":"call_other","content":"slides: [3]"},{"role":"user","content":"switched back to agy"}],"tools":[{"type":"function","function":{"name":"list_slides","description":"x","parameters":{"type":"object"}}}]}`)
	all5 := joined(f5)
	if !strings.Contains(all5, `"content":"caught_up_turn3"`) {
		t.Fatalf("intermediate assistant turns from another provider were lost in renderTail:\n%s", all5)
	}

	// 7. /props advertises prefill capability for council real-time accumulation.
	propsURL := fmt.Sprintf("http://127.0.0.1:%d/props", port)
	presp, err := http.Get(propsURL)
	if err != nil {
		t.Fatalf("GET /props: %v", err)
	}
	pbody, _ := io.ReadAll(presp.Body)
	presp.Body.Close()
	if !strings.Contains(string(pbody), `"prefill_endpoint":"/v1/prefill"`) {
		t.Fatalf("expected prefill_endpoint in /props, got:\n%s", string(pbody))
	}

	// 8. /v1/prefill pre-warms background council session.
	prefillURL := fmt.Sprintf("http://127.0.0.1:%d/v1/prefill", port)
	pResp, err := http.Post(prefillURL, "application/json", strings.NewReader(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"# Chronological turn history\n## 1 Tool result\nfile created"}]}`))
	if err != nil {
		t.Fatalf("POST /v1/prefill: %v", err)
	}
	defer pResp.Body.Close()
	if pResp.StatusCode != 200 {
		t.Fatalf("POST /v1/prefill status: %d", pResp.StatusCode)
	}

	// The council grows a single user message in place. A prepared child
	// must accept only new bytes, then leave the preparation pool for good.
	t.Run("growing evidence and disposable review", func(t *testing.T) {
		request := func(system string, content any) string {
			b, err := json.Marshal(map[string]any{"model": "Gemini 3.8 Flash (High)", "reasoning_effort": "high", "messages": []any{
				map[string]string{"role": "system", "content": system}, map[string]any{"role": "user", "content": content},
			}})
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		const initial = "CACHE_SEGMENT_1"
		const extended = initial + " CACHE_SEGMENT_2"
		for _, text := range []string{initial, initial, extended} {
			resp, err := http.Post(prefillURL, "application/json", strings.NewReader(request("sys", text)))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatal(resp.Status)
			}
		}
		check := func(body, turn string) {
			t.Helper()
			frames, _, _ := ask(body)
			if !strings.Contains(joined(frames), turn) {
				t.Fatalf("expected %s, got %s", turn, joined(frames))
			}
		}
		check(request("different", extended+" CACHE_REVIEW"), "turn1")
		check(request("sys", "diverged "+extended+" CACHE_REVIEW"), "turn1")
		check(request("sys", []map[string]string{{"type": "text", "text": extended + " more"}, {"type": "text", "text": "CACHE_REVIEW"}}), "turn3")
		check(request("sys", extended+" # Judging instructions"), "turn1")
	})

	// 9. Oversized history (>160KB) must preserve the newest user request at the tail (CALLME)
	// instead of letting agy truncate the tail off.
	huge := strings.Repeat("x", 180000)
	f9, _, _ := ask(fmt.Sprintf(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"system","content":"sys"},{"role":"user","content":"old first request"},{"role":"tool","tool_call_id":"call_big","content":%q},{"role":"user","content":"please CALLME"}],"tools":[{"type":"function","function":{"name":"list_slides","description":"x","parameters":{"type":"object"}}}]}`, huge))
	all9 := joined(f9)
	if !strings.Contains(all9, `"name":"list_slides"`) {
		t.Fatalf("oversized history dropped the newest user request (CALLME):\n%s", all9)
	}
}

// TestAntigravityShimAuthFailureExitClassificationAndRecovery exercises the real Antigravity
// plugin against a controllable fake `agy` binary across confirmed auth failures, mid-write
// exits, pre-response EOFs, delivery-uncertain exits, auth-gate suppression, and recovery.
func TestAntigravityShimAuthFailureExitClassificationAndRecovery(t *testing.T) {
	root := os.Getenv("MAGI_ANTIGRAVITY_PLUGIN_DIR")
	if root == "" {
		var err error
		root, err = filepath.Abs(filepath.Join("..", "..", "..", "..", "plugins", "antigravity"))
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

	tmp := t.TempDir()
	modeFile := filepath.Join(tmp, "mode")
	spawnFile := filepath.Join(tmp, "spawns")
	modelsOKFile := filepath.Join(tmp, "models_ok")
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	secrets := []string{
		"sk-shimcanary999999",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJzaGltIn0.c2hpbXNpZw",
		"CANARY_RAW_STDERR_SECRET_263",
		"alice-secret-login@example.invalid",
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
mode=$(cat %q 2>/dev/null || echo ok)
case "$mode" in
  auth_immediate)
    echo "keychain lookup timed out; automatic authentication failed; non-interactive login unavailable; token=%s Bearer %s %s %s" 1>&2
    exit 41
    ;;
  auth_midwrite)
    sleep 0.05
    echo "oauth login required; keychain denied %s %s" 1>&2
    exit 42
    ;;
  unknown_midwrite)
    echo "CANARY_RAW_STDERR_SECRET_263 broken worker" 1>&2
    exit 7
    ;;
  unknown_eof)
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    echo "CANARY_RAW_STDERR_SECRET_263 unexpected disconnect" 1>&2
    exit 3
    ;;
  after_accept_eof)
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    IFS= read -r _line
    echo '{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}'
    echo "CANARY_RAW_STDERR_SECRET_263 died after accepting" 1>&2
    exit 9
    ;;
  auth_eof)
    echo '{"event":"init","conversation_id":"c1","init":{"cwd":"/","tools":[]}}'
    IFS= read -r _line
    sleep 0.05
    echo "authentication expired; please sign in %s %s" 1>&2
    exit 43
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
`, modelsOKFile, secrets[2], spawnFile, modeFile, secrets[0], secrets[1], secrets[2], secrets[3], secrets[0], secrets[2], secrets[1], secrets[2])

	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsOKFile, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var logMu sync.Mutex
	var logBuf strings.Builder
	h := NewHostWithConfig(HostConfig{
		Runtime: RuntimeInfo{Workdir: t.TempDir()},
		BaseReg: &stubBaseReg{},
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
	dir := writePlugin(t, string(manifest), string(initLua))
	if _, err := h.Load(context.Background(), dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer func() { _ = h.Unload("antigravity") }()

	getLogs := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuf.String()
	}
	var port int
	for _, line := range strings.Split(getLogs(), "\n") {
		if i := strings.Index(line, "shim on 127.0.0.1:"); i >= 0 {
			fmt.Sscanf(line[i:], "shim on 127.0.0.1:%d", &port)
		}
	}
	if port == 0 {
		t.Fatalf("shim did not start; logs:\n%s", getLogs())
	}
	compURL := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port)
	prefillURL := fmt.Sprintf("http://127.0.0.1:%d/v1/prefill", port)

	setMode := func(m string) {
		t.Helper()
		if err := os.WriteFile(modeFile, []byte(m), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spawns := func() int {
		b, err := os.ReadFile(spawnFile)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "x")
	}
	resetSpawns := func() {
		_ = os.Remove(spawnFile)
	}
	post := func(u, body string) (int, string) {
		t.Helper()
		resp, err := http.Post(u, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", u, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.StatusCode, string(b)
	}
	assertNoSecrets := func(where, text string) {
		t.Helper()
		for _, sec := range secrets {
			if strings.Contains(text, sec) {
				t.Fatalf("secret %q leaked in %s: %s", sec, where, text)
			}
		}
	}
	smallReq := `{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"hi"}]}`
	bigReq := fmt.Sprintf(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":%q}]}`, strings.Repeat("a", 300000))

	// 1. Immediate auth failure on startup -> auth error (not 502), user action hint, no secret leak.
	resetSpawns()
	setMode("auth_immediate")
	st, body := post(compURL, smallReq)
	if st != 401 && !(st == 200 && strings.Contains(body, `"authentication_error"`)) {
		t.Fatalf("immediate auth failure: status=%d body=%s", st, body)
	}
	if !strings.Contains(body, `"authentication_error"`) || !strings.Contains(body, `"auth_required"`) || !strings.Contains(body, "/antigravity-login") {
		t.Fatalf("expected structured auth error with action hint, got: %s", body)
	}
	assertNoSecrets("immediate_auth_body", body)
	if n := spawns(); n != 1 {
		t.Fatalf("expected 1 child spawn on initial auth failure, got %d", n)
	}

	// 2. Repeated requests (completions + prefill) during cooldown must NOT spawn new children.
	for i := 0; i < 3; i++ {
		st2, body2 := post(compURL, smallReq)
		if st2 != 401 || !strings.Contains(body2, `"authentication_error"`) {
			t.Fatalf("gated request %d: status=%d body=%s", i, st2, body2)
		}
	}
	stP, bodyP := post(prefillURL, smallReq)
	if stP != 401 || !strings.Contains(bodyP, `"authentication_error"`) {
		t.Fatalf("gated prefill: status=%d body=%s", stP, bodyP)
	}
	if n := spawns(); n != 1 {
		t.Fatalf("auth cooldown gate must suppress repeat child spawns: got %d, want 1", n)
	}

	// 3. After auth recovery (/antigravity-login succeeds), new request executes normally.
	setMode("ok")
	if msg, ok, err := h.RunCommand("s1", "antigravity-login", nil); err != nil || !ok || strings.Contains(msg, "not signed in") {
		t.Fatalf("antigravity-login recovery failed: msg=%q ok=%v err=%v", msg, ok, err)
	}
	st3, body3 := post(compURL, smallReq)
	if st3 != 200 || !strings.Contains(body3, "recovered_ok") {
		t.Fatalf("expected recovery after login, status=%d body=%s", st3, body3)
	}
	if n := spawns(); n != 2 {
		t.Fatalf("expected 1 new spawn after recovery (total 2), got %d", n)
	}

	// 4. Mid-write auth failure on large payload -> 401 auth error, exit status 42, no leak.
	resetSpawns()
	setMode("auth_midwrite")
	st4, body4 := post(compURL, bigReq)
	if st4 != 401 || !strings.Contains(body4, `"authentication_error"`) || !strings.Contains(body4, "exit status 42") {
		t.Fatalf("mid-write auth failure: status=%d body=%s", st4, body4)
	}
	assertNoSecrets("midwrite_auth_body", body4)
	// Clear auth gate via /antigravity-login for the next sub-scenario.
	_, _, _ = h.RunCommand("s1", "antigravity-login", nil)

	// 5. Unknown mid-write broken pipe -> 502 (NOT auth), exit status 7, no stderr leak, does NOT trip auth gate.
	setMode("unknown_midwrite")
	st5, body5 := post(compURL, bigReq)
	if st5 != 502 || strings.Contains(body5, `"authentication_error"`) || !strings.Contains(body5, "exit status 7") {
		t.Fatalf("unknown mid-write should stay retryable 502 with exit status 7, got status=%d body=%s", st5, body5)
	}
	assertNoSecrets("unknown_midwrite_body", body5)

	// 6. Unknown EOF before acceptance -> retryable "exited before answering (exit status 3)", NOT auth, NOT delivery_uncertain.
	setMode("unknown_eof")
	st6, body6 := post(compURL, smallReq)
	if st6 != 200 || !strings.Contains(body6, "agy exited before answering (exit status 3)") || strings.Contains(body6, `"authentication_error"`) || strings.Contains(body6, "delivery_uncertain") {
		t.Fatalf("unknown pre-response EOF misclassified: status=%d body=%s", st6, body6)
	}
	assertNoSecrets("unknown_eof_body", body6)

	// 7. Exit after user_input acceptance -> delivery_uncertain (prevents duplicate execution).
	setMode("after_accept_eof")
	st7, body7 := post(compURL, smallReq)
	if st7 != 200 || !strings.Contains(body7, `"delivery_uncertain"`) || !strings.Contains(body7, "exit status 9") {
		t.Fatalf("post-acceptance exit must emit delivery_uncertain: status=%d body=%s", st7, body7)
	}
	assertNoSecrets("after_accept_body", body7)

	// 8. Auth failure after write (pre-response EOF with auth stderr) -> SSE authentication_error, trips gate.
	setMode("auth_eof")
	st8, body8 := post(compURL, smallReq)
	if st8 != 200 || !strings.Contains(body8, `"authentication_error"`) || !strings.Contains(body8, "exit status 43") {
		t.Fatalf("auth EOF must emit authentication_error: status=%d body=%s", st8, body8)
	}
	assertNoSecrets("auth_eof_body", body8)
	assertNoSecrets("plugin_logs", getLogs())
}

// TestAntigravityShimUsageNormalizationAndLifecycle verifies that the Antigravity shim turns
// agy's cumulative conversation usage (with separated uncached input_tokens and cache_read_tokens)
// into per-request OpenAI-compatible usage deltas across:
//   - multi-turn same conversation (issue #277 exact mock: (100,0,10) -> (120,80,15))
//   - counter reset on the same child
//   - conversation_id switch on the same child
//   - child restart after exit
//   - interleaved parallel conversations
//   - unreported cache vs explicit 0 cache_read_tokens
//   - /v1/prefill and subsequent /v1/chat/completions sharing normalized rules & spend store
func TestAntigravityShimUsageNormalizationAndLifecycle(t *testing.T) {
	testenv.NeedSymlink(t)
	root := os.Getenv("MAGI_ANTIGRAVITY_PLUGIN_DIR")
	if root == "" {
		var err error
		root, err = filepath.Abs(filepath.Join("..", "..", "..", "..", "plugins", "antigravity"))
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
	fake, _ := filepath.Abs(filepath.Join("testdata", "fake-agy.sh"))
	bin := t.TempDir()
	if err := os.Symlink(fake, filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	dataDir := t.TempDir()
	reg := &stubBaseReg{}
	h, out := loadHost(t, HostConfig{
		BaseReg: reg,
		DataDir: dataDir,
		PluginConfigs: map[string]map[string]any{
			"antigravity": {"defer_to_claude": false, "model": "Gemini 3.8 Flash (High)"},
		},
	}, string(manifest), string(initLua))
	defer func() { _ = h.Unload("antigravity") }()

	var port int
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "shim on 127.0.0.1:"); i >= 0 {
			fmt.Sscanf(line[i:], "shim on 127.0.0.1:%d", &port)
		}
	}
	if port == 0 {
		t.Fatalf("the shim did not start; logs:\n%s", out)
	}
	compURL := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", port)
	prefillURL := fmt.Sprintf("http://127.0.0.1:%d/v1/prefill", port)

	type sseUsage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Details    *struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	parseUsage := func(body string) *sseUsage {
		t.Helper()
		var got *sseUsage
		sc := bufio.NewScanner(strings.NewReader(body))
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
				continue
			}
			var chunk struct {
				Usage *sseUsage `json:"usage"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err == nil && chunk.Usage != nil {
				got = chunk.Usage
			}
		}
		return got
	}
	ask := func(reqBody string) (string, *sseUsage) {
		t.Helper()
		resp, err := http.Post(compURL, "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatalf("POST completions: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("POST completions status=%d body=%s", resp.StatusCode, string(raw))
		}
		return string(raw), parseUsage(string(raw))
	}
	checkUsage := func(label string, u *sseUsage, wantIn, wantOut int, wantReported bool, wantCached int) {
		t.Helper()
		if u == nil {
			t.Fatalf("%s: missing usage frame", label)
		}
		reported := u.Details != nil
		cached := 0
		if reported {
			cached = u.Details.Cached
		}
		if u.Prompt != wantIn || u.Completion != wantOut || reported != wantReported || cached != wantCached {
			t.Errorf("%s: got in=%d out=%d cached=%d reported=%v, want %d/%d/%d/%v",
				label, u.Prompt, u.Completion, cached, reported, wantIn, wantOut, wantCached, wantReported)
		}
	}
	readSpend := func() (in, out, cached int) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dataDir, "plugin-data", "antigravity.json"))
		if err != nil {
			t.Fatalf("read plugin store: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("decode plugin store: %v", err)
		}
		toInt := func(k string) int {
			if v, ok := m[k].(float64); ok {
				return int(v)
			}
			return 0
		}
		return toInt("spend_in"), toInt("spend_out"), toInt("spend_cache_read")
	}

	// 1. Issue #277 exact two-call cumulative scenario on one conversation:
	//    Call 1: (100, 0, 10)  -> In=100, Cached=0 (reported), Out=10
	//    Call 2: (120, 80, 15) -> In=100 (20+80), Cached=80, Out=5
	//    Turn sum: In=200, Cached=80, Out=15 (40% hit rate)
	_, u1 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_TWO_CALL first"}]}`)
	checkUsage("two_call_1", u1, 100, 10, true, 0)
	_, u2 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_TWO_CALL first"},{"role":"assistant","content":"usage_step1"},{"role":"user","content":"second"}]}`)
	checkUsage("two_call_2", u2, 100, 5, true, 80)
	if sumIn, sumCached, sumOut := u1.Prompt+u2.Prompt, u1.Details.Cached+u2.Details.Cached, u1.Completion+u2.Completion; sumIn != 200 || sumCached != 80 || sumOut != 15 {
		t.Fatalf("two_call sum = (%d,%d,%d), want (200,80,15)", sumIn, sumCached, sumOut)
	}

	// 2. Counter reset on same child & conversation_id: (50, 10, 4) < prev (120, 80, 15) -> fresh In=60, Cached=10, Out=4.
	_, uReset := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_TWO_CALL first"},{"role":"assistant","content":"usage_step1"},{"role":"user","content":"second"},{"role":"assistant","content":"usage_step2"},{"role":"user","content":"USAGE_RESET"}]}`)
	checkUsage("counter_reset", uReset, 60, 4, true, 10)

	// 3. Conversation switch on same child (conversation_id c1 -> c2) with higher counts (150, 90, 20)
	//    must NOT subtract c1's baseline (50, 10, 4): want In=240, Cached=90, Out=20.
	_, uSwitch := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_TWO_CALL first"},{"role":"assistant","content":"usage_step1"},{"role":"user","content":"second"},{"role":"assistant","content":"usage_step2"},{"role":"user","content":"USAGE_RESET"},{"role":"assistant","content":"usage_after_reset"},{"role":"user","content":"USAGE_SWITCH_CONV"}]}`)
	checkUsage("conversation_switch", uSwitch, 240, 20, true, 90)

	// 4. Child restart after exit: first child exits after (100,0,10); fresh child returns (130,30,12)
	//    and must start from zero baseline -> In=160, Cached=30, Out=12.
	_, uDie := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_DIE_AFTER_TURN1"}]}`)
	checkUsage("before_restart", uDie, 100, 10, true, 0)
	_, uRestart := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_DIE_AFTER_TURN1"},{"role":"assistant","content":"die_turn1"},{"role":"user","content":"USAGE_RESTART_TURN2"}]}`)
	checkUsage("after_restart", uRestart, 160, 12, true, 30)

	// 5. Parallel / interleaved conversations A and B keep independent baselines.
	_, uA1 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PARALLEL_A"}]}`)
	checkUsage("parallel_A1", uA1, 100, 10, true, 0)
	_, uB1 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PARALLEL_B"}]}`)
	checkUsage("parallel_B1", uB1, 350, 20, true, 50)
	_, uA2 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PARALLEL_A"},{"role":"assistant","content":"parallel_a_1"},{"role":"user","content":"next A"}]}`)
	checkUsage("parallel_A2", uA2, 100, 5, true, 80)
	_, uB2 := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PARALLEL_B"},{"role":"assistant","content":"parallel_b_1"},{"role":"user","content":"next B"}]}`)
	checkUsage("parallel_B2", uB2, 240, 15, true, 200)

	// 6. Unreported cache vs explicit 0 cache_read_tokens.
	_, uNoCache := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_NO_CACHE"}]}`)
	checkUsage("unreported_cache", uNoCache, 60, 6, false, 0)
	_, uZeroCache := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_EXPLICIT_ZERO_CACHE"}]}`)
	checkUsage("explicit_zero_cache", uZeroCache, 60, 6, true, 0)

	// 7. Prefill and subsequent completion on the same session share the same delta/total rules.
	spendInBefore, spendOutBefore, spendCacheBefore := readSpend()
	pResp, err := http.Post(prefillURL, "application/json", strings.NewReader(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PREFILL prefix"}]}`))
	if err != nil {
		t.Fatalf("POST prefill: %v", err)
	}
	pBody, _ := io.ReadAll(pResp.Body)
	pResp.Body.Close()
	if pResp.StatusCode != 200 {
		t.Fatalf("POST prefill status=%d body=%s", pResp.StatusCode, string(pBody))
	}
	spendInMid, spendOutMid, spendCacheMid := readSpend()
	if spendInMid-spendInBefore != 100 || spendOutMid-spendOutBefore != 10 || spendCacheMid-spendCacheBefore != 0 {
		t.Errorf("prefill spend delta = (%d,%d,%d), want (100,10,0)",
			spendInMid-spendInBefore, spendOutMid-spendOutBefore, spendCacheMid-spendCacheBefore)
	}
	// Follow-up completion on the same prefilled child must emit only the post-prefill delta.
	_, uAfterPrefill := ask(`{"model":"Gemini 3.8 Flash (High)","messages":[{"role":"user","content":"USAGE_PREFILL prefix"},{"role":"user","content":"judge now"}]}`)
	checkUsage("after_prefill", uAfterPrefill, 100, 5, true, 80)
	spendInAfter, spendOutAfter, spendCacheAfter := readSpend()
	if spendInAfter-spendInBefore != 200 || spendOutAfter-spendOutBefore != 15 || spendCacheAfter-spendCacheBefore != 80 {
		t.Errorf("prefill+completion spend total delta = (%d,%d,%d), want (200,15,80)",
			spendInAfter-spendInBefore, spendOutAfter-spendOutBefore, spendCacheAfter-spendCacheBefore)
	}
}
