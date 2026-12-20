package app

import (
	"bytes"
	"context"
	"fmt"
	"github.com/sayaya1090/magi/internal/core/event"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/envflag"
	"github.com/sayaya1090/magi/internal/port"
)

// Degenerate-repetition backstop bounds: the guard aborts a stream whose recent tail is a short unit
// repeated back-to-back — the "the the the…" / one-sentence-forever loop weak models fall into — far
// sooner than the raw byte cap (which only fires after ~800KB). A unit up to repMaxUnit bytes repeated
// at least repMinReps times AND covering at least repMinBlock bytes of the tail is a loop; a pure-
// whitespace unit (blank lines) is ignored. The tail is capped at repTailMax and checked every
// repCheckEvery streamed bytes so the scan stays cheap.
const (
	repTailMax    = 4096
	repCheckEvery = 256
	repMaxUnit    = 256
	repMinReps    = 3
	repMinBlock   = 128
)

// providerGuardRepeatEnabled gates the repetition backstop (MAGI_REPEAT_CAP, default on).
func providerGuardRepeatEnabled() bool { return envflag.Enabled("MAGI_REPEAT_CAP", true) }

// degenerateRepeat returns the shortest unit length the tail ENDS WITH that is repeated back-to-back
// enough to be a runaway repetition loop (0 = none). Cheap for normal text: a non-repeating tail
// mismatches at the first comparison for each candidate period.
func degenerateRepeat(tail []byte) int {
	n := len(tail)
	if n < repMinBlock {
		return 0
	}
	maxP := repMaxUnit
	if maxP > n/repMinReps {
		maxP = n / repMinReps
	}
	for p := 1; p <= maxP; p++ {
		unit := tail[n-p:]
		if len(bytes.TrimSpace(unit)) == 0 {
			continue // a run of pure whitespace/newlines is not a degenerate CONTENT loop
		}
		reps := 1
		for k := 2; k*p <= n; k++ {
			if bytes.Equal(tail[n-k*p:n-(k-1)*p], unit) {
				reps = k
			} else {
				break
			}
		}
		if reps >= repMinReps && reps*p >= repMinBlock {
			return p
		}
	}
	return 0
}

// guardedProvider wraps a provider so EVERY model request — the main loop, the planner, the council,
// and every tool-free side call — is protected from a hung generation at the single point the reply is
// received, instead of each consumer carrying its own watchdog (the whack-a-mole this replaces). Two
// failure modes are caught: a SILENT backend (no event for the idle bound) and a THOUGHT SPIN
// (reasoning streamed forever without ever converging to an answer). Both cancel the request and close
// the stream, so the caller unwinds in seconds instead of the turn's wall clock.
//
// The bounds are a SAFETY NET set ABOVE the main loop's own behavioural guards (consumeStream's
// stall-retry and reasoningSpinCap), so those still fire first for the main generate — preserving their
// retry/nudge behaviour — and this only backstops the guard-less paths (planner, council, side calls).
// When it fires it logs to stderr so a run can confirm the guard actually activated.
type guardedProvider struct{ inner port.LLMProvider }

// The wrapper keeps every optional capability its inner provider might have. Checked here rather
// than discovered by a caller whose menu came back empty; internal/arch requires this line of any
// type that wraps a provider.
var _ port.ProviderExtras = guardedProvider{}

// GuardProvider wraps p with the universal hang guard. Idempotent and nil-safe, so it is cheap to apply
// at every provider-creation site.
func GuardProvider(p port.LLMProvider) port.LLMProvider {
	if p == nil {
		return nil
	}
	if _, ok := p.(guardedProvider); ok {
		return p // already guarded
	}
	return guardedProvider{inner: p}
}

// providerGuardIdle / providerGuardCap are the safety-net bounds — deliberately ABOVE the main loop's
// bounds so consumeStream's behavioural handling fires first for the main generate; the guard then
// only catches paths with no handling of their own. 0 disables the arm.
//
// Above BOTH of the main loop's silence bounds, which came apart once: sized from streamStallTimeout
// alone (2×120s=240s), the guard sat BELOW the 300s first-token bound — so a slow prefill was killed
// at 240s by the guard instead of handled at 300s by consumeStream, and killed WORSE: the guard's
// cancel bypassed the stall-retry ladder (`stalled` is only set by consumeStream's own idle tick),
// and back then it also ended the turn as an error-free empty answer. An idle abort now lands as a
// recovered error with the prefix kept, but the ladder is STILL bypassed on the guard path — the
// ordering rule below is what keeps that path unreachable under sane bounds.
func providerGuardIdle() time.Duration {
	inner := streamStallTimeout
	if b := firstTokenBound(); b > inner {
		inner = b
	}
	if inner <= 0 {
		return 0
	}
	return 2 * inner
}

func providerGuardCap() int {
	c := reasoningSpinCap()
	if c <= 0 {
		return 0
	}
	return 2 * c
}

// The guard wraps the ONE method the port declares, and a provider is more than its port: the
// OpenAI client also answers "which models do you have" and "how big is this one's window", and
// callers reach those through a type assertion on the provider they hold. Wrapped, the assertion
// met guardedProvider — which has neither — and got the answer for "this backend cannot say".
//
// Measured: the console's model menu came back `null` and offered nothing to switch to, with the
// shim behind it listing three models to a plain curl. Nothing said no; the question never
// arrived. So the guard forwards what it does not implement, which is what a wrapper owes the
// thing it wraps.
func (g guardedProvider) ListModels(ctx context.Context) ([]string, error) {
	lister, ok := g.inner.(port.ModelLister)
	if !ok {
		return nil, port.ErrCapabilityAbsent
	}
	return lister.ListModels(ctx)
}

// Redirecting the backend is the third thing a provider can do that its port does not declare —
// plugins reach it through their own registry, and now the console does too (a person switching
// this companion from one CLI backend to another). Forwarded for the same reason as the two
// above: a wrapper that swallows a capability makes the caller believe it was refused.
func (g guardedProvider) SetBaseURL(url string) uint64 {
	setter, ok := g.inner.(port.BaseRedirector)
	if !ok {
		return 0 // nothing was redirected; the caller reads the token, not the assertion
	}
	return setter.SetBaseURL(url)
}

func (g guardedProvider) ClearBaseURL(tok uint64) {
	clearer, ok := g.inner.(port.BaseRedirector)
	if !ok {
		return
	}
	clearer.ClearBaseURL(tok)
}

// BaseURL answers "" when the backend underneath cannot say, which reads as "nothing has
// redirected this" — the same thing an unwrapped client with no override reports.
func (g guardedProvider) BaseURL() string {
	reader, ok := g.inner.(port.BaseRedirector)
	if !ok {
		return ""
	}
	return reader.BaseURL()
}

func (g guardedProvider) ProbeContextWindow(ctx context.Context, model string) (int, bool) {
	prober, ok := g.inner.(port.ContextProber)
	if !ok {
		return 0, false
	}
	return prober.ProbeContextWindow(ctx, model)
}

func (g guardedProvider) StreamChat(ctx context.Context, req port.ChatRequest) (<-chan port.ProviderEvent, error) {
	gctx, cancel := context.WithCancel(ctx)
	inner, err := g.inner.StreamChat(gctx, req)
	if err != nil {
		cancel()
		return nil, err
	}
	out := make(chan port.ProviderEvent)
	go func() {
		defer close(out)
		defer cancel()
		idle := providerGuardIdle()
		byteCap := providerGuardCap()
		repCap := providerGuardRepeatEnabled()
		streamed := 0   // reasoning+text bytes, for the spin backstop
		var tail []byte // recent output, for the repetition backstop
		sinceRepCheck := 0
		last := time.Now()
		tick := 15 * time.Second
		if idle > 0 && idle < tick {
			tick = idle
		}
		t := time.NewTicker(tick)
		defer t.Stop()
		// abort ends the stream the way the loop can read: ONE error carrying ErrStreamAborted,
		// then the cancel. Cancelling alone let the inner adapter's read fail with a bare "context
		// canceled" that the loop could only treat as a dead request, so the net that exists to
		// save a spinning turn ended it instead. `unit` (the repeated bytes, when there are any)
		// rides the message: the guard's own evidence used to die with the stream — the deltas are
		// transient and the reply is never appended — leaving a log that says a loop happened and
		// cannot say what looped.
		// The sentinel says whether asking again could help: port.ErrStreamRunaway for a model that is
		// repeating itself or never completing, plain port.ErrStreamAborted for a backend that went
		// quiet and may come back. One caller retries on that difference (#182).
		abort := func(sentinel error, why string, unit []byte) {
			if u := strings.TrimSpace(string(unit)); u != "" {
				why += " — the repeated unit was " + strconv.Quote(text.Clip(u, 200))
			}
			select {
			case out <- port.ProviderEvent{Type: port.ProviderError,
				Err: fmt.Errorf("%w: %s", sentinel, why)}:
			case <-ctx.Done():
			}
			cancel()
			// Drain what the producer still sends. Before abort() existed the guard loop kept
			// reading `inner` to its close after a cancel, so even a producer that never selects
			// on its ctx unblocked; returning without this quietly narrowed that contract to
			// "your producer must be cancel-aware", enforced nowhere. The drain restores parity —
			// detached, so the consumer-facing close(out) is not held up by a slow producer.
			go func() {
				for range inner { //nolint:revive
				}
			}()
		}
		for {
			select {
			case ev, ok := <-inner:
				if !ok {
					return
				}
				last = time.Now()
				streamed += len(ev.Text) // Text carries both ProviderText and ProviderReasoning content
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
				if byteCap > 0 && streamed > byteCap {
					fmt.Fprintf(os.Stderr, "magi: stream-guard aborted a runaway generation (%d bytes, no completion — likely a reasoning spin)\n", streamed)
					abort(port.ErrStreamRunaway, fmt.Sprintf("a runaway generation (%d bytes streamed with no completion — likely a reasoning spin)", streamed), nil)
					return
				}
				if repCap && len(ev.Text) > 0 {
					tail = append(tail, ev.Text...)
					if len(tail) > repTailMax {
						tail = tail[len(tail)-repTailMax:]
					}
					if sinceRepCheck += len(ev.Text); sinceRepCheck >= repCheckEvery {
						sinceRepCheck = 0
						if p := degenerateRepeat(tail); p > 0 {
							fmt.Fprintf(os.Stderr, "magi: stream-guard aborted a degenerate repetition loop (a %d-byte unit repeated)\n", p)
							abort(port.ErrStreamRunaway, fmt.Sprintf("a degenerate repetition loop (a %d-byte unit repeated)", p), tail[len(tail)-p:])
							return
						}
					}
				}
			case now := <-t.C:
				if idle > 0 && now.Sub(last) >= idle {
					fmt.Fprintf(os.Stderr, "magi: stream-guard aborted a silent stream (no data for %s — hung backend)\n", now.Sub(last).Round(time.Second))
					abort(port.ErrStreamAborted, fmt.Sprintf("a silent stream (no data for %s — hung backend)", now.Sub(last).Round(time.Second)), nil)
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func (g guardedProvider) PrefillPrefix(ctx context.Context, req port.ChatRequest) (*event.Usage, error) {
	p, ok := g.inner.(port.PrefixPrefiller)
	if !ok {
		return nil, port.ErrCapabilityAbsent
	}
	return p.PrefillPrefix(ctx, req)
}
