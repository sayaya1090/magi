package a2a

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/daemon"
)

// Progress is what the translation reads: what a companion says about handed-over work
// (daemon.Handover), plus the two things Handover cannot say as a field.
//
// Queued is the proposal's name (section 3.2) for "taken and not started". Today that is only a
// sentence in News ("not started yet — it is N of M waiting…", cmd/magi/hand.go state), and the
// proposal forbids finding SUBMITTED by matching that sentence. It lives here and not on
// daemon.Handover because Handover is still a wire type until the cutover, and the hand path that
// would fill it is not this stage's to change; the door (stage 2) sets it from the queue itself.
//
// Canceled is D8: withdrawn from the queue before it started. There is no Handover for it today
// because nothing can withdraw.
type Progress struct {
	daemon.Handover
	Queued   bool
	Canceled bool
}

// StateOf is the task state a Progress stands for.
//
// Endings first: a Progress that says it is over is over, whatever else it says. The zero Progress —
// running, nothing to report — is WORKING; that is the state a companion's Watch never sends (it
// skips the zero Handover), which is why Follow has to say it.
func StateOf(p Progress) TaskState {
	switch {
	case p.Canceled:
		return StateCanceled
	case p.Done:
		return StateCompleted
	case p.Over:
		return StateFailed
	case p.Queued:
		return StateSubmitted
	default:
		return StateWorking
	}
}

// Terminal says whether a state is an ending (spec 4.1.3): nothing follows it, a stream closes on
// it, and it can be neither subscribed to nor canceled.
func Terminal(s TaskState) bool {
	switch s {
	case StateCompleted, StateFailed, StateCanceled, StateRejected:
		return true
	}
	return false
}

// Ref names one task on the wire.
//
// ContextID is required wherever a server writes a status update or a message (spec 4.2.1, 4.1.4),
// so the translation cannot do without one. Which value it is — the handed-over work's own id, or
// the asker's side session that a second request continues — is the door's choice (stage 2); this
// package only carries it.
type Ref struct {
	TaskID    string
	ContextID string
}

// AnswerArtifactName is the name of the one artifact a completed task carries: what the companion
// said. A result is an artifact and not a status message (spec 3.7).
const AnswerArtifactName = "answer"

// TaskOf is the task a Progress stands for, as of at (the zero time leaves the timestamp out).
func TaskOf(ref Ref, p Progress, at time.Time) Task {
	t := Task{ID: ref.TaskID, ContextID: ref.ContextID, Status: statusOf(ref, p, at)}
	if StateOf(p) == StateCompleted {
		t.Artifacts = []Artifact{answerArtifact(ref, p)}
	}
	return t
}

func statusOf(ref Ref, p Progress, at time.Time) TaskStatus {
	st := TaskStatus{State: StateOf(p), Timestamp: Timestamp(at)}
	// News goes in the status, as the agent's words. The answer does not: it is the artifact, and
	// a completed task saying it twice would leave a client to guess which one to show.
	if p.News != "" && st.State != StateCompleted {
		st.Message = &Message{
			MessageID: messageID(ref, st.State, p.News),
			ContextID: ref.ContextID,
			TaskID:    ref.TaskID,
			Role:      RoleAgent,
			Parts:     []Part{TextPart(p.News)},
		}
	}
	return st
}

func answerArtifact(ref Ref, p Progress) Artifact {
	return Artifact{
		ArtifactID: ref.TaskID + "-" + AnswerArtifactName,
		Name:       AnswerArtifactName,
		Parts:      []Part{TextPart(p.Answer)},
	}
}

// messageID names a status message by what it says.
//
// A message id must be unique (spec 4.1.4) and this package has no counter, by design — it is a
// function of what it is given, so the same Progress gives the same bytes and a golden can hold
// them. The task, the state and the words together are what make two status messages different.
func messageID(ref Ref, s TaskState, text string) string {
	sum := sha256.Sum256([]byte(ref.TaskID + "\x00" + string(s) + "\x00" + text))
	return ref.TaskID + "-" + hex.EncodeToString(sum[:6])
}

// Timestamp is t as the wire writes it (spec 5.6.1): UTC, milliseconds, a Z. The zero time is "".
func Timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// Follow turns successive looks at one piece of work into the events of one stream
// (SendStreamingMessage, SubscribeToTask).
//
// It exists for the two things a companion's Watch does not do that a stream must:
//
//   - The first event is the task as it stands, always (spec 3.1.6 MUST, 3.1.2). Watch looks before it
//     waits but sends nothing while the work is in the zero state — running, nothing to report —
//     so a subscriber to a quietly working companion would otherwise hear nothing at all. Open says
//     it, as a WORKING task.
//   - The stream ends on a terminal state (spec 3.1.2, 3.1.6). Ended reports it; Next says nothing
//     after it.
//
// Not safe for concurrent use; one stream, one Follow.
type Follow struct {
	ref    Ref
	said   Progress
	opened bool
	ended  bool
}

// NewFollow starts following the task ref names.
func NewFollow(ref Ref) *Follow { return &Follow{ref: ref} }

// Open is the stream's first event: the task as p has it, the zero state included. A second call
// says the same task again.
func (f *Follow) Open(p Progress, at time.Time) StreamResponse {
	f.opened, f.said = true, p
	f.ended = Terminal(StateOf(p))
	t := TaskOf(f.ref, p, at)
	return StreamResponse{Task: &t}
}

// Next is what one later look adds to the stream: nothing when it is what was last said or the
// stream is over, otherwise a status update — preceded by the answer as an artifact when the work
// completed. Before Open it opens.
func (f *Follow) Next(p Progress, at time.Time) []StreamResponse {
	if !f.opened {
		return []StreamResponse{f.Open(p, at)}
	}
	if f.ended || p == f.said {
		return nil
	}
	f.said = p
	var out []StreamResponse
	st := StateOf(p)
	if st == StateCompleted {
		// The artifact before the status that ends the stream: a client that stops reading at the
		// terminal status has the answer already.
		out = append(out, StreamResponse{ArtifactUpdate: &TaskArtifactUpdateEvent{
			TaskID: f.ref.TaskID, ContextID: f.ref.ContextID,
			Artifact: answerArtifact(f.ref, p), LastChunk: true,
		}})
	}
	out = append(out, StreamResponse{StatusUpdate: &TaskStatusUpdateEvent{
		TaskID: f.ref.TaskID, ContextID: f.ref.ContextID, Status: statusOf(f.ref, p, at),
	}})
	f.ended = Terminal(st)
	return out
}

// Ended says the stream has said its last event.
func (f *Follow) Ended() bool { return f.ended }

// CanSubscribe is SubscribeToTask's check before any stream is opened: an ended task is refused
// (spec 3.1.6, 9.4.6), where a companion's Watch would instead send the ending once and close.
func CanSubscribe(p Progress) *Error {
	if Terminal(StateOf(p)) {
		return NewError(UnsupportedOperation,
			"this work has already ended, so there is nothing to subscribe to — GetTask says how it ended",
			map[string]string{"state": string(StateOf(p))})
	}
	return nil
}

// CanCancel is D8: only work that has not started can be canceled, by taking it off the queue.
//
// Work in progress is not, because a turn may be writing in the receiver's workspace and nothing
// stops one from outside today. On nil the door withdraws it and answers with
// TaskOf(ref, Progress{Canceled: true}, at).
func CanCancel(p Progress) *Error {
	st := StateOf(p)
	switch {
	case Terminal(st):
		return NewError(TaskNotCancelable, "this work has already ended",
			map[string]string{"state": string(st)})
	case !p.Queued:
		return NewError(TaskNotCancelable,
			"this companion has already started on this work, and a turn in progress is not "+
				"stopped from outside — only work still waiting in the queue can be canceled",
			map[string]string{"state": string(st)})
	}
	return nil
}
