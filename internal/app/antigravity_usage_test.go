package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/llm/openai"
	luaplugin "github.com/sayaya1090/magi/internal/adapter/plugin/lua"
	"github.com/sayaya1090/magi/internal/adapter/store/jsonl"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/core/bus"
	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
	"github.com/sayaya1090/magi/internal/testenv"
)

// meteredShimCouncil performs one real metered LLM call against the shim during Deliberate so
// turn.finished.usage includes council tokens while turn.finished.held stays strictly the main
// conversation's last request.
type meteredShimCouncil struct {
	provider func() port.LLMProvider
	model    string
	calls    int
	err      error
}

func (c *meteredShimCouncil) Deliberate(ctx context.Context, _ port.DeliberationRequest) (council.Deliberation, error) {
	c.calls++
	ch, err := c.provider().StreamChat(ctx, port.ChatRequest{
		Model:  c.model,
		System: "You are Melchior. USAGE_COUNCIL",
		Messages: []session.Message{{
			Role:  session.RoleUser,
			Parts: []session.Part{{Kind: session.PartText, Text: "USAGE_COUNCIL verify"}},
		}},
	})
	if err != nil {
		c.err = err
		return council.Deliberation{}, err
	}
	for ev := range ch {
		if ev.Type == port.ProviderError && ev.Err != nil {
			c.err = ev.Err
		}
	}
	return council.Deliberation{Round: 1, Decision: council.Done}, nil
}

func (c *meteredShimCouncil) Advise(context.Context, port.AdviceRequest) (string, error) {
	return "ok", nil
}

func runFakeAgyUsageMatrix(t *testing.T, manifest, initLua string) {
	t.Helper()
	testenv.NeedSymlink(t)

	fake, err := filepath.Abs(filepath.Join("..", "adapter", "plugin", "lua", "testdata", "fake-agy.sh"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(fake, filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var logMu sync.Mutex
	var logs strings.Builder
	pluginDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.toml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "init.lua"), []byte(initLua), 0o600); err != nil {
		t.Fatal(err)
	}
	h := luaplugin.NewHostWithConfig(luaplugin.HostConfig{
		DataDir: t.TempDir(),
		PluginConfigs: map[string]map[string]any{
			"antigravity": {
				"defer_to_claude": false,
				"model":           "Gemini 3.8 Flash (High)",
			},
		},
		Logf: func(s string) {
			logMu.Lock()
			logs.WriteString(s + "\n")
			logMu.Unlock()
		},
	})
	if _, err := h.Load(context.Background(), pluginDir); err != nil {
		t.Fatalf("load plugin: %v", err)
	}
	defer func() { _ = h.Unload("antigravity") }()

	var portNum int
	logMu.Lock()
	logText := logs.String()
	logMu.Unlock()
	for _, line := range strings.Split(logText, "\n") {
		if i := strings.Index(line, "shim on 127.0.0.1:"); i >= 0 {
			fmt.Sscanf(line[i:], "shim on 127.0.0.1:%d", &portNum)
		}
	}
	if portNum == 0 {
		t.Fatalf("shim did not start; logs:\n%s", logText)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d/v1", portNum)

	// Scenario 1: Two-step main turn without council (issue #277 exact mock).
	// Call 1 cumulative (100,0,10) -> In=100, Cached=0, Out=10
	// Call 2 cumulative (120,80,15) -> In=100, Cached=80, Out=5
	// Turn sum: In=200, Cached=80, Out=15 (40% hit rate); Held: In=100, Cached=80, Out=5.
	t.Run("two_call_main_turn_without_council", func(t *testing.T) {
		store, err := jsonl.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		a := closeAfter(t, New(store, openai.New(baseURL, ""), builtin.Default(), bus.New(), nil, Config{
			Permission: "allow",
			Model:      session.ModelRef{Model: "Gemini 3.8 Flash (High)"},
		}))
		ctx := context.Background()
		sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Submit(ctx, command.SubmitPrompt{
			SessionID: sid,
			Parts:     []session.Part{{Kind: session.PartText, Text: "USAGE_TOOL_TWO_CALL"}},
		}); err != nil {
			t.Fatal(err)
		}
		evs := waitForTerminal(t, a, sid)
		var fin event.TurnFinishedData
		found := false
		for _, e := range evs {
			if e.Type == event.TypeTurnFinished && json.Unmarshal(e.Data, &fin) == nil {
				found = true
			}
		}
		if !found {
			t.Fatalf("no turn.finished recorded; events=%d", len(evs))
		}
		if fin.Usage.In != 200 || fin.Usage.Cached != 80 || fin.Usage.Out != 15 || !fin.Usage.CacheReported {
			t.Fatalf("turn.finished.usage = %+v, want In=200 Cached=80 Out=15 CacheReported=true", fin.Usage)
		}
		if fin.Held == nil || fin.Held.In != 100 || fin.Held.Cached != 80 || fin.Held.Out != 5 || !fin.Held.CacheReported {
			t.Fatalf("turn.finished.held = %+v, want In=100 Cached=80 Out=5 CacheReported=true", fin.Held)
		}
		st, err := a.ContextStateOf(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if st.Used != 105 || st.PromptIn != 100 || st.Cached != 80 || !st.CacheReported {
			t.Fatalf("ContextState = used:%d promptIn:%d cached:%d reported:%v, want 105/100/80/true",
				st.Used, st.PromptIn, st.Cached, st.CacheReported)
		}
	})

	// Scenario 2: Two-step main turn WITH metered council call.
	// Main steps: (100,0,10) + (100,80,5); Council call: (100,60,5).
	// turn.finished.usage includes council -> In=300, Cached=140, Out=20.
	// turn.finished.held stays strictly main's last request -> In=100, Cached=80, Out=5.
	t.Run("two_call_main_turn_with_metered_council", func(t *testing.T) {
		store, err := jsonl.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		client := openai.New(baseURL, "")
		var appRef *App
		mc := &meteredShimCouncil{
			provider: func() port.LLMProvider { return appRef.MeterProvider(client) },
			model:    "Gemini 3.8 Flash (High)",
		}
		a := closeAfter(t, New(store, client, builtin.Default(), bus.New(), nil, Config{
			Permission: "allow",
			Model:      session.ModelRef{Model: "Gemini 3.8 Flash (High)"},
			Council:    mc,
		}))
		appRef = a

		ctx := context.Background()
		sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Submit(ctx, command.SubmitPrompt{
			SessionID: sid,
			Parts:     []session.Part{{Kind: session.PartText, Text: "USAGE_TOOL_COUNCIL_TWO_CALL"}},
		}); err != nil {
			t.Fatal(err)
		}
		evs := waitForTerminal(t, a, sid)
		var fin event.TurnFinishedData
		found := false
		for _, e := range evs {
			if e.Type == event.TypeTurnFinished && json.Unmarshal(e.Data, &fin) == nil {
				found = true
			}
		}
		if !found {
			t.Fatalf("no turn.finished recorded; events=%d", len(evs))
		}
		if mc.calls != 1 || mc.err != nil {
			t.Fatalf("council calls=%d err=%v", mc.calls, mc.err)
		}
		if fin.Usage.In != 300 || fin.Usage.Cached != 140 || fin.Usage.Out != 20 || !fin.Usage.CacheReported {
			t.Fatalf("turn.finished.usage (incl. council) = %+v, want In=300 Cached=140 Out=20 CacheReported=true", fin.Usage)
		}
		if fin.Held == nil || fin.Held.In != 100 || fin.Held.Cached != 80 || fin.Held.Out != 5 || !fin.Held.CacheReported {
			t.Fatalf("turn.finished.held (main last only) = %+v, want In=100 Cached=80 Out=5 CacheReported=true", fin.Held)
		}
		st, err := a.ContextStateOf(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if st.Used != 105 || st.PromptIn != 100 || st.Cached != 80 || !st.CacheReported {
			t.Fatalf("ContextState = used:%d promptIn:%d cached:%d reported:%v, want 105/100/80/true",
				st.Used, st.PromptIn, st.Cached, st.CacheReported)
		}
	})
}

// TestRealAntigravityPluginUsageEndToEnd runs the full App -> Council -> OpenAI -> Lua -> fake-agy.sh
// usage accounting matrix against the real plugins/antigravity plugin when present (or MAGI_ANTIGRAVITY_PLUGIN_DIR).
func TestRealAntigravityPluginUsageEndToEnd(t *testing.T) {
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
	runFakeAgyUsageMatrix(t, string(manifest), string(initLua))
}

// TestPipeShimUsageNormalizationWithCouncilAndHeld always runs in CI (even when plugins/antigravity
// is excluded) and exercises App -> MeterProvider -> Council -> OpenAI -> Lua -> fake-agy.sh with
// per-session cumulative delta normalization and In = new_input + cache_read.
func TestPipeShimUsageNormalizationWithCouncilAndHeld(t *testing.T) {
	manifest := "name = \"antigravity\"\ncapabilities = [\"command\"]\npermissions = [\"net:listen\", \"exec:agy\"]\n"
	initLua := `
local sessions = {}
local function frame(j) return 'data: ' .. j .. '\n\n' end
local function normalizeUsage(u, prev, convId, numTurns)
  if type(u) ~= 'table' then return nil, prev end
  local rawIn = tonumber(u.input_tokens) or 0
  local rawOut = tonumber(u.output_tokens) or 0
  local rawCacheVal = u.cache_read_tokens
  if rawCacheVal == nil then rawCacheVal = u.cache_read_input_tokens end
  local rawCachedNum = tonumber(rawCacheVal)
  local cacheReported = (rawCachedNum ~= nil)
  local rawCached = cacheReported and rawCachedNum or 0
  local curConv = type(convId) == 'string' and convId or ''
  local curTurns = tonumber(numTurns)
  local reset = (prev == nil)
    or (curConv ~= '' and prev.convId ~= '' and curConv ~= prev.convId)
    or (curTurns ~= nil and prev.numTurns ~= nil and curTurns < prev.numTurns)
    or (rawIn < prev.input) or (rawOut < prev.output)
    or (cacheReported and prev.cacheSeen and rawCached < prev.cached)
  local dIn = reset and rawIn or (rawIn - prev.input)
  local dOut = reset and rawOut or (rawOut - prev.output)
  local dCached = cacheReported and (reset and rawCached or (rawCached - prev.cached)) or 0
  local nextBase = {
    input = rawIn, output = rawOut,
    cached = cacheReported and rawCached or (reset and 0 or prev.cached),
    cacheSeen = cacheReported or (not reset and prev.cacheSeen),
    convId = curConv ~= '' and curConv or (not reset and prev and prev.convId or ''),
    numTurns = curTurns or (not reset and prev and prev.numTurns or nil),
  }
  return { prompt = dIn + dCached, completion = dOut, cached = dCached, cacheReported = cacheReported }, nextBase
end
local function sessionKey(req)
  local msgs = req.messages or {}
  for i = 1, #msgs do
    if msgs[i].role == 'user' and type(msgs[i].content) == 'string' and msgs[i].content:sub(1, 17) ~= '# Runtime context' then
      return msgs[i].content:sub(1, 64)
    end
  end
  return magi.nonce()
end
local function handle(req)
  if req.method ~= 'POST' or not req.path:find('/chat/completions', 1, true) then
    return { status = 404, body = '{}' }
  end
  local parsed = magi.json_decode(req.body) or {}
  local k = sessionKey(parsed)
  local sx = sessions[k]
  if not sx or not sx.pipe.alive() then
    sx = { pipe = magi.pipe('agy', {'--input-format','stream-json','--output-format','stream-json'}, { neutral_dir = true }), cumUsage = nil }
    sessions[k] = sx
  end
  local ok = sx.pipe.write(magi.json_encode({ event = 'user', message = { role = 'user', content = req.body } }))
  if not ok then return { status = 502, body = '{"error":{"message":"write failed"}}' } end
  local done, buf = false, ''
  local body = function()
    if done then return nil end
    local line = sx.pipe.read({ timeout = '20ms' })
    if line == nil then
      if not sx.pipe.alive() then done = true; return 'data: [DONE]\n\n' end
      return ''
    end
    local ev = magi.json_decode(line)
    if type(ev) ~= 'table' then return '' end
    if ev.event == 'step_update' and type(ev.step_update) == 'table' and ev.step_update.step_type == 'agent_response' then
      buf = buf .. (ev.step_update.text_delta or '')
      return ''
    elseif ev.event == 'result' and type(ev.result) == 'table' then
      done = true
      local u, nextBase = normalizeUsage(ev.result.usage, sx.cumUsage, ev.result.conversation_id or ev.conversation_id, ev.result.num_turns)
      sx.cumUsage = nextBase
      local out = {}
      local calls = {}
      local prose = {}
      for ln in (buf .. '\n'):gmatch('(.-)\n') do
        local rest = ln:match('^%s*TOOL_CALL%s+(.+)$')
        if rest then
          local obj = magi.json_decode(rest)
          if type(obj) == 'table' and obj.name then calls[#calls + 1] = obj end
        elseif ln ~= '' then
          prose[#prose + 1] = ln
        end
      end
      if #prose > 0 then
        out[#out + 1] = frame(magi.json_encode({ object = 'chat.completion.chunk', choices = {{ index = 0, delta = { role = 'assistant', content = table.concat(prose, '\n') }, finish_reason = nil }} }))
      end
      for i = 1, #calls do
        out[#out + 1] = frame(magi.json_encode({ object = 'chat.completion.chunk', choices = {{ index = 0, delta = { tool_calls = {{ index = i - 1, id = 'call_agy_' .. magi.nonce(), type = 'function', ['function'] = { name = calls[i].name, arguments = magi.json_encode(calls[i].arguments or {}) } }} }, finish_reason = nil }} }))
      end
      out[#out + 1] = frame('{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"' .. (#calls > 0 and 'tool_calls' or 'stop') .. '"}]}')
      if u then
        local usage = { prompt_tokens = u.prompt, completion_tokens = u.completion }
        if u.cacheReported then usage.prompt_tokens_details = { cached_tokens = u.cached } end
        out[#out + 1] = frame(magi.json_encode({ object = 'chat.completion.chunk', choices = {}, usage = usage }))
      end
      out[#out + 1] = 'data: [DONE]\n\n'
      return table.concat(out)
    end
    return ''
  end
  return { status = 200, headers = { ['Content-Type'] = 'text/event-stream' }, body = body }
end
local srv = magi.serve({ port = 0, handler = handle })
magi.log('[antigravity] shim on 127.0.0.1:' .. tostring(srv.port))
`
	runFakeAgyUsageMatrix(t, manifest, initLua)
}
