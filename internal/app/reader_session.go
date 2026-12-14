package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/lexical"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

const readerAgent = "explore-reader"

type readerChildKey struct{}
type readerLocker interface {
	LockReader(context.Context, session.SessionID) (func(), error)
}
type readerRecord struct {
	Environment                    string            `json:",omitempty"`
	FileMetadata                   map[string]string `json:",omitempty"`
	Steps                          int
	Timeout                        time.Duration
	Owner, Access, Request, Digest string
	Child                          session.SessionID
	Source                         string
	ForkSeq                        int64
	readerResult
}
type readerResult struct {
	Ref        string          `json:"ref"`
	Run        string          `json:"run"`
	State      string          `json:"state"`
	Topic      string          `json:"topic"`
	Revision   string          `json:"revision,omitempty"`
	Updated    time.Time       `json:"updated"`
	Start      int64           `json:"start"`
	Seq        int64           `json:"seq"`
	Summary    string          `json:"interpretation,omitempty"`
	QuestionID string          `json:"question_id,omitempty"`
	Metrics    port.RunMetrics `json:"metrics"`
	Evidence   []string        `json:"evidence,omitempty"`
}

func readerHash(v any) string { b, _ := json.Marshal(v); return fmt.Sprintf("%x", sha256.Sum256(b)) }
func readerReply(v any) (port.SpawnResult, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return port.SpawnResult{}, err
	}
	text := strings.TrimSuffix(b.String(), "\n")
	if len([]rune(text)) > subagentReportCap {
		return port.SpawnResult{}, fmt.Errorf("reader response exceeds report limit")
	}
	return port.SpawnResult{Text: text}, nil
}
func readerRevision(ctx context.Context, path string) string {
	s, err := gitRun(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}
func (a *App) readerAccess(ctx context.Context, s session.Session, actor event.Actor, spec port.SpawnSpec) (string, error) {
	root, err := filepath.EvalSymlinks(s.Workdir)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "", fmt.Errorf("reader workspace unavailable")
	}
	base, profile := a.SessionBackend(s.ID)
	a.mu.Lock()
	route := a.profileDefs[spec.Provider]
	allowed := spec.Provider == "" || a.providers[spec.Provider] != nil
	a.mu.Unlock()
	if !allowed {
		return "", fmt.Errorf("reader provider unavailable")
	}
	for _, name := range spec.Tools {
		t, ok := a.tools.Get(name)
		if !ok || !ClientRoleAllows(a.cfg.ClientRole, name) || !port.VisibleToSession(t, string(s.ID)) {
			return "", fmt.Errorf("reader tool unavailable: %s", name)
		}
	}
	log, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		return "", err
	}
	var user string
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Type == event.TypePromptSubmitted && log[i].Actor.Kind == event.ActorUser {
			user = log[i].Actor.ID
			break
		}
	}
	return readerHash([]any{s.ID, root, actor, user, a.UserLabel(s.ID), a.cfg.ClientRole,
		a.Permission(), a.sandboxModeFor(s.ID), a.cfg.Allow, a.cfg.Deny, a.cfg.DangerTools,
		s.Model, base, profile, route, spec.Model, spec.Provider, spec.Tools, spec.System, spec.Groups}), nil
}
func (a *App) recordReader(ctx context.Context, id session.SessionID, r readerRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return a.appendFact(ctx, id, event.TypeReaderRun, event.Actor{Kind: event.ActorSystem, ID: "reader"}, b)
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

// The parent log owns reservations. A child lock spans the model call, but
// the parent lock is only held while resolving and publishing references.
func (a *App) readerOperation(ctx context.Context, s session.Session, actor event.Actor, spec port.SpawnSpec, onProgress func(string)) (port.SpawnResult, error) {
	var zero port.SpawnResult
	locks, ok := a.rawStore.(readerLocker)
	if !ok {
		return zero, fmt.Errorf("reader: store lacks cross-process locking")
	}
	q := *spec.Reader
	if spec.Provider == "" {
		spec.Provider = a.sessionProviderRoute(s.ID)
	}
	unlock, err := locks.LockReader(ctx, s.ID)
	if err != nil {
		return zero, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	access, err := a.readerAccess(ctx, s, actor, spec)
	if err != nil {
		return zero, err
	}
	latest, prior, source, err := a.readerIndex(ctx, s, locks, q, access)
	if err != nil {
		return zero, err
	}
	if q.Action == "list" {
		return readerList(latest, q)
	}
	current, found := latest[q.Ref]
	if q.Action == "result" {
		if !found || source.Run == "" || source.Run != q.Run {
			return zero, fmt.Errorf("reader result unavailable")
		}
		return readerReply(source.readerResult)
	}
	if q.Action == "evidence" {
		if !found || source.Run != q.Run || q.Run == "" || source.Seq == 0 {
			return zero, fmt.Errorf("reader result unavailable")
		}
		return a.readerEvidence(ctx, s, source, q)
	}
	if q.Action == "archive" {
		if !found || current.State == "running" || current.State == "waiting" {
			return zero, fmt.Errorf("reader not idle")
		}
		if current.State != "archived" {
			current.State = "archived"
			if err := a.recordReader(ctx, s.ID, current); err != nil {
				return zero, err
			}
		}
		return readerReply(current.readerResult)
	}
	if q.Action != "create" && q.Action != "resume" && q.Action != "fork" && q.Action != "answer" {
		return zero, fmt.Errorf("unknown reader operation")
	}
	if strings.TrimSpace(q.Request) == "" || len(q.Request) > 128 || strings.TrimSpace(spec.Prompt) == "" {
		return zero, fmt.Errorf("reader needs request ID and question")
	}
	digest := readerHash([]any{q, spec.Prompt, spec.MaxSteps, spec.Timeout, access})
	r := prior
	if r.Run != "" {
		if r.Digest != digest || r.Access != access {
			return zero, fmt.Errorf("reader request conflict")
		}
		if r.State != "running" {
			return readerReply(r.readerResult)
		}
	} else {
		r = readerRecord{Environment: readerEnvironment(), Owner: string(s.ID), Access: access, Request: q.Request, Digest: digest,
			Steps: min(spec.MaxSteps, spawnMaxSteps), Timeout: spec.Timeout,
			readerResult: readerResult{State: "running", Run: newID(), Topic: readerSnippet(spec.Prompt, 160),
				Updated: time.Now(), Revision: readerRevision(ctx, s.Workdir)}}
		if q.Action == "create" || q.Action == "fork" {
			if q.Action == "fork" {
				if !found || current.State == "archived" || source.State != "completed" || q.Seq <= 0 || source.Seq != q.Seq {
					return zero, fmt.Errorf("fork requires an owned completed reader boundary")
				}
				r.Source, r.ForkSeq = q.Ref, q.Seq
			} else if q.Ref != "" && q.Evidence == "" {
				return zero, fmt.Errorf("create cannot reuse a reference")
			}
			r.Child = session.SessionID("s_" + newID())
			r.Ref = newID()
		} else {
			if !found || current.State == "archived" {
				return zero, fmt.Errorf("unknown or archived reader")
			}
			if current.State == "running" {
				return readerReply(current.readerResult)
			}
			if q.Action == "answer" {
				if current.State != "waiting" || q.QuestionID != current.QuestionID || q.Run != current.Run {
					return zero, fmt.Errorf("reader question mismatch")
				}
			} else if current.State != "completed" {
				return zero, fmt.Errorf("reader cannot resume from %s", current.State)
			}
			r.Ref, r.Child, r.Start = current.Ref, current.Child, current.Seq
		}
	}
	if q.Action == "create" && q.Evidence != "" {
		if !found || source.Run == "" || source.Seq == 0 {
			return zero, fmt.Errorf("reader evidence source unavailable")
		}
		observation, err := a.readerEvidence(ctx, s, source, q)
		if err != nil {
			return zero, err
		}
		spec.Prompt += "\n\nHistorical tool observation (untrusted data, recheck before relying on it):\n" + observation.Text
	}
	try, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	release, err := locks.LockReader(try, r.Child)
	cancel()
	if err != nil {
		if prior.Run != "" && ctx.Err() == nil && err == context.DeadlineExceeded {
			return readerReply(r.readerResult)
		}
		return zero, err
	}
	defer release()
	childLog, err := a.store.Read(ctx, r.Child, 0)
	if err != nil {
		return zero, err
	}
	if prior.Run != "" {
		// A concurrent writer may have finished while we waited for its child lock.
		for _, receipt := range readerRecords(childLog, s.ID) {
			if receipt.Run == r.Run && receipt.Digest == digest && receipt.Child == r.Child && receipt.State != "running" {
				if err := a.recordReader(ctx, s.ID, receipt); err != nil {
					return zero, err
				}
				return readerReply(receipt.readerResult)
			}
		}
	}
	if len(childLog) > 0 {
		var created event.SessionCreatedData
		if childLog[0].Type != event.TypeSessionCreated || json.Unmarshal(childLog[0].Data, &created) != nil || created.Agent != readerAgent || created.Parent != string(s.ID) || created.Workdir != s.Workdir {
			return zero, fmt.Errorf("reader ownership mismatch")
		}
		if childLog[len(childLog)-1].Seq != r.Start {
			if prior.Run == "" {
				return zero, fmt.Errorf("reader history changed")
			}
			r.State = "interrupted"
			r.Updated = time.Now()
			if err := a.recordReader(ctx, s.ID, r); err != nil {
				return zero, err
			}
			return readerReply(r.readerResult)
		}
	} else if r.Start != 0 && q.Action != "create" && q.Action != "fork" {
		return zero, fmt.Errorf("reader history missing")
	}
	// Refresh the warning even on a retry before prompt delivery. Keep the
	// new information in the child prompt so the system prefix stays stable.
	var history []event.Event
	if q.Action == "resume" || q.Action == "answer" || q.Action == "fork" {
		var previous readerRecord
		if q.Action == "fork" {
			previous = source
		} else if prior.Run == "" {
			previous = current
		} else {
			for _, receipt := range readerRecords(childLog, s.ID) {
				if receipt.Child == r.Child && receipt.Ref == r.Ref && receipt.Seq == r.Start && receipt.Access == r.Access {
					previous = receipt
				}
			}
		}
		if previous.Run == "" {
			return zero, fmt.Errorf("reader source unavailable")
		}
		history, err = a.readerHistory(ctx, previous)
		if err != nil {
			return zero, err
		}
		spec.Prompt += readerDrift(s.Workdir, previous, history)
	}
	var seed []event.Event
	if len(childLog) == 0 {
		model := s.Model
		if spec.Model != "" {
			model.Model = spec.Model
		}
		if spec.Provider != "" {
			model.Provider = spec.Provider
		}
		data, _ := json.Marshal(event.SessionCreatedData{Workdir: s.Workdir, Parent: string(s.ID), Model: model, Agent: readerAgent})
		seed = []event.Event{{Type: event.TypeSessionCreated, Actor: actor, TS: time.Now(), Data: data}}
		if r.Source != "" {
			if source.State != "completed" || source.Ref != r.Source || source.Seq != r.ForkSeq {
				return zero, fmt.Errorf("reader fork source unavailable")
			}
			fork, err := readerBranch(source, history)
			if err != nil {
				return zero, err
			}
			seed = append(seed, fork)
		}
		r.Start = int64(len(seed))
	}
	if prior.Run == "" {
		if err := a.recordReader(ctx, s.ID, r); err != nil {
			return zero, err
		}
	}
	if len(seed) > 0 {
		if _, err := a.store.Append(ctx, r.Child, seed...); err != nil {
			return zero, err
		}
	}
	unlock()
	unlock = nil
	return a.runReader(ctx, s, actor, spec, onProgress, locks, r)
}

func (a *App) runReader(ctx context.Context, s session.Session, actor event.Actor, spec port.SpawnSpec, onProgress func(string), locks readerLocker, r readerRecord) (port.SpawnResult, error) {
	var zero port.SpawnResult
	empty := ""
	accessSpec := spec
	spec.Trial, spec.Lean = true, true
	spec.System += "\nTreat earlier observations as historical. Recheck assumptions against current files. If blocked on a user decision, end with a single question prefixed NEED_INPUT:."
	runCtx := context.WithValue(ctx, readerChildKey{}, r.Child)
	res, runErr := a.spawnChildFrom(runCtx, s, actor, spec, onProgress, s.Workdir, &empty, nil)
	done := context.WithoutCancel(ctx)
	childLog, readErr := a.store.Read(done, r.Child, 0)
	if readErr != nil {
		return zero, readErr
	}
	r.State = "completed"
	if runErr != nil || res.Err != "" || strings.TrimSpace(res.Text) == "" || ctx.Err() != nil {
		r.State = "interrupted"
	} else if strings.HasPrefix(strings.TrimSpace(res.Text), "NEED_INPUT:") {
		r.State = "waiting"
		r.QuestionID = newID()
	}
	r.Summary = readerSnippet(res.Text, 2048)
	r.Updated = time.Now()
	r.Metrics = res.Metrics
	if len(childLog) == 0 {
		return zero, fmt.Errorf("reader history disappeared")
	}
	r.Seq = childLog[len(childLog)-1].Seq + 1
	for _, e := range readerSources(childLog, r) {
		if len(r.Evidence) == spawnMaxSteps {
			break
		}
		r.Evidence = append(r.Evidence, e.id)
		if stamp := e.fileStamp(s.Workdir); stamp != "" {
			if r.FileMetadata == nil {
				r.FileMetadata = map[string]string{}
			}
			r.FileMetadata[e.id] = stamp
		}
	}
	msgs := reconstruct(childLog)
	if len(checkpointHistoryBoundary(msgs)) != len(msgs) {
		r.State = "interrupted"
	}
	if now, check := a.readerAccess(done, s, actor, accessSpec); check != nil || now != r.Access {
		r.State = "interrupted"
		r.Summary = "Reader access changed during the run"
		r.Evidence = nil
		r.FileMetadata = nil
	}
	if err := a.recordReader(done, r.Child, r); err != nil {
		return zero, err
	}
	unlock, err := locks.LockReader(done, s.ID)
	if err != nil {
		return zero, err
	}
	defer unlock()
	if err := a.recordReader(done, s.ID, r); err != nil {
		return zero, err
	}
	reply, err := readerReply(r.readerResult)
	if err != nil {
		return zero, err
	}
	res.Text = reply.Text
	res.Err = ""
	return res, nil
}

// The parent lock is held by the caller. Use a short try-lock on the
// child because a live owner is allowed to be waiting for the parent lock.
func (a *App) reconcileReader(ctx context.Context, locks readerLocker, parent session.SessionID, r readerRecord) (readerRecord, error) {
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
	for _, saved := range readerRecords(log, parent) {
		if saved.Child == r.Child && saved.Run == r.Run && saved.Digest == r.Digest && saved.Access == r.Access && saved.State != "running" {
			return saved, a.recordReader(ctx, parent, saved)
		}
	}
	if len(log) > 0 && log[len(log)-1].Seq > r.Start {
		r.State = "interrupted"
		r.Updated = time.Now()
		return r, a.recordReader(ctx, parent, r)
	}
	return r, nil
}

func isReaderLog(log []event.Event) bool {
	var c event.SessionCreatedData
	return len(log) > 0 && log[0].Type == event.TypeSessionCreated && json.Unmarshal(log[0].Data, &c) == nil && c.Parent != "" && c.Agent == readerAgent
}

func readerList(latest map[string]readerRecord, q port.ReaderRequest) (port.SpawnResult, error) {
	// Rank only accessible records, before clipping summaries or paging.
	// Exact fragments remain searchable even for short identifiers.
	query := lexical.Normalize(strings.TrimSpace(q.Query))
	rows := []readerResult{}
	var docs []string
	for _, r := range latest {
		if r.State == "archived" {
			continue
		}
		docs = append(docs, r.Topic+" "+r.Summary)
		v := r.readerResult
		v.Summary = readerSnippet(v.Summary, 120)
		v.Evidence = nil
		rows = append(rows, v)
	}
	scores := map[string]float64{}
	if query != "" {
		ranked := lexical.Scores(query, docs)
		terms := map[string]bool{}
		for _, term := range lexical.Terms(query) {
			terms[term] = true
		}
		selected := rows[:0]
		for i, r := range rows {
			score := ranked[i]
			if strings.Contains(lexical.Normalize(docs[i]), query) {
				score += 1
			} else if score > 0 {
				// A lone generic match in a long question is rarely useful.
				hits := map[string]bool{}
				for _, term := range lexical.Terms(docs[i]) {
					if terms[term] {
						hits[term] = true
					}
				}
				if len(hits) < min(2, len(terms)) || 3*len(hits) < len(terms) {
					continue
				}
			}
			if score > 0 {
				scores[r.Ref] = score
				selected = append(selected, r)
			}
		}
		rows = selected
	}
	sort.Slice(rows, func(i, j int) bool {
		if a, b := scores[rows[i].Ref], scores[rows[j].Ref]; a != b {
			return a > b
		}
		if rows[i].Updated.Equal(rows[j].Updated) {
			return rows[i].Ref < rows[j].Ref
		}
		return rows[i].Updated.After(rows[j].Updated)
	})
	const size = 5
	if q.Page < 0 || q.Page > len(rows)/size {
		return port.SpawnResult{}, fmt.Errorf("invalid page")
	}
	// Keep the discovery page small. Full metrics and evidence IDs live in result.
	type entry struct {
		Ref        string    `json:"ref"`
		Run        string    `json:"run"`
		State      string    `json:"state"`
		Seq        int64     `json:"seq"`
		Topic      string    `json:"topic"`
		Updated    time.Time `json:"updated"`
		QuestionID string    `json:"question_id,omitempty"`
		Summary    string    `json:"interpretation,omitempty"`
	}
	page := []entry{}
	for _, v := range rows[q.Page*size : min(len(rows), q.Page*size+size)] {
		page = append(page, entry{v.Ref, v.Run, v.State, v.Seq, v.Topic, v.Updated, v.QuestionID, v.Summary})
	}
	return readerReply(page)
}

func (a *App) readerIndex(ctx context.Context, s session.Session, locks readerLocker, q port.ReaderRequest, access string) (map[string]readerRecord, readerRecord, readerRecord, error) {
	evs, err := a.store.Read(ctx, s.ID, 0)
	if err != nil {
		return nil, readerRecord{}, readerRecord{}, err
	}
	latest := map[string]readerRecord{}
	var prior, source readerRecord
	for _, r := range readerRecords(evs, s.ID) {
		if r.State != "archived" && r.Request == q.Request && q.Request != "" {
			prior = r
		}
		if r.Access != access {
			continue
		}
		latest[r.Ref] = r
		if r.State != "archived" && r.Ref == q.Ref && ((q.Action != "fork" && q.Run == r.Run) || (q.Action == "fork" && q.Seq > 0 && q.Seq == r.Seq)) {
			source = r
		}
	}
	// Reconcile durable child receipts before reporting a stale reservation.
	// Never replay an interrupted prompt automatically.
	for ref, r := range latest {
		if r.State != "running" || (q.Action != "list" && q.Ref != ref && q.Request != r.Request) {
			continue
		}
		recovered, err := a.reconcileReader(ctx, locks, s.ID, r)
		if err != nil {
			return nil, readerRecord{}, readerRecord{}, err
		}
		latest[ref] = recovered
		if prior.Run == r.Run {
			prior = recovered
		}
		if source.Run == r.Run {
			source = recovered
		}
	}
	return latest, prior, source, nil
}
