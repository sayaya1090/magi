// Package jsonl implements port.Store as an append-only JSONL log per session,
// grouped by working directory (D6):
//
//	<root>/projects/<encoded-workdir>/<sessionID>.jsonl
//
// One line = one fact event. Transient (bus-only) events are rejected. The
// store assigns a per-session monotonically increasing seq starting at 1.
package jsonl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/sayaya1090/magi/internal/atomicfile"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// Store is a filesystem-backed, event-sourced store. Safe for concurrent use.
type Store struct {
	root      string
	listingMu sync.Mutex
	listing   map[string]listingEntry

	mu    sync.Mutex
	seqs  map[session.SessionID]int64         // last assigned seq per session
	paths map[session.SessionID]string        // sessionID -> file path
	cache map[session.SessionID][]event.Event // read-through cache: parsed log per session
	// read is how many BYTES of each log the cache reflects. The cache used to assume this
	// process was the only writer, which stopped being true the day magi could run as a daemon
	// with a separate viewer: the viewer parsed the log once and then served that snapshot
	// forever, so a browser watching a live run showed a transcript frozen at the moment it
	// connected. Observed exactly that way. Comparing this against the file size on each Read
	// turns "the only writer" into "the only writer I know of".
	read        map[session.SessionID]int64
	identity    map[session.SessionID]os.FileInfo
	readerViews map[session.SessionID]*readerView
	// used is the last-access tick of each cached session, and tick the counter that stamps it.
	// The cache is an LRU capped at cacheCap: without a bound it held the full parsed transcript of
	// every session this process ever read for its whole lifetime — and the loop re-reads its own
	// log every step, so every spawned child was warmed with its entire transcript and never
	// dropped. The active session is read (and written) constantly, so it keeps the top ticks and
	// stays warm; a session a viewer read once ages out and its next Read re-parses from the file,
	// which is the same cold path a never-read session already takes. used holds exactly the keys in
	// cache — every place that drops a cache entry drops its tick too — so it cannot grow past the
	// cap either. seqs and paths are NOT capped: they are one int64 / one short string per session,
	// and seq numbering must stay monotonic across a session's whole life.
	used map[session.SessionID]uint64
	tick uint64
}

// cacheCap bounds how many sessions' parsed logs the read-through cache holds at once. A few hundred
// is far more than are ever live together, and each eviction costs only a re-parse on the evicted
// session's next Read.
const cacheCap = 256

// New opens a Store and indexes log paths without reading their bodies.
// The first Append loads that session's last sequence before assigning new numbers.
func New(root string) (*Store, error) {
	s := &Store{
		root:        root,
		identity:    make(map[session.SessionID]os.FileInfo),
		readerViews: make(map[session.SessionID]*readerView),
		listing:     make(map[string]listingEntry),
		seqs:        make(map[session.SessionID]int64),
		paths:       make(map[session.SessionID]string),
		cache:       make(map[session.SessionID][]event.Event),
		read:        make(map[session.SessionID]int64),
		used:        make(map[session.SessionID]uint64),
	}
	if err := s.index(); err != nil {
		return nil, err
	}
	return s, nil
}

// projectsDir is the parent of all per-workdir directories.
func (s *Store) projectsDir() string { return filepath.Join(s.root, "projects") }

// index discovers paths only. Sequence counters are loaded on the first append to each log.
func (s *Store) index() error {
	base := s.projectsDir()
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(base, dir.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			sid := session.SessionID(strings.TrimSuffix(f.Name(), ".jsonl"))
			path := filepath.Join(base, dir.Name(), f.Name())
			s.paths[sid] = path
		}
	}
	return nil
}

// durableBoundary reports whether a batch carries an event the log must keep through a power cut:
// where a turn begins or ends, an error, a session created or moved, a person's verdict.
func durableBoundary(evs []event.Event) bool {
	for _, e := range evs {
		switch e.Type {
		case event.TypeReaderRun, event.TypeSessionCreated, event.TypePromptSubmitted, event.TypeTurnFinished, event.TypeError,
			event.TypePromptAbandoned, event.TypeSessionMoved, event.TypeToolResolved:
			return true
		}
	}
	return false
}

// syncFile forces a log file to stable storage. A var so tests can count it.
var syncFile = (*os.File).Sync

// Append assigns seq numbers, writes the events as JSONL, and returns the
// assigned seqs in order. All events must be fact (persistable) types.
func (s *Store) Append(ctx context.Context, sid session.SessionID, evs ...event.Event) ([]int64, error) {
	if len(evs) == 0 {
		return nil, nil
	}
	for _, e := range evs {
		if e.Type.IsTransient() {
			return nil, fmt.Errorf("jsonl: cannot persist transient event %q", e.Type)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.pathFor(sid, evs)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if _, loaded := s.seqs[sid]; !loaded {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		existing, err := readFile(path, 0)
		if err != nil {
			return nil, err
		}
		var last int64
		if len(existing) > 0 {
			last = existing[len(existing)-1].Seq
		}
		s.seqs[sid] = last
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	// Repair a torn final line: if the existing file does NOT end in a newline (a prior
	// write was interrupted/partial), a bare append would glue the new event onto the
	// broken line — and json.Unmarshal would then skip BOTH as one unparseable line,
	// silently losing this event. Write a separating newline first so the new event
	// lands on its own line (the torn line stays corrupt but is tolerated on read).
	if fi, statErr := f.Stat(); statErr == nil && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, rErr := f.ReadAt(last, fi.Size()-1); rErr == nil && last[0] != '\n' {
			if err := w.WriteByte('\n'); err != nil {
				return nil, err
			}
		}
	}
	seq := s.seqs[sid]
	out := make([]int64, len(evs))
	for i := range evs {
		seq++
		evs[i].Seq = seq
		evs[i].SessionID = sid
		line, err := json.Marshal(evs[i])
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(line); err != nil {
			return nil, err
		}
		if err := w.WriteByte('\n'); err != nil {
			return nil, err
		}
		out[i] = seq
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	// Every event reached the OS above (Flush), so a killed or crashed process loses nothing: the
	// kernel holds the bytes. Forcing them to the platter costs ~4ms on macOS (F_FULLFSYNC) and is
	// heavy on Windows; a step writes ~5 events. Only a power cut can drop unsynced bytes, so the
	// sync is paid where the record must outlive one: a turn's start and end, an error, a session
	// created or moved, and a person's verdict — not on every part of a step.
	if durableBoundary(evs) {
		if err := syncFile(f); err != nil {
			// Bytes may already be on disk but our in-memory state isn't updated — drop any
			// warm cache so the next Read re-derives truth from the file instead of serving a
			// stale view that silently omits the just-flushed events.
			s.dropCacheLocked(sid)
			return nil, err
		}
	}
	s.seqs[sid] = seq
	s.paths[sid] = path
	// Keep the read-through cache current so the next Read is a memory hit, not a re-parse.
	// Only when already loaded — an unread session stays lazy and loads on first Read
	// (the file, just written, is the source of truth either way).
	if c, ok := s.cache[sid]; ok {
		s.cache[sid] = append(c, evs...)
		// The cache now reflects the bytes just written, so the next Read must not treat them as
		// somebody else's tail and parse them a second time.
		if info, err := f.Stat(); err == nil {
			s.identity[sid] = info
			s.read[sid] = info.Size()
			s.warmCacheLocked(sid) // a write is an access — keep the active session at the top
		} else {
			s.dropCacheLocked(sid) // cannot say what the cache reflects — make the next Read reload
		}
	}
	return out, nil
}

// SyncLog forces one session's log to stable storage (port.LogSyncer). A session with no log yet has
// nothing to sync.
func (s *Store) SyncLog(ctx context.Context, sid session.SessionID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, ok := s.paths[sid]
	if !ok {
		if path, ok = s.locate(sid); !ok {
			return nil
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return syncFile(f)
}

// pathFor resolves the log file path for a session, deriving the workdir from a
// session.created event when the session is new.
func (s *Store) pathFor(sid session.SessionID, evs []event.Event) (string, error) {
	if p, ok := s.paths[sid]; ok {
		return p, nil
	}
	for _, e := range evs {
		if e.Type == event.TypeSessionCreated {
			var d event.SessionCreatedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return "", fmt.Errorf("jsonl: bad session.created data: %w", err)
			}
			// Project outranks Workdir for WHERE THE LOG LIVES. A child working in its own
			// temp clone still belongs to its parent's project; keyed by the clone path its
			// log would land in a directory ChildSessions never scans, and the child would
			// vanish from every view that lists a parent's children.
			if d.Project != "" {
				return s.sessionPath(d.Project, sid), nil
			}
			return s.sessionPath(d.Workdir, sid), nil
		}
	}
	return "", fmt.Errorf("jsonl: unknown session %q (first append must include session.created)", sid)
}

func (s *Store) sessionPath(workdir string, sid session.SessionID) string {
	return filepath.Join(s.projectsDir(), encodeWorkdir(workdir), string(sid)+".jsonl")
}

// Read returns events with Seq > fromSeq, in ascending seq order. Served from an
// in-memory cache (the parsed log) so the agent loop's per-step Read is a memory filter
// instead of a full-file JSON re-parse; the file is loaded once, lazily, on first access.
func (s *Store) Read(ctx context.Context, sid session.SessionID, fromSeq int64) ([]event.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	evs, err := s.logLocked(sid)
	if err != nil {
		return nil, err
	}
	if _, known := s.paths[sid]; !known {
		return nil, nil
	}
	return filterFrom(evs, fromSeq), nil
}

// logLocked returns borrowed storage. Do not expose its backing array.
func (s *Store) logLocked(sid session.SessionID) ([]event.Event, error) {
	path, known := s.paths[sid]
	if !known {
		// A session this process has never heard of is not necessarily a session that does not
		// exist: the index is built at New, and another process may have created the log since.
		// A viewer started before the daemon it is watching hits exactly this.
		var found bool
		if path, found = s.locate(sid); !found {
			return nil, nil
		}
		s.paths[sid] = path
	}
	evs, warm := s.cache[sid]

	// Stat BEFORE reading, never after: a file that grows between the read and the stat would
	// record an offset past events that were never parsed, and those events would be skipped for
	// good. Recording a size that is too SMALL only costs re-reading a few lines, which the seq
	// filter below then discards.
	info, statErr := os.Stat(path)
	var size int64
	if statErr == nil {
		size = info.Size()
	}
	prev := s.identity[sid]
	switch {
	case !warm || statErr != nil || prev == nil || !os.SameFile(prev, info) || size < s.read[sid] || (size == s.read[sid] && !prev.ModTime().Equal(info.ModTime())):
		delete(s.readerViews, sid)
		// Cold, unreadable, or shorter than what the cache holds — the last of those is a compact
		// or a rewind by another process, where the tail is not a tail of what we have.
		loaded, err := readFile(path, 0)
		if err != nil {
			return nil, err
		}
		s.cache[sid], s.read[sid] = loaded, size
		evs = loaded
	case size > s.read[sid]:
		tail, off, err := readFrom(path, s.read[sid])
		if err != nil {
			return nil, err
		}
		var last int64
		if len(evs) > 0 {
			last = evs[len(evs)-1].Seq
		}
		for _, e := range tail {
			// Only what is genuinely new. The offset is conservative by design (above), so a
			// re-read of already-cached lines is expected rather than exceptional.
			if e.Seq > last {
				evs = append(evs, e)
			}
		}
		s.cache[sid], s.read[sid] = evs, off
	}
	// A read is an access. Touch even the no-op case (size unchanged): the session is being looked
	// at, which is what should keep it warm and evict something colder instead. cache[sid] is set on
	// every branch that reaches here, so this both stamps it and holds the cache to its cap.
	s.identity[sid] = info
	s.warmCacheLocked(sid)
	return evs, nil
}

// dropCacheLocked forgets a session's cached log — its events, the byte offset they reflect, and its
// recency tick — together, so `used` never outlives `cache`. The caller MUST hold s.mu.
func (s *Store) dropCacheLocked(sid session.SessionID) {
	delete(s.identity, sid)
	delete(s.readerViews, sid)
	delete(s.cache, sid)
	delete(s.read, sid)
	delete(s.used, sid)
}

// warmCacheLocked marks a session as most-recently-used and, if the cache is now over cap, evicts the
// least-recently-used sessions until it fits. The just-touched session holds the top tick, so it is
// never the one evicted. The caller MUST hold s.mu and must have just populated s.cache[sid].
func (s *Store) warmCacheLocked(sid session.SessionID) {
	s.tick++
	s.used[sid] = s.tick
	for len(s.cache) > cacheCap {
		var oldest session.SessionID
		var oldestTick uint64
		first := true
		for id := range s.cache {
			t := s.used[id]
			if first || t < oldestTick {
				oldest, oldestTick, first = id, t, false
			}
		}
		s.dropCacheLocked(oldest)
	}
}

// locate finds a session's log on disk when the in-memory index has never seen it.
//
// ⚠ **Read, do not glob.** `filepath.Glob` takes the WHOLE path as a pattern, so the data directory
// standing in front of the `*` is a pattern too. A person whose path holds a `[` — an account name,
// a MAGI_DATA_DIR of their own choosing — gets a character class where they wrote a directory, and
// the answer is no match and no error. On Windows there is no escape for it either, because
// filepath disables escaping there.
//
// What that costs is exactly what this function is for. The index is built at New, so a viewer that
// started before the daemon it is watching reaches here for every session created since — and got
// back "no such log", which Read turns into `nil, nil`: an empty conversation rather than one it
// could not find. Measured 2026-09-11 with a data directory named `user[1]`: the log was written,
// the viewer read zero events, and nothing anywhere said why.
//
// ReadDir also makes the session id exact rather than a pattern, which is the same mistake one
// level in.
//
// index() next door already walks with ReadDir. This was the copy that did not.
func (s *Store) locate(sid session.SessionID) (string, bool) {
	base := s.projectsDir()
	dirs, err := os.ReadDir(base) // sorted, as Glob was — the first match stays the same one
	if err != nil {
		return "", false
	}
	name := string(sid) + ".jsonl"
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		path := filepath.Join(base, d.Name(), name)
		if fi, serr := os.Stat(path); serr == nil && !fi.IsDir() {
			return path, true
		}
	}
	return "", false
}

// readFrom parses the complete lines starting at byte offset off, and returns the offset just past
// the last one.
//
// Complete lines only. A log is appended to by another process, and a read that lands mid-write
// sees a line with no newline yet — parsing that would either drop the event (the bytes are past
// the offset next time and never re-read) or, worse, accept a truncated JSON object. Stopping at
// the last newline leaves the partial line for the next call, when the rest of it has arrived.
func readFrom(path string, off int64) ([]event.Event, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, off, nil
		}
		return nil, 0, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, 0, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return nil, off, nil // nothing complete yet
	}
	var evs []event.Event
	for _, line := range bytes.Split(b[:end], []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e event.Event
		// Same tolerance readFile has: a corrupt line is skipped, not fatal.
		if json.Unmarshal(line, &e) == nil {
			evs = append(evs, e)
		}
	}
	return evs, off + int64(end) + 1, nil
}

// filterFrom returns a fresh slice of the events with Seq > fromSeq (a copy, so a caller
// can never mutate the cache's backing array). Events are seq-ascending, so a binary
// search locates the cut. NOTE: the per-event Data (json.RawMessage) is shared with the
// cache and every other reader — callers MUST treat it as immutable.
func filterFrom(evs []event.Event, fromSeq int64) []event.Event {
	i := 0
	if fromSeq > 0 {
		i = sort.Search(len(evs), func(i int) bool { return evs[i].Seq > fromSeq })
	}
	out := make([]event.Event, len(evs)-i)
	copy(out, evs[i:])
	return out
}

func readFile(path string, fromSeq int64) ([]event.Event, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var evs []event.Event
	r := bufio.NewReader(f)
	for {
		line, skip, rErr := readLogLine(r)
		if !skip && len(line) > 0 {
			var e event.Event
			// Tolerate a corrupt or torn line — e.g. a partially-flushed final line read
			// concurrently with an in-flight Append, or on-disk corruption. Skipping it
			// keeps the store openable and resume/ListSessions working; failing the whole
			// read here would brick every session that shares the (one bad line) log.
			if json.Unmarshal(line, &e) == nil && e.Seq > fromSeq {
				evs = append(evs, e)
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				return evs, nil
			}
			return nil, rErr
		}
	}
}

// maxLogLineBytes bounds how large a single JSONL line we'll buffer while reading.
// Realistic events (a 10 MiB read escaped into JSON, a base64 image) stay well under
// it; a line past it is drained and skipped rather than buffered — so a degenerate or
// corrupt length can't OOM the process nor, via the old scanner's ErrTooLong, brick
// New()/resume for every session sharing the directory. A var (not const) only so
// tests can shrink it to exercise the skip path without writing 128 MiB.
var maxLogLineBytes = 128 << 20 // 128 MiB

// readLogLine reads one '\n'-terminated line, tolerating lines of any length: a line
// longer than maxLogLineBytes is drained to its newline and reported with skip=true
// (line nil) instead of being buffered or raising an error. The final line may return
// with err==io.EOF and no trailing newline.
func readLogLine(r *bufio.Reader) (line []byte, skip bool, err error) {
	for {
		chunk, e := r.ReadSlice('\n') // valid only until the next read; we copy below
		if !skip {
			if len(line)+len(chunk) > maxLogLineBytes {
				skip, line = true, nil // over budget: drop and keep draining to the newline
			} else {
				line = append(line, chunk...)
			}
		}
		if e == bufio.ErrBufferFull {
			continue // delimiter not yet reached; keep accumulating this line
		}
		if n := len(line); n > 0 && line[n-1] == '\n' {
			line = line[:n-1]
		}
		return line, skip, e
	}
}

// Compact rewrites the log so that all events with seq <= upToSeq are replaced
// by a single snapshot event, preserving events with seq > upToSeq. The original
// is kept alongside as "<file>.archive".
// A 2026-08-29 hunt note: production compaction does NOT come through here — App.compactNow
// appends a TypeCompaction FACT and leaves the log physically whole, which is what keeps every
// seq a transcript cursor might hold valid. This physical rewrite is the store honouring its own
// port contract (and its tests); a caller that starts using it must first reconcile it with the
// cursor promise in docs/CLIENTS ("the transcript cursor can be trusted").
func (s *Store) Compact(ctx context.Context, sid session.SessionID, upToSeq int64, snapshot event.Event) error {
	if snapshot.Type.IsTransient() {
		return fmt.Errorf("jsonl: snapshot cannot be a transient event")
	}
	// Compacting "up to 0" covers no events, and would stamp the snapshot with Seq 0 —
	// which Read(fromSeq=0) filters out (seqs start at 1), making the snapshot invisible
	// on replay. There is nothing to compact, so no-op.
	if upToSeq < 1 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	path, ok := s.paths[sid]
	if !ok {
		return fmt.Errorf("jsonl: unknown session %q", sid)
	}
	existing, err := readFile(path, 0)
	if err != nil {
		return err
	}

	if _, loaded := s.seqs[sid]; !loaded {
		var last int64
		if len(existing) > 0 {
			last = existing[len(existing)-1].Seq
		}
		s.seqs[sid] = last
	}
	snapshot.SessionID = sid
	if snapshot.Seq == 0 {
		snapshot.Seq = upToSeq
	}
	kept := []event.Event{snapshot}
	for _, e := range existing {
		if e.Seq > upToSeq {
			kept = append(kept, e)
		}
	}

	tmp := path + ".tmp"
	if err := writeAll(tmp, kept); err != nil {
		return err
	}
	if err := archiveThenReplace(path, tmp, path+".archive"); err != nil {
		return err
	}
	s.dropCacheLocked(sid) // log rewritten — drop the stale cache; next Read reloads it
	return nil
}

// archiveThenReplace swaps a rewritten log into place without ever leaving the session's path
// missing.
//
// It used to be two renames: the original moved aside to the archive name, then the replacement
// moved in. Between them the session has no file at all, and that state is not loud — measured,
// a fresh Read of it returns 0 events with a nil error and ListSessions returns 0 sessions with a
// nil error. The session reads as one that never existed, with its whole history sitting one
// filename away. A process killed at that instant is not exotic here: compaction runs mid-turn,
// and mid-turn is when a wall clock or an operator ends a run.
//
// A hard link gives the archive its own name while the path still points at the same bytes, so
// the only move left is the atomic one that replaces it. Filesystems that cannot link fall back
// to the old sequence — the window returns, which is still better than refusing to compact.
func archiveThenReplace(path, tmp, archive string) error {
	_ = os.Remove(archive) // Link refuses an existing target; the archive is overwritten by design
	if err := os.Link(path, archive); err != nil {
		if rerr := os.Rename(path, archive); rerr != nil {
			return rerr
		}
	}
	// Read by anything following this conversation, so the same replace rule applies — see
	// atomicfile.Replace for why Windows needs more than a rename.
	return atomicfile.Replace(tmp, path)
}

func writeAll(path string, evs []event.Event) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, e := range evs {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return f.Sync()
}

// Truncate rewrites the log keeping only events with seq <= upToSeq (rewind),
// archiving the original to "<file>.rewind". The in-memory seq counter is reset
// so subsequent appends continue from upToSeq.
func (s *Store) Truncate(ctx context.Context, sid session.SessionID, upToSeq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, ok := s.paths[sid]
	if !ok {
		return fmt.Errorf("jsonl: unknown session %q", sid)
	}
	existing, err := readFile(path, 0)
	if err != nil {
		return err
	}
	kept := make([]event.Event, 0, len(existing))
	var last int64
	for _, e := range existing {
		if e.Seq <= upToSeq {
			kept = append(kept, e)
			if e.Seq > last {
				last = e.Seq
			}
		}
	}
	tmp := path + ".tmp"
	if err := writeAll(tmp, kept); err != nil {
		return err
	}
	if err := archiveThenReplace(path, tmp, path+".rewind"); err != nil {
		return err
	}
	s.seqs[sid] = last
	s.dropCacheLocked(sid) // log rewritten — drop the stale cache; next Read reloads it
	return nil
}

// AllSessions reads only session.created headers for recovery topology, including
// cloned children. Titles and last activity are intentionally absent.
func (s *Store) AllSessions(ctx context.Context, workdir string) ([]session.SessionMeta, error) {
	dir := filepath.Join(s.projectsDir(), encodeWorkdir(workdir))
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var metas []session.SessionMeta
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
			continue
		}
		m, ok, err := recoveryHeader(filepath.Join(dir, f.Name()), workdir)
		if err != nil {
			return nil, err
		}
		if ok {
			metas = append(metas, m)
		}
	}
	return metas, nil
}

func recoveryHeader(path, project string) (session.SessionMeta, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return session.SessionMeta{}, false, err
	}
	defer f.Close()
	line, skip, err := readLogLine(bufio.NewReader(f))
	if err != nil && err != io.EOF {
		return session.SessionMeta{}, false, err
	}
	var e event.Event
	var d event.SessionCreatedData
	if skip || json.Unmarshal(line, &e) != nil || e.Type != event.TypeSessionCreated || json.Unmarshal(e.Data, &d) != nil {
		return session.SessionMeta{}, false, fmt.Errorf("invalid session header: %s", filepath.Base(path))
	}
	owner := d.Project
	if owner == "" {
		owner = d.Workdir
	}
	if owner != "" && owner != project {
		return session.SessionMeta{}, false, nil
	}
	return session.SessionMeta{ID: session.SessionID(strings.TrimSuffix(filepath.Base(path), ".jsonl")),
		Workdir: d.Workdir, Parent: d.Parent, Created: e.TS}, true, nil
}

// ListSessions returns metadata for top-level (non-subagent) sessions under
// workdir, newest first.
func (s *Store) ListSessions(ctx context.Context, workdir string) ([]session.SessionMeta, error) {
	all, err := s.scanSessions(ctx, workdir)
	if err != nil {
		return nil, err
	}
	metas := all[:0]
	for _, m := range all {
		if m.Parent == "" { // top-level only; subagents are listed via ChildSessions
			metas = append(metas, m)
		}
	}
	return metas, nil
}

// ChildSessions returns the subagent (child) sessions spawned by parentID, newest
// first — used to restore a parent's subagent panes on resume.
func (s *Store) ChildSessions(ctx context.Context, workdir, parentID string) ([]session.SessionMeta, error) {
	all, err := s.scanSessions(ctx, workdir)
	if err != nil {
		return nil, err
	}
	var out []session.SessionMeta
	for _, m := range all {
		if m.Parent == parentID {
			out = append(out, m)
		}
	}
	return out, nil
}

// scanSessions reads metadata for every session file under workdir, newest first.
type listingEntry struct {
	info os.FileInfo
	meta session.SessionMeta
}

func (s *Store) scanSessions(ctx context.Context, workdir string) ([]session.SessionMeta, error) {
	s.listingMu.Lock()
	defer s.listingMu.Unlock()
	dir := filepath.Join(s.projectsDir(), encodeWorkdir(workdir))
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var metas []session.SessionMeta
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
			continue
		}
		sid := session.SessionID(strings.TrimSuffix(f.Name(), ".jsonl"))
		path := filepath.Join(dir, f.Name())
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		key := workdir + "\x00" + path
		if cached, ok := s.listing[key]; ok && os.SameFile(info, cached.info) && info.Size() == cached.info.Size() && info.ModTime().Equal(cached.info.ModTime()) && listingIdentity(info) == listingIdentity(cached.info) {
			m := cached.meta
			m.Labels = append([]string(nil), m.Labels...)
			metas = append(metas, m)
			continue
		}
		if m, ok := s.loadListing(key, workdir, sid, info); ok {
			if len(s.listing) >= 4096 {
				clear(s.listing)
			}
			cached := m
			cached.Labels = append([]string(nil), m.Labels...)
			s.listing[key] = listingEntry{info: info, meta: cached}
			metas = append(metas, m)
			continue
		}
		evs, err := readFile(path, 0)
		if err != nil {
			return nil, err
		}
		if len(evs) == 0 {
			continue
		}
		m := session.SessionMeta{ID: sid, Workdir: workdir}
		m.Created = evs[0].TS
		m.LastActivity = evs[len(evs)-1].TS
		m.Title = firstPromptSummary(evs)
		// The LAST set wins. Each event carries the whole set, so the newest is the answer and
		// there is nothing to fold — and this loop is already walking every event for the title.
		//
		// The model is read the same way and for a sharper reason: session.created below says what
		// the session was OPENED with, and a model can be changed mid-life. A reader that stopped
		// at the created event reported the old name for ever — the console's model menu snapped
		// back to it after every successful change, because the value it repaints from could not
		// have moved.
		// Two answers from one backward walk, and it stops when it has BOTH — breaking on the
		// first (a newest labels.changed that happens to sit above the newest model.changed) would
		// leave the other unread, which is the shape of bug this pass is fixing rather than adding.
		labelled := false
		for i := len(evs) - 1; i >= 0 && !(labelled && m.Model != ""); i-- {
			switch evs[i].Type {
			case event.TypeModelChanged:
				if m.Model != "" {
					continue
				}
				var md event.ModelChangedData
				if json.Unmarshal(evs[i].Data, &md) == nil && md.Model != "" {
					m.Model = md.Model
				}
			case event.TypeLabelsChanged:
				if labelled {
					continue
				}
				var ld event.LabelsChangedData
				if json.Unmarshal(evs[i].Data, &ld) == nil {
					m.Labels = ld.Labels
				}
				labelled = true
			}
		}
		if evs[0].Type == event.TypeSessionCreated {
			// Who opened it, off the envelope the loop below is already reading. Carried because a
			// list of past work should say which of it a person asked for and which ran unattended.
			m.Origin = evs[0].Actor.ID
			var d event.SessionCreatedData
			if json.Unmarshal(evs[0].Data, &d) == nil {
				// The directory this scan reads can hold another project's sessions: encodeWorkdir
				// maps '/' and '-' (and space, and every other non-word rune) to the same byte, so
				// /x/a-b and /x/a/b resolve to one directory. Trust the workdir the session RECORDED,
				// not the one that named the directory — skip a session that belongs to a different
				// workdir, so ListSessions/ChildSessions never relabel one project's work as another's.
				// A session that recorded a Project belongs to THAT: its workdir is somewhere else
				// on purpose (a child's own clone), and comparing against it would evict the child
				// from the very directory the Project routing filed it under.
				owner := d.Workdir
				if d.Project != "" {
					owner = d.Project
				}
				if owner != "" && owner != workdir {
					continue
				}
				if d.Workdir != "" {
					m.Workdir = d.Workdir
				}
				m.Agent = d.Agent
				m.Parent = d.Parent
				m.For = d.For
				// Only when nothing later said otherwise: a model.changed found above is the
				// session's model NOW, and this is the one it started on.
				if m.Model == "" {
					m.Model = d.Model.Model
				}
			}
		}
		if len(s.listing) >= 4096 {
			clear(s.listing)
		}
		if err := s.saveListing(key, workdir, info, m); err != nil {
			// The cache is disposable; the parsed log remains authoritative for this result.
			// Do not hide this session just because its acceleration file is unwritable.
			slog.Debug("session listing cache write failed", "error", err)
		}
		cached := m
		cached.Labels = append([]string(nil), m.Labels...)
		s.listing[key] = listingEntry{info: info, meta: cached}
		metas = append(metas, m)
	}
	sort.Slice(metas, func(i, j int) bool {
		if metas[i].Created.Equal(metas[j].Created) {
			return metas[i].ID > metas[j].ID
		}
		return metas[i].Created.After(metas[j].Created)
	})
	return metas, nil
}

// firstPromptSummary extracts a one-line summary from the first user prompt in a
// session, for display in the resume picker. Empty if none found.
func firstPromptSummary(evs []event.Event) string {
	for _, e := range evs {
		if e.Type != event.TypePromptSubmitted {
			continue
		}
		var d event.PromptSubmittedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		for _, p := range d.Parts {
			if p.Kind != session.PartText {
				continue
			}
			s := strings.TrimSpace(p.Text)
			if s == "" {
				continue
			}
			// Collapse to a single line.
			s = strings.Join(strings.Fields(s), " ")
			r := []rune(s)
			if len(r) > 80 {
				s = string(r[:80]) + "…"
			}
			return s
		}
	}
	return ""
}

// encodeWorkdir maps an absolute workdir to a deterministic, filesystem-safe
// directory name (e.g. /Users/x/proj -> -Users-x-proj).
func encodeWorkdir(workdir string) string {
	var b strings.Builder
	for _, r := range workdir {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	enc := b.String()
	if enc == "" {
		enc = "-"
	}
	return enc
}
