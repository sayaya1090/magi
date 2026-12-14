package jsonl

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/filelock"
)

// LockReader serializes reservation updates and child runs across processes.
// A previous holder may have appended through another Store instance.
func (s *Store) LockReader(ctx context.Context, id session.SessionID) (func(), error) {
	dir := filepath.Join(s.root, "reader-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	release, err := filelock.Acquire(ctx, filepath.Join(dir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte(id)))))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Refresh both the parsed tail and the append cursor while fenced.
	log, err := s.logLocked(id)
	if err != nil {
		release()
		return nil, err
	}
	if len(log) > 0 {
		s.seqs[id] = log[len(log)-1].Seq
	} else {
		delete(s.seqs, id)
	}
	return release, nil
}

// readerView is lazy and shares the parsed log's eviction and reset boundaries.
type readerView struct {
	offset  int
	user    string
	records []event.Event
}

func (s *Store) ReaderFacts(id session.SessionID) (string, []event.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	log, err := s.logLocked(id)
	if err != nil || len(log) == 0 {
		return "", nil, err
	}
	v := s.readerViews[id]
	if v == nil {
		v = &readerView{}
		s.readerViews[id] = v
	}
	for _, e := range log[v.offset:] {
		switch e.Type {
		case event.TypePromptSubmitted:
			if e.Actor.Kind == event.ActorUser {
				v.user = e.Actor.ID
			}
		case event.TypeReaderRun:
			v.records = append(v.records, e)
		}
	}
	v.offset = len(log)
	return v.user, append([]event.Event(nil), v.records...), nil
}
