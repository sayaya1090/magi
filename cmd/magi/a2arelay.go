package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// The companion's half of A2A (docs/proposals/a2a-companion-delegation-2026-12-08.md, stage 2).
//
// The door (a2adoor.go) has already settled who is asking, which version they speak and that this
// is a method a companion answers. What arrives here over daemon.RelayMethod is the JSON-RPC call
// itself and the caller's certificate fingerprint; what goes back is JSON-RPC responses, one per
// line. Everything is built from the handover machinery that already exists — Hand to take work,
// state to say what became of it, the queue to withdraw it — translated by internal/adapter/a2a.
//
// # Whose task is it
//
// D2: the fingerprint that sent SendMessage owns the task. Every other caller is told the task does
// not exist — not that it is somebody else's, which would be saying it exists (spec 3.3.2, 13.1).
// A receipt alone used to be enough to read an answer; over A2A it is not.

// a2aRelayCall is what the door hands across: one JSON-RPC call plus what only the door knows.
type a2aRelayCall struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
	// Caller is the SHA-256 SPKI fingerprint of the certificate the caller presented. The door
	// checked it against the admitted list (or this machine's own key, on the loopback door).
	Caller string `json:"caller"`
	// Extensions are the URIs the request activated in A2A-Extensions.
	Extensions []string `json:"extensions,omitempty"`
	// Companion and URL are the route the call came in on, for the card (D7): its name and the
	// interface it is reached at.
	Companion string `json:"companion,omitempty"`
	URL       string `json:"url,omitempty"`
}

// a2aLookEvery is how often a followed task is looked at with nothing having happened.
//
// The events a watch wakes on (worthLooking) do not include work leaving the queue — starting a
// piece is this daemon's own act, not an event in the piece's log — so without a clock a stream
// would say SUBMITTED until the turn finished. A look is cheap (the queue, the log's tail), and a
// second is the granularity a person reading "waiting" versus "working" cares about.
var a2aLookEvery = time.Second

// a2aTasks is the A2A book: who handed each piece over, and which were withdrawn.
//
// Beside the receipts rather than inside them: daemon.Receipts is the hand path's, and the hand
// path does not change in this stage. An entry lives as long as its receipt does — a receipt that
// has expired is a task that no longer exists, and the entry goes the next time anybody lists.
type a2aTasks struct {
	mu sync.Mutex
	by map[string]*a2aTask
}

type a2aTask struct {
	owner string
	at    time.Time
	// withdrawn is closed when the piece is taken off the queue, so a stream following it ends
	// with CANCELED at once rather than at the next look.
	withdrawn chan struct{}
	canceled  bool
}

func newA2ATasks() *a2aTasks { return &a2aTasks{by: map[string]*a2aTask{}} }

func (b *a2aTasks) bind(receipt, owner string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.by[receipt] = &a2aTask{owner: owner, at: time.Now(), withdrawn: make(chan struct{})}
}

// of is the task if owner may see it. Unknown and not-yours are the same answer, on purpose.
func (b *a2aTasks) of(receipt, owner string) (*a2aTask, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.by[receipt]
	if !ok || owner == "" || t.owner != owner {
		return nil, false
	}
	return t, true
}

func (b *a2aTasks) isCanceled(receipt string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.by[receipt]
	return ok && t.canceled
}

func (b *a2aTasks) cancel(receipt string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.by[receipt]; ok && !t.canceled {
		t.canceled = true
		close(t.withdrawn)
	}
}

// mine is owner's receipts, newest first, dropping those whose receipt is gone.
func (b *a2aTasks) mine(owner string, alive func(string) bool) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	type one struct {
		id string
		at time.Time
	}
	var got []one
	for id, t := range b.by {
		if !alive(id) {
			delete(b.by, id)
			continue
		}
		if t.owner == owner {
			got = append(got, one{id, t.at})
		}
	}
	sort.Slice(got, func(i, j int) bool {
		if !got[i].at.Equal(got[j].at) {
			return got[i].at.After(got[j].at)
		}
		return got[i].id < got[j].id
	})
	out := make([]string, len(got))
	for i, g := range got {
		out[i] = g.id
	}
	return out
}

// Withdraw takes a piece of work off the queue before it starts (D8; the proposal's name
// `Taker.Withdraw`). False when it is not waiting — started, finished, or never here.
//
// A method on handover rather than on daemon.Taker: the only caller is the A2A relay, which lives
// beside it, and widening the Taker interface would make every engine and fake in the tree grow a
// method nothing else calls. The old hand-state path learns of it too — the piece is given up with a
// sentence, so asking by receipt says it will not answer instead of "working" for ever.
func (h handover) Withdraw(receipt string) bool {
	if h.queued == nil || !h.queued.withdraw(receipt) {
		return false
	}
	h.queued.giveUp(receipt, "withdrawn before it started, by whoever handed it over")
	if h.tasks != nil {
		h.tasks.cancel(receipt)
	}
	return true
}

// Relay satisfies daemon.Relayer: one A2A call, answered in JSON-RPC lines.
//
// Every handler returns what writing its answer came to. A failed write is the door — and so the
// caller — having gone, which nothing here can repair; it is said in the log, once, here.
func (h handover) Relay(ctx context.Context, args json.RawMessage, say func(json.RawMessage) error) {
	if err := h.relay(ctx, args, say); err != nil && ctx.Err() == nil {
		log.Printf("magi: answering an A2A call: %v", err)
	}
}

func (h handover) relay(ctx context.Context, args json.RawMessage, say func(json.RawMessage) error) error {
	var call a2aRelayCall
	emit := func(r a2a.Response) error {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return say(b)
	}
	if err := json.Unmarshal(args, &call); err != nil {
		return emit(a2a.Fail(nil, a2a.NewError(a2a.InvalidRequest, "the door's relay could not be read: "+err.Error(), nil)))
	}
	if call.ID == nil {
		call.ID = json.RawMessage("null")
	}
	// D7 first: the card and the published operations need none of the task machinery below.
	switch call.Method {
	case a2a.MethodGetExtendedAgentCard, a2a.MethodCapabilityCall:
		if call.Caller == "" {
			return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InternalError, "the door did not say who is asking", nil)))
		}
		if call.Method == a2a.MethodGetExtendedAgentCard {
			return h.a2aCard(call, emit)
		}
		return h.a2aCapabilityCall(ctx, call, emit)
	}
	if h.tasks == nil || h.receipts == nil || h.work == nil || h.queued == nil {
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InternalError, "this companion is not set up to take A2A work", nil)))
	}
	if call.Caller == "" {
		// Never from our own door: it always says. A task nobody owns would be a task anybody could
		// read, which is the thing the fingerprint exists to stop.
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InternalError, "the door did not say who is asking", nil)))
	}
	switch call.Method {
	case a2a.MethodSendMessage, a2a.MethodSendStreamingMessage:
		return h.a2aSend(ctx, call, emit)
	case a2a.MethodGetTask:
		return h.a2aGet(ctx, call, emit)
	case a2a.MethodListTasks:
		return h.a2aList(ctx, call, emit)
	case a2a.MethodCancelTask:
		return h.a2aCancel(ctx, call, emit)
	case a2a.MethodSubscribeToTask:
		return h.a2aSubscribe(ctx, call, emit)
	default:
		return emit(a2a.Fail(call.ID, a2a.UnknownMethod(call.Method)))
	}
}

// a2aRef is the wire name of a piece: the receipt is the task id, and the context.
//
// The context is the task itself rather than the asker's side session. A side session id is this
// companion's internal name for a conversation, and naming it to the asker would let one asker's
// context be guessed by another; a follow-up message into a context is not something magi can do
// anyway (a message carrying a taskId is refused, see a2a.ReadSendMessage).
func a2aRef(receipt string) a2a.Ref { return a2a.Ref{TaskID: receipt, ContextID: receipt} }

var errNoTask = errors.New("no such task")

// a2aProgress is what became of a piece, as the translation reads it.
func (h handover) a2aProgress(ctx context.Context, receipt string) (a2a.Progress, error) {
	if h.tasks.isCanceled(receipt) {
		return a2a.Progress{Canceled: true}, nil
	}
	sid, since, _, ok := h.receipts.Where(receipt)
	if !ok {
		return a2a.Progress{}, errNoTask
	}
	hv := h.state(ctx, receipt, session.SessionID(sid), since)
	_, _, queued := h.queued.where(receipt)
	return a2a.Progress{Handover: hv, Queued: queued && !hv.Done && !hv.Over}, nil
}

func a2aNotFound(id string) *a2a.Error {
	return a2a.NewError(a2a.TaskNotFound, "no task "+strconv.Quote(id)+" here — it was never handed to this "+
		"companion by you, or it has restarted since, or it has expired", nil)
}

// a2aTaskParams reads GetTask/CancelTask/SubscribeToTask params.
func a2aTaskParams(raw json.RawMessage) (a2a.TaskIDRequest, *a2a.Error) {
	var p a2a.TaskIDRequest
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, a2a.NewError(a2a.InvalidParams, "the params are not a task request: "+err.Error(), nil)
	}
	if p.ID == "" {
		return p, a2a.NewError(a2a.InvalidParams, "id is required", nil)
	}
	return p, nil
}

// a2aOwned is the task named by the params, if the caller owns it and it still exists.
func (h handover) a2aOwned(ctx context.Context, call a2aRelayCall) (string, a2a.Progress, *a2a.Error) {
	p, perr := a2aTaskParams(call.Params)
	if perr != nil {
		return "", a2a.Progress{}, perr
	}
	if _, ok := h.tasks.of(p.ID, call.Caller); !ok {
		return "", a2a.Progress{}, a2aNotFound(p.ID)
	}
	prog, err := h.a2aProgress(ctx, p.ID)
	if err != nil {
		return "", a2a.Progress{}, a2aNotFound(p.ID)
	}
	return p.ID, prog, nil
}

func (h handover) a2aSend(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	hand, aerr := a2a.ReadSendMessage(call.Params, a2a.Activated(call.Extensions...))
	if aerr != nil {
		return emit(a2a.Fail(call.ID, aerr))
	}
	receipt, err := h.Hand(ctx, hand.Label, hand.Text, hand.Looking)
	if err != nil {
		// D5: a refusal is an error, in the companion's own words, and there is no task.
		return emit(a2a.Fail(call.ID, a2a.Refused(err.Error())))
	}
	h.tasks.bind(receipt, call.Caller)
	ref := a2aRef(receipt)
	if call.Method == a2a.MethodSendStreamingMessage {
		_, ferr := h.a2aFollow(ctx, receipt, ref, func(ev a2a.StreamResponse) error {
			return emit(a2a.Answer(call.ID, ev))
		})
		return ferr
	}
	var p a2a.Progress
	if hand.ReturnImmediately {
		if p, err = h.a2aProgress(ctx, receipt); err != nil {
			return emit(a2a.Fail(call.ID, a2aNotFound(receipt)))
		}
	} else {
		// Blocking, the default (spec 3.2.2): the door's caller waits until the work ends. A caller
		// that leaves ends ctx, and the work goes on — it is theirs, and GetTask still finds it.
		if p, err = h.a2aFollow(ctx, receipt, ref, nil); err != nil {
			if errors.Is(err, errNoTask) {
				return emit(a2a.Fail(call.ID, a2aNotFound(receipt)))
			}
			return err
		}
	}
	t := a2a.TaskOf(ref, p, time.Now())
	return emit(a2a.Answer(call.ID, a2a.SendMessageResponse{Task: &t}))
}

func (h handover) a2aGet(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	id, p, aerr := h.a2aOwned(ctx, call)
	if aerr != nil {
		return emit(a2a.Fail(call.ID, aerr))
	}
	return emit(a2a.Answer(call.ID, a2a.TaskOf(a2aRef(id), p, time.Now())))
}

func (h handover) a2aCancel(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	id, p, aerr := h.a2aOwned(ctx, call)
	if aerr != nil {
		return emit(a2a.Fail(call.ID, aerr))
	}
	if cerr := a2a.CanCancel(p); cerr != nil {
		return emit(a2a.Fail(call.ID, cerr))
	}
	if !h.Withdraw(id) {
		// It was waiting a moment ago and has started since: the race the queue's lock decides.
		if now, err := h.a2aProgress(ctx, id); err == nil {
			if cerr := a2a.CanCancel(now); cerr != nil {
				return emit(a2a.Fail(call.ID, cerr))
			}
		}
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.TaskNotCancelable,
			"this work left the queue while it was being canceled", nil)))
	}
	return emit(a2a.Answer(call.ID, a2a.TaskOf(a2aRef(id), a2a.Progress{Canceled: true}, time.Now())))
}

func (h handover) a2aSubscribe(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	id, p, aerr := h.a2aOwned(ctx, call)
	if aerr != nil {
		return emit(a2a.Fail(call.ID, aerr))
	}
	if serr := a2a.CanSubscribe(p); serr != nil {
		return emit(a2a.Fail(call.ID, serr))
	}
	_, ferr := h.a2aFollow(ctx, id, a2aRef(id), func(ev a2a.StreamResponse) error {
		return emit(a2a.Answer(call.ID, ev))
	})
	return ferr
}

// a2aFollow looks at a piece until it ends, saying each change as stream events when say is set.
// It returns the last progress it saw, and an error when ctx ended or the listener went first.
//
// The same loop as Watch — look before waiting, wake on the events that can change the answer —
// with two additions a stream needs: a clock, for the queue-to-working change no event marks, and
// the withdrawal, which ends the stream with CANCELED the moment it happens.
func (h handover) a2aFollow(ctx context.Context, receipt string, ref a2a.Ref,
	say func(a2a.StreamResponse) error) (a2a.Progress, error) {
	sid, since, _, ok := h.receipts.Where(receipt)
	if !ok {
		return a2a.Progress{}, errNoTask
	}
	var events <-chan event.Event
	if ch, stop, err := h.work.Subscribe(ctx, session.SessionID(sid), since); err == nil {
		defer stop()
		events = ch
	}
	var withdrawn <-chan struct{}
	h.tasks.mu.Lock()
	if t, ok := h.tasks.by[receipt]; ok {
		withdrawn = t.withdrawn
	}
	h.tasks.mu.Unlock()
	tick := time.NewTicker(a2aLookEvery)
	defer tick.Stop()
	f := a2a.NewFollow(ref)
	for {
		p, err := h.a2aProgress(ctx, receipt)
		if err != nil {
			return p, err
		}
		for _, ev := range f.Next(p, time.Now()) {
			if say != nil && say(ev) != nil {
				return p, errors.New("the listener left")
			}
		}
		if f.Ended() {
			return p, nil
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return p, ctx.Err()
			case <-withdrawn:
				withdrawn, waiting = nil, false
			case <-tick.C:
				waiting = false
			case e, open := <-events:
				if !open {
					events = nil // lost the subscription; the clock still looks
					continue
				}
				waiting = !worthLooking(e.Type)
			}
		}
	}
}

// a2aListTasksRequest and a2aListTasksResponse are ListTasks' params and result (spec 3.1.4).
// Here rather than in internal/adapter/a2a, which stage 1 fixed and this stage uses as it is.
type a2aListTasksRequest struct {
	Tenant           string        `json:"tenant,omitempty"`
	ContextID        string        `json:"contextId,omitempty"`
	Status           a2a.TaskState `json:"status,omitempty"`
	PageSize         *int          `json:"pageSize,omitempty"`
	PageToken        string        `json:"pageToken,omitempty"`
	HistoryLength    *int          `json:"historyLength,omitempty"`
	IncludeArtifacts bool          `json:"includeArtifacts,omitempty"`
}

type a2aListTasksResponse struct {
	Tasks         []a2a.Task `json:"tasks"`
	NextPageToken string     `json:"nextPageToken"`
	PageSize      int        `json:"pageSize"`
	TotalSize     int        `json:"totalSize"`
}

// a2aList is ListTasks: the caller's own tasks and nobody else's (D2), newest first.
//
// "Newest" is when the task was handed over. The spec orders by the status timestamp; this companion
// does not keep one per task, and handing-over order is the one order it can give that does not
// shift between two pages of the same listing. The page token is the offset into that order.
func (h handover) a2aList(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	var p a2aListTasksRequest
	if len(call.Params) > 0 {
		if err := json.Unmarshal(call.Params, &p); err != nil {
			return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InvalidParams, "the params are not a ListTasksRequest: "+err.Error(), nil)))
		}
	}
	size := 50
	if p.PageSize != nil {
		if *p.PageSize < 1 || *p.PageSize > 100 {
			return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InvalidParams, "pageSize must be between 1 and 100", nil)))
		}
		size = *p.PageSize
	}
	from := 0
	if p.PageToken != "" {
		n, err := strconv.Atoi(p.PageToken)
		if err != nil || n < 0 {
			return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InvalidParams, "pageToken is not one this companion gave out", nil)))
		}
		from = n
	}
	alive := func(id string) bool { _, _, _, ok := h.receipts.Where(id); return ok }
	now := time.Now()
	var all []a2a.Task
	for _, id := range h.tasks.mine(call.Caller, alive) {
		if p.ContextID != "" && p.ContextID != a2aRef(id).ContextID {
			continue
		}
		prog, err := h.a2aProgress(ctx, id)
		if err != nil {
			continue
		}
		t := a2a.TaskOf(a2aRef(id), prog, now)
		if p.Status != "" && t.Status.State != p.Status {
			continue
		}
		if !p.IncludeArtifacts {
			t.Artifacts = nil // omitted entirely when not asked for (spec 3.1.4)
		}
		all = append(all, t)
	}
	out := a2aListTasksResponse{Tasks: []a2a.Task{}, PageSize: size, TotalSize: len(all)}
	if from < len(all) {
		end := from + size
		if end > len(all) {
			end = len(all)
		}
		out.Tasks = all[from:end]
		if end < len(all) {
			out.NextPageToken = strconv.Itoa(end)
		}
	}
	return emit(a2a.Answer(call.ID, out))
}
