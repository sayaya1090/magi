package jsonl

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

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
	delete(s.seqs, id)
	s.dropCacheLocked(id)
	s.mu.Unlock()
	return release, nil
}
