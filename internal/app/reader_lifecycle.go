package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func (a *App) recordReader(ctx context.Context, id session.SessionID, r readerRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	err = a.appendFact(ctx, id, event.TypeReaderRun, event.Actor{Kind: event.ActorSystem, ID: "reader"}, b)
	if err == nil && string(id) == r.Owner {
		a.publishReaderStat(r)
	}
	return err
}
func readerRecords(evs []event.Event, parent session.SessionID) []readerRecord {
	var out []readerRecord
	for _, e := range evs {
		if e.Type != event.TypeReaderRun {
			continue
		}
		var r readerRecord
		if json.Unmarshal(e.Data, &r) == nil && r.Owner == string(parent) && r.Run != "" {
			out = append(out, r)
		}
	}
	return out
}

func isReaderLog(log []event.Event) bool {
	var c event.SessionCreatedData
	return len(log) > 0 && log[0].Type == event.TypeSessionCreated && json.Unmarshal(log[0].Data, &c) == nil && c.Parent != "" && c.Agent == readerAgent
}

// planReader validates a transition without writing either log. A duplicate
// or busy request returns the known result without scheduling a model call.
func planReader(ctx context.Context, s session.Session, spec port.SpawnSpec, access string, current, prior, source readerRecord) (readerRecord, bool, error) {
	var zero readerRecord
	q := *spec.Reader
	found := current.Ref != ""
	if strings.TrimSpace(q.Request) == "" || len(q.Request) > 128 || strings.TrimSpace(spec.Prompt) == "" {
		return zero, false, fmt.Errorf("reader needs request ID and question")
	}
	digest := readerHash([]any{q, spec.Prompt, spec.MaxSteps, spec.Timeout, access})
	r := prior
	if r.Run != "" {
		if r.Digest != digest || r.Access != access {
			return zero, false, fmt.Errorf("reader request conflict")
		}
		if r.State != readerRunning {
			return r, false, nil
		}
	} else {
		r = readerRecord{Environment: readerEnvironment(), Owner: string(s.ID), Access: access, Request: q.Request, Digest: digest,
			Steps: min(spec.MaxSteps, spawnMaxSteps), Timeout: spec.Timeout,
			readerResult: readerResult{State: readerRunning, Run: newID(), Topic: readerSnippet(spec.Prompt, 160),
				Updated: time.Now(), Revision: readerRevision(ctx, s.Workdir)}}
		if q.Action == "create" || q.Action == "fork" {
			if q.Action == "fork" {
				if !found || current.State == readerArchived || source.State != readerCompleted || q.Seq <= 0 || source.Seq != q.Seq {
					return zero, false, fmt.Errorf("fork requires an owned completed reader boundary")
				}
				r.Source, r.ForkSeq = q.Ref, q.Seq
			} else if q.Ref != "" && q.Evidence == "" {
				return zero, false, fmt.Errorf("create cannot reuse a reference")
			}
			r.Child = session.SessionID("s_" + newID())
			r.Ref = newID()
		} else {
			if !found || current.State == readerArchived {
				return zero, false, fmt.Errorf("unknown or archived reader")
			}
			if current.State == readerRunning {
				return current, false, nil
			}
			if q.Action == "answer" {
				if current.State != readerWaiting || q.QuestionID != current.QuestionID || q.Run != current.Run {
					return zero, false, fmt.Errorf("reader question mismatch")
				}
			} else if current.State != readerCompleted {
				return zero, false, fmt.Errorf("reader cannot resume from %s", current.State)
			}
			r.Reused = true
			r.Ref, r.Child, r.Start = current.Ref, current.Child, current.Seq
		}
	}
	return r, true, nil
}

// The parent lock is held by the caller. Use a short try-lock on the
// child because a live owner is allowed to be waiting for the parent lock.
func (a *App) reconcileReader(ctx context.Context, locks readerLocker, s session.Session, r readerRecord) (readerRecord, error) {
	try, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancel()
	release, err := locks.LockReader(try, r.Child)
	if err == context.DeadlineExceeded && ctx.Err() == nil {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	defer release()
	log, err := a.store.Read(ctx, r.Child, 0)
	if err != nil {
		return r, err
	}
	if err := validateReaderLog(log, s); err != nil {
		return r, err
	}
	return a.recoverReaderReceipt(ctx, s.ID, r, log)
}

func validateReaderLog(log []event.Event, s session.Session) error {
	if len(log) == 0 {
		return nil
	}
	var created event.SessionCreatedData
	if log[0].Type != event.TypeSessionCreated || json.Unmarshal(log[0].Data, &created) != nil || created.Agent != readerAgent || created.Parent != string(s.ID) || created.Workdir != s.Workdir {
		return fmt.Errorf("reader ownership mismatch")
	}
	return nil
}

// Both locks are held. Only a matching, durable terminal receipt can settle
// a reservation. A prompt without one must never be replayed automatically.
func (a *App) recoverReaderReceipt(ctx context.Context, parent session.SessionID, r readerRecord, log []event.Event) (readerRecord, error) {
	for _, e := range log {
		if e.Type != event.TypeReaderRun || e.Seq <= r.Start {
			continue
		}
		var saved readerRecord
		if json.Unmarshal(e.Data, &saved) != nil || saved.Run != r.Run {
			continue
		}
		if saved.Owner != string(parent) || saved.Child != r.Child || saved.Ref != r.Ref || saved.Access != r.Access || saved.Digest != r.Digest || saved.Seq != e.Seq || saved.Start != r.Start || saved.Request != r.Request {
			return r, fmt.Errorf("reader receipt mismatch")
		}
		switch saved.State {
		case readerCompleted, readerWaiting, readerInterrupted:
			return saved, a.recordReader(ctx, parent, saved)
		default:
			return r, fmt.Errorf("invalid reader receipt state")
		}
	}
	if len(log) > 0 && log[len(log)-1].Seq > r.Start {
		r.State = readerInterrupted
		r.Updated = time.Now()
		return r, a.recordReader(ctx, parent, r)
	}
	return r, nil
}
