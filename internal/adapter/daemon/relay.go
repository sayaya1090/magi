package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"sync/atomic"
)

// RelayMethod is the one internal method the A2A door speaks to a companion over its socket
// (docs/proposals/a2a-companion-delegation-2026-12-08.md, stage 2: the proposal's name `a2a-relay`).
//
// The door does the HTTP half — TLS, who the caller is, the A2A-Version header, the JSON-RPC envelope
// — and hands the rest across in Request.Args: the JSON-RPC id, method and params, the caller's
// fingerprint and the extensions the request activated. The companion answers with JSON-RPC
// responses, one per line, and closes: one line for a method that answers once, a line per event for
// a stream. The door copies them out as they come.
//
// # Not in the tables, and closed unless somebody opened it
//
// It is NOT an entry in `answers`, `streams` or `acts`. Those tables are what acceptedMethods lists
// in every "unknown method" refusal, so an entry there would change what this daemon says on the wire
// whether or not A2A is switched on — and stage 2 is behind a flag that must leave the wire as it
// was. A daemon whose flag is off never opens it, and to such a daemon "a2a-relay" is exactly the
// unknown method it always was: the door reads that as a companion that needs a restart (D4).
const RelayMethod = "a2a-relay"

// Relayer is a companion that answers RelayMethod. Optional, like Taker, and for the same reason.
//
// args is the door's call, verbatim; say writes one JSON-RPC response line back. Relay returns when
// it has said its last line, or when ctx ends — which is the door having hung up.
type Relayer interface {
	Relay(ctx context.Context, args json.RawMessage, say func(json.RawMessage) error)
}

// relayOpen is whether this process answers RelayMethod. Process-wide because the daemon opens it
// once at startup (always, since the cutover; a test closes it to play a daemon from before A2A),
// and atomic because serveConn reads it on every request.
var relayOpen atomic.Bool

// OpenRelay switches RelayMethod on or off for every socket this process serves.
func OpenRelay(on bool) { relayOpen.Store(on) }

// relaying says whether req is a relay this daemon has been opened for.
func relaying(req Request) bool { return req.Method == RelayMethod && relayOpen.Load() }

// serveRelay gives the connection over to one relay and ends it afterwards.
//
// The read side is drained for the same reason streamWatch drains it: a relay that is waiting —
// a blocking SendMessage, a subscription to a quiet companion — writes nothing, so a door whose
// caller went away would hold this goroutine until the work finished. The door closes its end when
// its caller leaves, the drain sees that, and the relay's context ends.
func serveRelay(ctx context.Context, eng Engine, req Request, enc *json.Encoder, sc *bufio.Scanner) {
	r, ok := eng.(Relayer)
	if !ok {
		// One refusal and the connection ends either way; a failed write is the door already gone.
		if err := enc.Encode(Response{Err: "this daemon cannot be handed A2A work"}); err != nil {
			return
		}
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for sc.Scan() {
		}
		cancel()
	}()
	r.Relay(rctx, req.Args, func(line json.RawMessage) error { return enc.Encode(line) })
}
