// Package openai implements port.LLMProvider against any OpenAI-compatible
// Chat Completions endpoint. Swapping the base URL covers Ollama (local, D3),
// vLLM, LiteLLM, OpenRouter, and OpenAI itself.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/httpx"
	"github.com/sayaya1090/magi/internal/jsonx"
	"github.com/sayaya1090/magi/internal/port"
)

// Client is an OpenAI-compatible LLM provider.
type Client struct {
	baseURL            string
	dynBase            atomic.Pointer[baseOverride] // runtime override (plugin magi.set_base_url); nil = use baseURL
	baseSeq            atomic.Uint64                // monotonic ownership-token source for dynBase
	apiKey             string
	http               *http.Client
	prefixMu           sync.Mutex
	prefixCancel       context.CancelFunc
	prefixRunning      bool
	prefixPreempt      bool
	prefixAuto         bool
	prefixDetectedBase string
	prefixDetected     bool
	prefixShimEndpoint string
	foreground         int
	llamaPrefill       bool        // explicitly enabled native zero-generation API
	cache              bool        // attach cache_control breakpoints (Anthropic via LiteLLM)
	cacheOff           atomic.Bool // set after a backend rejects the cache shape (sticky fallback)

	reasoningEffort string                  // OpenAI-compat reasoning_effort (e.g. "none" to disable thinking); "" = omit
	maxTokens       int                     // per-request output cap ([limits] max_output_tokens); 0 = provider default
	window          func(model string) int  // a model's context window, so the cap is held under it
	vision          func(model string) bool // whether a model reads pictures; nil = the static catalogue
	sampling        Sampling                // configured sampling defaults ([sampling]); nil fields = provider default

	headers *httpx.Headers // static (config) + dynamic (plugin) custom headers

	// callIDs remembers the tool-call ids this client has issued, because the problem it solves
	// is a CROSS-STEP one: a backend that numbers its calls per response hands out "call_0"
	// again on the next request, and everything downstream (the elide map, compaction's
	// bookkeeping, the wire layer's first-wins result pairing) keys on the id as if it named one
	// call. The first attempt kept this on the per-response accumulator, where it died with the
	// stream and fixed nothing — its test reused one accumulator, which production never does.
	callMu  sync.Mutex
	callIDs map[string]int
}

// baseOverride is a runtime LLM base-URL override plus the ownership token that installed it.
// The token lets a release (ClearBaseURL) distinguish "still mine" from "a newer Set replaced
// mine with the same URL" — which a value compare cannot, so a hot-reload that re-installs the
// identical gateway URL used to self-clobber the override back to the configured localhost.
type baseOverride struct {
	url string
	tok uint64
}

// BaseURL is where this client's requests go now: the runtime override when a plugin or the
// console installed one, else the configured endpoint. The value base() has always computed for
// the request itself, so a reader and a request can never disagree about it.
func (c *Client) BaseURL() string { return c.base() }

// base returns the effective base URL: a runtime override (set by a plugin via
// magi.set_base_url) if present, else the configured one. Read on every request so a
// plugin can redirect the LLM backend mid-session.
func (c *Client) base() string {
	if o := c.dynBase.Load(); o != nil && o.url != "" {
		return o.url
	}
	return c.baseURL
}

// SetBaseURL overrides the LLM backend base URL at runtime (e.g. a plugin pointing the agent
// at a local proxy/mock or a corporate gateway). An empty string clears the override for reads.
// It returns an ownership token: pass it to ClearBaseURL to release the override only while it
// is still the one in force. Safe to call while the client is in use.
func (c *Client) SetBaseURL(url string) uint64 {
	u := strings.TrimRight(url, "/")
	tok := c.baseSeq.Add(1)
	c.dynBase.Store(&baseOverride{url: u, tok: tok})
	return tok
}

// ClearBaseURL releases the override only if tok still identifies the current one. A later
// SetBaseURL — another redirecting plugin, or a hot-reload's new instance re-installing the
// SAME URL before the old instance is closed — supersedes tok, so the outgoing instance's
// close is a no-op instead of reverting a live gateway redirect back to the configured base.
func (c *Client) ClearBaseURL(tok uint64) {
	for {
		o := c.dynBase.Load()
		if o == nil || o.tok != tok {
			return // superseded by a newer override, or already cleared
		}
		if c.dynBase.CompareAndSwap(o, nil) {
			return
		}
	}
}

// describeStatus maps an HTTP status to a short, actionable cause for users
// behind a gateway like LiteLLM (is it auth, a missing model, or a bad request?).
func describeStatus(status int) string {
	switch status {
	case 400, 422:
		return "bad request — check the model name, parameters, or message format"
	case 401:
		return "unauthorized — check the API key (MAGI_API_KEY)"
	case 403:
		return "forbidden — the gateway denied this key/model (permissions)"
	case 404:
		return "not found — check -model and -base-url (model or endpoint missing)"
	case 408, 504:
		return "upstream timeout — the gateway/model took too long"
	case 429:
		return "rate limited"
	case 502, 503:
		return "gateway unavailable — the backend/model is down or overloaded"
	}
	if status >= 500 {
		return "server error"
	}
	return "request rejected"
}

// diagFor returns the wire role-sequence diagnostic to append to an error, but ONLY for
// 400/422 — a message-shape rejection is where "which role sat at which index" is the whole
// question (e.g. "system message must be at the beginning" despite normalizeSystemPlacement).
// Other statuses (auth, rate-limit, 5xx) are unrelated to message order, so they stay clean.
func diagFor(status int, roleDiag string) string {
	if (status == 400 || status == 422) && roleDiag != "" {
		return " " + roleDiag
	}
	return ""
}

// Option configures a Client.
type Option func(*Client)

// WithHeaders adds static custom headers sent on every request — e.g. an in-house
// gateway's X-CLIENT-API-KEY. Set from config ([llm].headers); values should be
// resolved (env-expanded) by the caller.
func WithHeaders(h map[string]string) Option {
	return func(c *Client) { c.headers.AddStatic(h) }
}

// AddLLMHeaders registers a header provider re-evaluated on EVERY request, so a
// plugin can supply values that change between requests (rotating SSO tokens,
// timestamps). Safe to call while the client is in use (e.g. plugin hot-reload).
func (c *Client) AddLLMHeaders(fn func() map[string]string) { c.headers.AddProvider(fn) }

// applyExtraHeaders overlays static (config) then dynamic (plugin) headers onto a
// request. Called after the protocol/auth headers so a caller can intentionally
// override Authorization (e.g. swap in an SSO token).
func (c *Client) applyExtraHeaders(req *http.Request) { c.headers.Apply(req) }

// WithPromptCache enables cache_control breakpoints on the system prompt and
// tools. Use only when the backend (e.g. an Anthropic model behind LiteLLM)
// honors them; harmless caches are ignored by providers that don't.
func WithPromptCache() Option { return func(c *Client) { c.cache = true } }

// WithWindow tells the client how big a model's context is, so a configured output cap can be held
// UNDER it. Nil, or a function answering 0, leaves the cap exactly as configured.
//
// Injected by the wiring layer for the same reason ProbeContextWindow is: the authoritative window
// (registry, probe, and the [limits] context_tokens override) is resolved in the app, and the app
// must not import an LLM adapter.
func WithWindow(f func(model string) int) Option {
	return func(c *Client) { c.window = f }
}

// WithVision tells the client which models read pictures, so a tool result's images are sent only
// where they can be looked at.
//
// Injected for the same reason WithWindow is, and for one more: the authoritative table is filled
// in while magi runs — a plugin contributes models, and the context-window probe registers what it
// learns. A copy of the static catalogue taken at process start answers for none of that.
func WithVision(f func(model string) bool) Option {
	return func(c *Client) { c.vision = f }
}

// fitMaxTokens holds the configured output cap under what the model can actually accept.
//
// max_output_tokens is a CEILING — "never write more than this" — and it was going out as a
// DEMAND: the number was sent verbatim however little room the conversation had left. Reported
// from a live run: a 393,216-token window, 93,217 tokens of input and a configured cap of
// 300,000, which is 393,217. One token over, and the whole turn died with the backend refusing
// the request; the agent exited non-zero and the task was lost.
//
// So the cap is met with the room that is left. Input is measured from the request about to go
// out — the same body, not an estimate of some earlier state — and headroom keeps a margin,
// because a character-based count is approximate and being under by a few tokens costs the same
// as being over by three hundred thousand.
//
// A per-request cap may narrow the configured cap. With neither set the field is omitted.
func (c *Client) fitMaxTokens(r port.ChatRequest) int {
	cap := c.maxTokens
	if r.MaxOutputTokens > 0 && (cap <= 0 || r.MaxOutputTokens < cap) {
		cap = r.MaxOutputTokens
	}
	if cap <= 0 || c.window == nil {
		return cap
	}
	window := c.window(r.Model)
	if window <= 0 {
		return cap // unknown window: nothing to fit under
	}
	room := window - c.inputTokens(r) - windowMargin
	if room < minOutputTokens {
		// Too little left to write anything worth having. Ask for the floor and let the request
		// fail on its own terms if it must — silently sending a cap of ~0 would produce an empty
		// answer that reads as the model having nothing to say.
		room = minOutputTokens
	}
	if room < cap {
		return room
	}
	return cap
}

// inputTokens is what this request costs the window: its text, plus the pictures that will ride
// with it.
//
// The pictures are counted here because nothing else counts them anywhere. estimateRequestTokens
// walks the parts, and a picture is not in the parts — it is a reference the wire builder reads
// from disk and base64s in, thousands of tokens after this number was taken. Vision arrived after
// the fit did, and the fit went on measuring a request that no longer existed: on a 200,000 window
// with 190,001 tokens of text and three renders riding, it answered 5,903 — the window spent to the
// last token on text and cap, with the pictures still to be added. Whether that request is refused
// then turns on a rate this side cannot see; at the rate a 1024-square picture is charged it lands
// a few hundred tokens over.
//
// The four-picture budget bounds the error and does not remove it: four pictures outweigh
// windowMargin on their own, and the margin is already spent on the slack in the character count.
//
// Charged only where they can actually ride: a model that cannot see is not sent the blocks, so
// charging it for them would cut its output cap for pictures it never receives.
func (c *Client) inputTokens(r port.ChatRequest) int {
	n := estimateRequestTokens(r)
	if c.seesImages(r.Model) {
		n += ridingTokens(r.Messages)
	}
	return n
}

const (
	// windowMargin is the slack left between what we count and what the backend counts. Our count
	// is characters/4 over the parts we can see; the backend tokenizes for real and adds its own
	// framing. Measured overshoot on this codebase's own requests sits in the low thousands.
	windowMargin = 4096
	// minOutputTokens is the smallest cap worth sending: below this the reply cannot carry a tool
	// call and its arguments, so the turn cannot act even if the request is accepted.
	minOutputTokens = 1024
)

// estimateRequestTokens counts the request as characters/4 — the same approximation the compaction
// trigger uses, so the two cannot disagree about how full a context is.
func estimateRequestTokens(r port.ChatRequest) int {
	chars := len(r.System)
	for _, m := range r.Messages {
		for _, p := range m.Parts {
			chars += len(p.Text)
			if p.ToolCall != nil {
				chars += len(p.ToolCall.Name) + len(p.ToolCall.Args)
			}
			if p.ToolResult != nil {
				chars += len(p.ToolResult.Content)
			}
		}
	}
	for _, t := range r.Tools {
		chars += len(t.Name) + len(t.Description) + len(t.Schema)
	}
	return chars / 4
}

// WithMaxTokens caps output tokens per response ([limits] max_output_tokens). 0 = provider default.
func WithMaxTokens(n int) Option {
	return func(c *Client) {
		if n > 0 {
			c.maxTokens = n
		}
	}
}

// WithSampling sets the sampling defaults sent with every request ([sampling] in config.toml).
// Only the non-nil fields are applied, so a caller can set the temperature without also
// declaring a top_p. A per-request pin in port.ChatRequest.Params still wins.
func WithSampling(s Sampling) Option {
	return func(c *Client) {
		if s.Temperature != nil {
			c.sampling.Temperature = s.Temperature
		}
		if s.TopP != nil {
			c.sampling.TopP = s.TopP
		}
		if s.TopK != nil {
			c.sampling.TopK = s.TopK
		}
		// Not part of Sampling on the wire — it is its own top-level field — but it arrives from
		// the same [sampling] table, so it arrives through the same option. Env still outranks it:
		// New() reads MAGI_REASONING_EFFORT first and the loop below applies options after, so the
		// empty-string guard is what keeps a config value from erasing an explicit env one.
		if s.ReasoningEffort != "" {
			c.reasoningEffort = s.ReasoningEffort
		}
	}
}

// WithResponseHeaderTimeout bounds how long to wait for the response headers
// after sending a request. Headers arrive before any token, so this catches a
// gateway/model that never starts responding WITHOUT cutting a slow token stream
// (use behind a gateway that may hang). d<=0 leaves it unbounded.
func WithResponseHeaderTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d <= 0 {
			return
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = d
		c.http = &http.Client{Timeout: 0, Transport: tr} // 0: don't cap the stream body
	}
}

// New returns a Client for the given base URL (e.g. "http://localhost:11434/v1").
// apiKey may be empty for local backends like Ollama.
func New(baseURL, apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 0}, // streaming: no overall timeout
		headers: httpx.NewHeaders(nil),
	}
	for _, o := range opts {
		o(c)
	}
	// Env LAST so it outranks config: a bench arm varying only the sampling should not need a
	// second config file. An unparseable value is ignored (and named on stderr, since a silently
	// dropped sampling override would make an A/B look like a null result).
	envSampling(&c.sampling)
	// Read here rather than in the literal above, where an option applied afterwards overwrote it
	// — which made [sampling] reasoning_effort outrank MAGI_REASONING_EFFORT, the opposite of the
	// rule every other setting here follows.
	if v := strings.TrimSpace(os.Getenv("MAGI_REASONING_EFFORT")); v != "" {
		c.reasoningEffort = v
	}
	return c
}

// envSampling applies the MAGI_TEMPERATURE / MAGI_TOP_P / MAGI_TOP_K overrides in place.
func envSampling(s *Sampling) {
	readFloat := func(name string) *float64 {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			return nil
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f < 0 {
			fmt.Fprintf(os.Stderr, "magi: ignoring %s=%q (want a number >= 0)\n", name, raw)
			return nil
		}
		return &f
	}
	if v := readFloat("MAGI_TEMPERATURE"); v != nil {
		s.Temperature = v
	}
	if v := readFloat("MAGI_TOP_P"); v != nil {
		s.TopP = v
	}
	if raw := strings.TrimSpace(os.Getenv("MAGI_TOP_K")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "magi: ignoring MAGI_TOP_K=%q (want a whole number >= 0)\n", raw)
		} else {
			s.TopK = &n
		}
	}
}

// StreamChat sends a streaming chat completion request and returns a channel of
// normalized provider events. A connection-level failure (e.g. bad base URL) is
// returned immediately (F-LLM-ERROR llm-err-3); server/stream errors surface as
// ProviderError events on the channel (llm-err-1, llm-err-2).
func (c *Client) StreamChat(ctx context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	if !c.llamaPrefill {
		return c.streamChat(ctx, r)
	}
	c.prefixMu.Lock()
	c.foreground++
	if c.prefixCancel != nil && c.prefixPreempt {
		c.prefixCancel()
	}
	c.prefixMu.Unlock()
	end := func() { c.prefixMu.Lock(); c.foreground--; c.prefixMu.Unlock() }
	in, err := c.streamChat(ctx, r)
	if err != nil {
		end()
		return nil, err
	}
	out := make(chan port.ProviderEvent)
	go func() {
		defer close(out)
		defer end()
		for ev := range in {
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func (c *Client) streamChat(ctx context.Context, r port.ChatRequest) (<-chan port.ProviderEvent, error) {
	useCache := c.cache && !c.cacheOff.Load()
	// A cancelable child ctx bounds the request body: consume() can unblock a read
	// that is stranded waiting for a trailing `[DONE]` the backend never sends
	// (see the epilogue backstop in consume).
	streamCtx, cancel := context.WithCancel(ctx)
	var resp *http.Response
	var lastStatus int
	var lastBody string
	var lastErr error
	var lastHint time.Duration // the server's Retry-After on the last refusal, uncapped
	var lastReqID string       // the server's request id on the last refusal
	triedNoTools := false
	var lastRoleDiag string // role sequence of the most recent request, for 400/422 diagnostics
	for {
		br := buildRequest(r, true, useCache, c.reasoningEffort, c.fitMaxTokens(r), c.sampling, c.seesImages)
		lastRoleDiag = wireRoleDiag(br.Messages)
		body, merr := json.Marshal(br)
		if merr != nil {
			cancel()
			return nil, merr
		}
		resp, lastStatus, lastBody, lastHint, lastReqID, lastErr = c.send(streamCtx, body)
		// Auto-fallback: a cached request rejected as a bad request (400/422) likely
		// means the backend doesn't accept the cache_control content shape. Retry
		// once without caching and remember it for the rest of the session, so
		// caching can stay default-on without breaking non-supporting backends.
		if resp != nil && useCache && (resp.StatusCode == 400 || resp.StatusCode == 422) {
			resp.Body.Close()
			c.cacheOff.Store(true)
			useCache = false
			continue
		}
		// Harmony tool-call misparse recovery: some backends (notably Ollama's
		// gpt-oss harmony parser) return 500 "error parsing tool call: raw=<prose>"
		// when the model emits its FINAL ANSWER as prose but the server insists on
		// parsing it as a tool call. The request is unchanged between HTTP retries,
		// so send() exhausts its budget and we would hard-abort — discarding an answer
		// the model actually produced (it sits inside the error body). Retry once with
		// the tools array stripped: with no tools advertised the server skips tool-call
		// parsing and returns the same prose as normal content. One-shot (triedNoTools)
		// and scoped to this exact signature, so a genuine 5xx outage still surfaces.
		if resp == nil && lastStatus >= 500 && !triedNoTools && len(r.Tools) > 0 &&
			strings.Contains(lastBody, "parsing tool call") {
			triedNoTools = true
			r.Tools = nil
			continue
		}
		break
	}
	if resp == nil {
		cancel()
		if lastErr != nil {
			return nil, lastErr // connection-level / context failure
		}
		if lastStatus != 0 {
			// A wait the server named outlives these short retries; it rides the error so the loop
			// can honor it (internal/app transient.go reads "retry after Ns").
			cause := fmt.Errorf("llm: %s (status %d): %s%s", describeStatus(lastStatus), lastStatus, lastBody, diagFor(lastStatus, lastRoleDiag))
			if lastHint > 0 {
				secs := int((lastHint + time.Second - 1) / time.Second)
				cause = fmt.Errorf("llm: %s (status %d, retry after %ds): %s%s", describeStatus(lastStatus), lastStatus, secs, lastBody, diagFor(lastStatus, lastRoleDiag))
			}
			return nil, &port.BackendError{Kind: kindForStatus(lastStatus, lastBody), Status: lastStatus,
				RetryAfter: lastHint, RequestID: lastReqID, Cause: cause}
		}
		return nil, fmt.Errorf("llm: request failed")
	}

	known := make(map[string]bool, len(r.Tools))
	for _, t := range r.Tools {
		known[t.Name] = true
	}

	ch := make(chan port.ProviderEvent)
	go func() {
		defer cancel()
		defer close(ch)
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
			emit(streamCtx, ch, port.ProviderEvent{
				Type: port.ProviderError,
				Err: &port.BackendError{Kind: kindForStatus(resp.StatusCode, string(msg)), Status: resp.StatusCode,
					RetryAfter: parseRetryAfterRaw(resp.Header.Get("Retry-After")), RequestID: requestIDOf(resp.Header),
					Cause: fmt.Errorf("llm: %s (status %d): %s%s", describeStatus(resp.StatusCode), resp.StatusCode, strings.TrimSpace(string(msg)), diagFor(resp.StatusCode, lastRoleDiag))},
			})
			return
		}
		c.consume(streamCtx, cancel, resp.Body, ch, known)
	}()
	return ch, nil
}

// ListModels fetches the backend's model catalog (GET /models). Useful behind a
// gateway like LiteLLM where the available models change and users shouldn't have
// to memorize IDs.
func (c *Client) ListModels(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/models", nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	c.applyExtraHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024))
		return nil, fmt.Errorf("llm: %s (status %d): %s", describeStatus(resp.StatusCode), resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// send issues the request ONCE. A transient refusal (connection error, 429, 5xx) is not retried
// here: the status, body, server-named wait and request ID go back so the harness
// (internal/app transient.go), the one layer that retries, decides within its budget and behind the
// shared cooldown gate. Retrying here too multiplied the harness's ladder (3 x 7 requests a step)
// and let requests past the gate. It returns the live response when the status is non-retryable.
func (c *Client) send(ctx context.Context, body []byte) (resp *http.Response, lastStatus int, lastBody string, retryHint time.Duration, reqID string, err error) {
	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/chat/completions", bytes.NewReader(body))
	if rerr != nil {
		return nil, 0, "", 0, "", rerr
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	c.applyExtraHeaders(req)
	resp, err = c.http.Do(req)
	if err == nil && !retryableStatus(resp.StatusCode) {
		return resp, resp.StatusCode, "", 0, "", nil // success or non-retryable status
	}
	if resp != nil {
		lastStatus = resp.StatusCode
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024))
		lastBody = strings.TrimSpace(string(b))
		retryHint = parseRetryAfterRaw(resp.Header.Get("Retry-After"))
		reqID = requestIDOf(resp.Header)
		resp.Body.Close()
		resp = nil
	}
	return nil, lastStatus, lastBody, retryHint, reqID, err
}

// errStreamComplete is a sentinel that stops sseEvents once the response is
// semantically complete (finish_reason + trailing usage), so termination no
// longer depends on a `[DONE]` sentinel. It is not surfaced to the caller.
var errStreamComplete = errors.New("stream complete")

// streamEpilogueGrace bounds how long consume waits, AFTER finish_reason, for a
// trailing usage/`[DONE]` frame before forcing the blocked body read to unwind.
// It caps only the post-finish epilogue — never live token generation. (var, not
// const, so tests can shrink it.)
var streamEpilogueGrace = 8 * time.Second

// streamDiag enables opt-in stderr diagnostics (MAGI_STREAM_DIAG) that record when
// a stream is closed after finish without a `[DONE]`/usage terminator — the signal
// that a backend held the connection open past a complete response.
var streamDiag = os.Getenv("MAGI_STREAM_DIAG") != ""

// consume parses the SSE stream and emits normalized events. known is the set of
// offered tool names, used by the text fallback to recognize tool calls emitted
// as plain content (F-LLM-TOOLS-FALLBACK).
//
// Termination is driven by finish_reason, not by `[DONE]`: some OpenAI-compatible
// backends (observed with Ollama cloud gateways) delay or omit `[DONE]` while
// holding the HTTP connection open, which would otherwise strand the reader on
// resp.Body until the run's wall-clock ctx — a multi-minute silent hang after the
// answer was already fully received. Once finish_reason (and the trailing usage
// chunk) arrive, consume stops; a bounded epilogue (cancel) backstops the rare
// backend that sends neither usage nor `[DONE]`.
func (c *Client) consume(ctx context.Context, cancel context.CancelFunc, body io.Reader, ch chan<- port.ProviderEvent, known map[string]bool) {
	acc := newToolAccumulator(c.uniqueCallID)
	var fullText strings.Builder
	nativeCalls := false
	var (
		sawFinish bool
		sawUsage  bool
		epilogue  *time.Timer
		finishAt  time.Time
	)

	sawFrame := false
	var apiErr error
	sawDone, err := sseEvents(body, func(data []byte) error {
		sawFrame = true
		var chunk streamChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			// Skip malformed lines; stream continues (F-LLM-SSE sse-4).
			return nil
		}
		if chunk.Error != nil {
			message := strings.TrimSpace(chunk.Error.Message)
			if message == "" {
				message = "backend reported an error"
			}
			errType := chunk.Error.Type + " " + strings.Trim(string(chunk.Error.Code), `"`)
			kind := kindForType(errType)
			if kind == "" && strings.Contains(strings.ToLower(errType), "delivery_uncertain") {
				kind = port.KindUnknown
			}
			apiErr = &port.BackendError{
				Kind:       kind,
				RetryAfter: time.Duration(chunk.Error.RetryAfter * float64(time.Second)),
				RequestID:  clipID(chunk.Error.RequestID),
				Cause:      fmt.Errorf("provider stream: %s", message),
			}
			return apiErr
		}
		if chunk.Usage != nil {
			sawUsage = true
			cached, reported := chunk.Usage.Cached()
			emit(ctx, ch, port.ProviderEvent{
				Type: port.ProviderUsage,
				Usage: &event.Usage{In: chunk.Usage.In(), Out: chunk.Usage.Out(),
					Cached: cached, CacheReported: reported},
			})
		}
		for _, choice := range chunk.Choices {
			if rt := choice.Delta.reasoningText(); rt != "" {
				emit(ctx, ch, port.ProviderEvent{Type: port.ProviderReasoning, Text: rt})
			}
			if choice.Delta.Content != "" {
				fullText.WriteString(choice.Delta.Content)
				emit(ctx, ch, port.ProviderEvent{Type: port.ProviderText, Text: choice.Delta.Content})
			}
			acc.add(choice.Delta.ToolCalls)
			if choice.FinishReason != nil {
				calls := acc.finish()
				if len(calls) > 0 {
					nativeCalls = true
				}
				for _, tc := range calls {
					emit(ctx, ch, port.ProviderEvent{Type: port.ProviderToolCall, ToolCall: tc})
				}
				// Fallback: no native tool_calls, but the text may itself be a
				// tool call (e.g. qwen2.5-coder via Ollama).
				malformed := false
				malformedName := ""
				if !nativeCalls && len(known) > 0 {
					tc, ok := parseFallbackToolCall(fullText.String(), known)
					if !ok {
						tc, ok = parseXMLToolCall(fullText.String(), known)
					}
					if ok {
						tc.CallID = fmt.Sprintf("call_fb_%d", time.Now().UnixNano())
						emit(ctx, ch, port.ProviderEvent{Type: port.ProviderToolCall, ToolCall: tc, FromText: true})
					} else if looksLikeToolCall(fullText.String()) {
						// Shaped like a call, unreadable as one (no tool name, or a name that is not a
						// tool). Not text — the loop asks the model to say it again properly
						// (F-LLM-FALLBACK R3), and is told which of the two it was.
						malformed = true
						malformedName = fallbackCallName(fullText.String())
					}
				}
				emit(ctx, ch, port.ProviderEvent{Type: port.ProviderFinish, FinishReason: *choice.FinishReason, MalformedCall: malformed, MalformedName: malformedName})
				sawFinish = true
				finishAt = time.Now()
			}
		}
		// The turn is complete once finish_reason and the trailing usage chunk have
		// both arrived. Stop here instead of waiting for `[DONE]`. Note the invariant:
		// both the fast stop and the epilogue backstop below are keyed on finish_reason,
		// so a backend that withholds finish_reason entirely still relies on `[DONE]`/EOF
		// (or the run ctx) — strictly no worse than the prior behavior.
		if sawFinish && sawUsage {
			return errStreamComplete
		}
		if sawFinish && epilogue == nil {
			// finish_reason arrived but no usage yet. Wait a bounded grace for the
			// metering chunk, then cancel the request ctx to unwind the blocked read.
			epilogue = time.AfterFunc(streamEpilogueGrace, cancel)
		}
		return nil
	})
	if epilogue != nil {
		epilogue.Stop()
	}
	switch {
	case apiErr != nil:
		// A backend error envelope is a failure even if some text or a finish
		// frame preceded it. Do not silently turn it into an empty answer.
		emit(ctx, ch, port.ProviderEvent{Type: port.ProviderError, Err: apiErr})
	case err == nil && sawFrame && !sawDone && !sawFinish:
		// The stream simply stopped. Nothing declared an end — no finish_reason, no `[DONE]` —
		// so what arrived is a fragment of an answer, and it used to be handed on as if it were
		// the whole thing: no error, no finish, no usage, just a shorter reply. A cut at a clean
		// line boundary reaches EOF with no read error, which is why it looked like a normal end.
		// Measured against this backend before relying on the signal: `stop`, `length` and
		// `tool_calls` responses all carry finish_reason and all are followed by `[DONE]`, so an
		// end with neither is not a shape it produces.
		//
		// sawFrame keeps this to the case the silence actually harms. A body with no frames at
		// all delivers no fragment that could be mistaken for a whole answer, and an empty turn
		// is deliberately a clean no-op (TestEmptyStreamGraceful) — that contract stands.
		emit(ctx, ch, port.ProviderEvent{Type: port.ProviderError,
			Err: fmt.Errorf("%w: no finish_reason and no [DONE] arrived, "+
				"so the reply above is cut off rather than complete", port.ErrStreamCut)})
	case err == nil || errors.Is(err, errStreamComplete):
		// Clean end: `[DONE]`, EOF after finish, or our finish-driven stop.
	case sawFinish:
		// The read unwound only after the turn was already complete (epilogue cancel
		// or a post-finish transport error). The response is whole; the only thing
		// lost is a trailing metering frame — not an error worth failing the loop.
		if streamDiag {
			fmt.Fprintf(os.Stderr, "magi: stream closed %s after finish without [DONE] (%v)\n",
				time.Since(finishAt).Round(time.Millisecond), err)
		}
	default:
		// Mid-stream read error before any finish: emit it; partial parts already
		// emitted upstream are preserved (F-LLM-ERROR llm-err-2).
		emit(ctx, ch, port.ProviderEvent{Type: port.ProviderError, Err: err})
	}
}

// retryableStatus reports whether an HTTP status warrants a retry.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout:      // 504
		return true
	}
	return false
}

// parseRetryAfterRaw reads a Retry-After header in either form RFC 9110 allows — delta-seconds or
// an HTTP-date — uncapped. 0 when absent, invalid, or already past.
func parseRetryAfterRaw(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		if d := time.Until(at); d > 0 {
			return d
		}
	}
	return 0
}

// structuredErrorKind reads only explicit JSON error.type/error.code fields so free-form
// prose in a 5xx response body cannot be misclassified as a permanent auth refusal.
func structuredErrorKind(body string) (port.BackendErrorKind, bool) {
	var env struct {
		Error *struct {
			Type string          `json:"type"`
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &env) != nil || env.Error == nil {
		return "", false
	}
	combined := env.Error.Type + " " + strings.Trim(string(env.Error.Code), `"`)
	if strings.Contains(strings.ToLower(combined), "delivery_uncertain") {
		return port.KindUnknown, true
	}
	k := kindForType(combined)
	return k, k != ""
}

// kindForStatus reads an HTTP refusal into the common kinds. 429 is two things — a rate window
// that clears in seconds, an exhausted quota that does not — and only the body tells them apart.
func kindForStatus(status int, body string) port.BackendErrorKind {
	if k, ok := structuredErrorKind(body); ok && (k == port.KindQuota || k == port.KindContextOverflow || k == port.KindAuth || k == port.KindUnknown) {
		return k
	}
	if k := kindForType(body); k == port.KindQuota || k == port.KindContextOverflow {
		return k
	}
	switch {
	case status == 429:
		return port.KindRateLimit
	case status == 401:
		return port.KindAuth
	case status == 403:
		return port.KindPermission
	case status == 413:
		return port.KindContextOverflow
	case status == 408:
		return port.KindTimeout
	case status >= 500:
		return port.KindOverloaded
	case status >= 400:
		return port.KindInvalidRequest
	}
	return ""
}

// kindForType reads a backend's own error type/code (OpenAI's error.type/code, Anthropic's
// error.type) into the common kinds. "" when it names none — the harness then reads the words.
func kindForType(t string) port.BackendErrorKind {
	t = strings.ToLower(t)
	switch {
	case strings.Contains(t, "quota") || strings.Contains(t, "billing"):
		return port.KindQuota
	case strings.Contains(t, "context_length") || strings.Contains(t, "context_window"):
		return port.KindContextOverflow
	case strings.Contains(t, "rate_limit"):
		return port.KindRateLimit
	case strings.Contains(t, "overloaded"):
		return port.KindOverloaded
	case strings.Contains(t, "authentication") || strings.Contains(t, "invalid_api_key") || strings.Contains(t, "auth_required") || strings.Contains(t, "unauthenticated"):
		return port.KindAuth
	case strings.Contains(t, "permission"):
		return port.KindPermission
	case strings.Contains(t, "timeout"):
		return port.KindTimeout
	case strings.Contains(t, "invalid_request"):
		return port.KindInvalidRequest
	}
	return ""
}

// requestIDOf is the backend's request id, the one thing a support ticket needs. Never content.
func requestIDOf(h http.Header) string {
	for _, k := range []string{"X-Request-Id", "Request-Id", "Anthropic-Request-Id", "X-Amzn-Requestid"} {
		if v := h.Get(k); v != "" {
			return clipID(v)
		}
	}
	return ""
}

func clipID(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 128 {
		v = v[:128]
	}
	return v
}

// emit sends ev unless ctx is cancelled (avoids blocking on a dropped consumer).
func emit(ctx context.Context, ch chan<- port.ProviderEvent, ev port.ProviderEvent) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}

// firstJSONValue returns the first complete JSON value in b, dropping any trailing
// data. Some OpenAI-compatible backends (e.g. minimax via LiteLLM) repeat the full
// arguments across deltas, yielding "{…}{…}" once concatenated — taking the first
// value recovers clean arguments instead of an "after top-level value" parse error.
func firstJSONValue(b []byte) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(b))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return b // not decodable as a single value; leave as-is
	}
	return raw
}

// toolAccumulator assembles streamed tool_calls (whose arguments may arrive in
// fragments across chunks) into complete ToolCalls, keyed by index.
type toolAccumulator struct {
	order []int
	calls map[int]*session.ToolCall
	// unique issues an id nothing else has been given — client-scoped, because ids repeat across
	// STEPS, not within one reply.
	unique func(string) string
}

func newToolAccumulator(unique func(string) string) *toolAccumulator {
	if unique == nil {
		unique = func(id string) string { return id } // a bare accumulator issues ids as they arrive
	}
	return &toolAccumulator{calls: make(map[int]*session.ToolCall), unique: unique}
}

// uniqueCallID hands back an id nothing else has been given by this client. Suffixed only on a
// REPEAT, so the common case still carries the provider's own id verbatim. Bounded: past the cap
// the table is cleared and said out loud — a session that has made a hundred thousand tool calls
// is far past any context this could still be protecting, and silently letting it grow is the
// worse of the two failures.
func (c *Client) uniqueCallID(id string) string {
	if id == "" {
		return id
	}
	c.callMu.Lock()
	defer c.callMu.Unlock()
	if c.callIDs == nil {
		c.callIDs = map[string]int{}
	}
	if len(c.callIDs) > 100000 {
		fmt.Fprintln(os.Stderr, "magi: the tool-call id table passed its bound and was cleared")
		c.callIDs = map[string]int{}
	}
	out := id
	if n := c.callIDs[id]; n > 0 {
		out = fmt.Sprintf("%s_%d", id, n)
	}
	c.callIDs[id]++
	return out
}

func (a *toolAccumulator) add(tcs []wireToolCall) {
	for _, tc := range tcs {
		cur, ok := a.calls[tc.Index]
		if !ok {
			cur = &session.ToolCall{}
			a.calls[tc.Index] = cur
			a.order = append(a.order, tc.Index)
		}
		if tc.ID != "" {
			cur.CallID = tc.ID
		}
		if tc.Function.Name != "" {
			cur.Name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			cur.Args = append(cur.Args, tc.Function.Arguments...)
		}
	}
}

// finish returns the accumulated tool calls in arrival order, normalizing empty
// argument payloads to "{}".
func (a *toolAccumulator) finish() []*session.ToolCall {
	var out []*session.ToolCall
	for _, idx := range a.order {
		tc := a.calls[idx]
		if len(tc.Args) == 0 {
			tc.Args = json.RawMessage("{}")
		} else {
			tc.Args = emptyArgsToObject(repairArgs(firstJSONValue(tc.Args)))
		}
		if tc.CallID == "" {
			tc.CallID = fmt.Sprintf("call_%d_%d", idx, time.Now().UnixNano())
		}
		// Unique across the client, not just this reply: ids repeat across STEPS (see
		// Client.uniqueCallID for what breaks downstream when two calls share one).
		tc.CallID = a.unique(tc.CallID)
		out = append(out, tc)
	}
	// Prevent double emission if finish_reason appears more than once.
	a.order = nil
	a.calls = make(map[int]*session.ToolCall)
	return out
}

// emptyArgsToObject folds the ways a model spells "this call takes no arguments" into the one
// spelling every tool can read.
//
// This function's own doc comment above already claimed the job — "normalizing empty argument
// payloads to {}" — but it only knew one spelling: a zero-length payload. A model that emits an
// empty COLLECTION instead reached the tools as `[]`, and the 26 builtins each unmarshal into a
// struct, so the call died with a Go type error the model cannot act on:
//
//	websearch []  ->  invalid arguments: json: cannot unmarshal array into Go value of type
//	                  builtin.webSearchArgs
//
// Measured on a live run (2026-09-04): the model asked for a web search, got that line back, and
// the search never happened. From the tool's answer alone there is no way to tell a malformed
// payload from a genuinely wrong argument — the same reason repairArgs below prints when it gives
// up.
//
// Only the EMPTY forms fold. A non-empty array is a real mistake and must still be refused, so the
// tool can name the argument it wanted instead of being handed a silently emptied call.
func emptyArgsToObject(raw json.RawMessage) json.RawMessage {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]":
		return json.RawMessage("{}")
	}
	return raw
}

// repairArgs makes a tool call's argument payload parseable when the model left a defect JSON
// forbids — most often a RAW newline or tab inside a string, which is what a multi-line `content`
// or `command` argument turns into when the model does not escape it. Every tool then fails to
// unmarshal its own arguments and the call is lost, so the repair belongs HERE, at the one place a
// call is finalized, rather than in each of the forty tools that would otherwise need it. Args that
// already parse are returned untouched, and an irreparable payload is left exactly as it came so
// the tool still reports the real error.
func repairArgs(raw json.RawMessage) json.RawMessage {
	var probe any
	if json.Unmarshal(raw, &probe) == nil {
		return raw
	}
	for _, c := range jsonx.RepairCandidates(string(raw)) {
		if json.Unmarshal([]byte(c), &probe) == nil {
			return json.RawMessage(c)
		}
	}
	// Irreparable: the tool below will reject its own arguments and the call is lost, so say so
	// here — from the tool's error alone it is impossible to tell a malformed payload from a
	// genuinely wrong argument.
	fmt.Fprintf(os.Stderr, "magi: tool arguments are not valid JSON and could not be repaired (%d bytes): %s\n",
		len(raw), jsonx.Report(string(raw)))
	return raw
}
