package companion

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/fleet"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Handing work to a companion on another machine.
//
// # It is the same handoff, through the same door
//
// Nothing about the delivery is different over there. The daemon that would have taken the work
// from a neighbour's dial takes it from a pipe instead, and applies the same rules it applies to a
// terminal attached beside it: is it mid-turn, where does its log stand, what does a label look
// like. So the refusal, the label above the request and the definition of "their answer" are one
// implementation — the thing that would otherwise have drifted first.
//
// This used to be a subcommand run over ssh, which re-derived on the far side, from whichever
// config directory that login landed in, what the daemon it eventually reached already knew about
// itself. Everything awkward about crossing a machine came from that. See cmd/magi/relay.go.
//
// # The way back is asked for, because it cannot be read
//
// A local wait reads the receiver's log: the answer is written where every answer is written and
// nothing has to be sent. That is the property the whole design rests on, and it does not survive
// the machine boundary — their log is a directory on their disk.
//
// So the same question is ASKED instead, down the same kind of pipe: has a turn finished past the
// point the work landed, and what did they say. One question, two ways of putting it, chosen by
// where the log is. The far side computes the answer with the same code the local watch does.
//
// # The far side pushes, down the pipe this side opened
//
// It used to poll, on the reasoning that a reply channel would need the far machine to reach THIS
// one and a laptop that can ssh to a build box is routinely not reachable from it. That reasoning
// describes a different design. The pipe is already open and already carries bytes both ways, so
// the far daemon writes down the connection its caller made — no reverse reachability, nothing
// listening here, nothing for a firewall to be asymmetric about.
//
// What polling cost was not latency. The wait's clock is three seconds, which is right for reading
// a log file on this disk and is a process spawned across a network otherwise: roughly two and a
// half thousand of them per two-hour wait, all but the last learning nothing.

// Reach opens the daemon protocol to a companion on another machine.
//
// A function rather than a spawn in here, because this package must not learn how to run processes
// — and because a test can then hand work across a machine boundary that does not exist.
//
// The context bounds the crossing. It is the only bound there is: the client speaks over a pipe
// rather than a socket, and a pipe has no deadline to set, so whatever the caller does to end the
// process is what stops a wedged link from holding a wait open.
type Reach func(ctx context.Context, host, socket string) (*daemon.Client, error)

// crossTimeout bounds one crossing. Long enough for a slow link and a cold connection, short enough
// that a machine that has gone away does not hold a tool call or a probe tick open.
const crossTimeout = 30 * time.Second

// handAcross sends the request to another machine and arranges for the answer to be fetched.
func (h Hand) handAcross(ctx context.Context, target fleet.Agent, a asked, env port.ToolEnv) session.ToolResult {
	if h.A2A == nil {
		return errText(fmt.Sprintf("%s is on %s and this magi has no way to hand work to another "+
			"companion. Name somebody else, or do it yourself", target.Name, target.Host))
	}
	if target.Host == "" || target.Socket == "" {
		// A member with no hostname or no socket cannot be reached and cannot have been sighted
		// properly. Said rather than attempted, because a pipe to nowhere is a confusing failure.
		return errText(target.Name + " is on a machine that never said how to reach it, so there " +
			"is no way to hand it anything")
	}
	cl, err := h.A2A(ctx, target.Host, target.Socket)
	if err != nil {
		return errText(fmt.Sprintf("could not reach %s on %s: %v", target.Name, target.Host, err))
	}
	if cl == nil {
		return errText(h.noDoor(target))
	}
	return h.handA2A(ctx, cl, target, a, env)
}

// noDoor is what an asker is told when nothing says where a companion answers A2A.
//
// Since the cutover (stage 4 of docs/proposals/a2a-companion-delegation-2026-12-08.md) there is no
// older way to fall back to, so nothing was sent, and the sentence names which side has to change
// and how: a companion here whose record carries no door is a magi from before A2A or one not
// restarted since the upgrade; a companion elsewhere with no address in the admitted list is one
// this machine could only reach over ssh, and work does not cross ssh any more (section 5.2).
func (h Hand) noDoor(target fleet.Agent) string {
	if h.beside(target) {
		return fmt.Sprintf("%s has no A2A door: its magi is older than A2A, or has not been restarted "+
			"since magi was upgraded. Upgrade magi and restart %s. Nothing was sent", target.Name, target.Name)
	}
	return fmt.Sprintf("%s on %s can only be reached over ssh from here, and work is handed over "+
		"only through A2A now. On %s, upgrade magi and open its door with `magi --fleet-listen`, then "+
		"admit that machine here with its address. Nothing was sent", target.Name, target.Host, target.Host)
}

// Across is the last step of Execute, on a target already resolved and found ready: hand the work
// over and register the wait. Exported for the door's own tests (cmd/magi), which drive a handoff
// against a real door and a real companion without assembling a roster to resolve one from.
func (h Hand) Across(ctx context.Context, target fleet.Agent, request, purpose, form string, looking bool, env port.ToolEnv) session.ToolResult {
	return h.handAcross(ctx, target, asked{Request: request, Purpose: purpose, Form: form, Looking: looking}, env)
}

// beside reports whether a companion is on this machine.
//
// It survives the consolidation of the two hand-off paths because it is the one thing that still
// differs, and it is not cosmetic: a companion next door CAN be reached mid-work through its ear,
// and one on another machine cannot. A label telling a neighbour there is no reply channel would
// take away a way to do something that exists — the failure shape this tree writes down most.
// A magi that cannot say its own machine's name cannot tell, and answers no — understating the
// reply channel rather than promising one that may not be there.
func (h Hand) beside(target fleet.Agent) bool {
	return target.Host == "" || (h.Machine != "" && strings.EqualFold(target.Host, h.Machine))
}

// label is what the receiver reads above the request.
func (h Hand) label(target fleet.Agent) string {
	if h.beside(target) {
		return fleet.DispatchedBy(h.who())
	}
	return fleet.DispatchedFrom(h.who(), h.Machine)
}

// naming is how the asker's own conversation refers to them. "design on buildbox" tells an asker
// waiting on several which one it is; "design on the machine you are already on" is noise.
func (h Hand) naming(target fleet.Agent) string {
	if h.beside(target) {
		return target.Name
	}
	return target.Name + " on " + target.Host
}

// listening is one pipe held open for the life of a wait, and what the far side has said down it.
//
// The wait used to ask. Its tick is three seconds — sized for reading a log file two microseconds
// away — and across a machine every one of those ticks spawned a process: some two and a half
// thousand of them over a two-hour wait, learning nothing on all but the last.
//
// The socket was already open in both directions; only the protocol was one-way. So the far daemon
// pushes, and this holds what it pushed for the two closures the wait already reads. The wait keeps
// its own clock and its own idea of what an answer is. It is simply told when to look.
type listening struct {
	mu    sync.Mutex
	got   daemon.Handover
	ended bool // the far side said there is nothing more coming

	// ready nudges the wait. Buffered one, and a full buffer is dropped on the floor: a nudge
	// carries no news, so a second one before the first was read would say nothing new.
	ready chan struct{}
	stop  context.CancelFunc
}

func (l *listening) heard(h daemon.Handover) {
	if h == (daemon.Handover{}) {
		return // nothing to say is not a thing to wake anybody for
	}
	l.mu.Lock()
	l.got = h
	if h.Done || h.Over {
		l.ended = true
	}
	l.mu.Unlock()
	select {
	case l.ready <- struct{}{}:
	default:
	}
}

func (l *listening) state() daemon.Handover {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.got
}

func (l *listening) over() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ended
}

// answer and probe are the two questions the wait asks, answered from what was pushed rather than
// by crossing a machine to find out. Both are non-blocking reads of a struct.
func (l *listening) answer() func() (string, bool) {
	return func() (string, bool) {
		s := l.state()
		if !s.Done {
			return "", false
		}
		return s.Answer, true
	}
}

func (l *listening) probe() func() (string, bool) {
	return func() (string, bool) {
		s := l.state()
		return s.News, s.Over
	}
}

// firstRetry and slowestRetry bound how hard a dropped stream is chased (a2a.go).
//
// Backing off matters because the commonest cause is a machine that has gone away for hours.
const (
	firstRetry   = 5 * time.Second
	slowestRetry = 2 * time.Minute
)

// rename says who and where in news written by a companion about itself. It says "design"; the
// asker may be waiting on several and needs "design on buildbox".
func rename(h daemon.Handover, was, now string) daemon.Handover {
	if h.News != "" {
		h.News = strings.Replace(h.News, was, now, 1)
	}
	return h
}
