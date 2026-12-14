package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

var readerCredential = regexp.MustCompile(`(?i)("(?:api[_-]?key|access[_-]?token|token|secret|password)"\s*:\s*)"(?:[^"\\]|\\.)*"`)

func readerRedact(s string) string {
	return redactSecrets(readerCredential.ReplaceAllString(s, `${1}"[redacted]"`))
}

// Budget the encoded text so the outer report frame never cuts a JSON string.
func readerSnippet(s string, limit int) string {
	s = truncateContextBytes(readerRedact(s), limit)
	for i, r := range s {
		switch {
		case r < ' ' || r == '\u2028' || r == '\u2029':
			limit -= 6
		case r == '"' || r == '\\':
			limit -= 2
		default:
			limit--
		}
		if limit < 0 {
			return s[:i]
		}
	}
	return s
}

type readerSource struct {
	id       string
	seq      int64
	call     toolCallBrief
	result   *session.ToolResult
	observed time.Time
	raw      json.RawMessage
}

// Resolve each observation only within this run. A reused provider call ID
// from a previous turn must not bind a later result to an older request.
func readerSources(log []event.Event, r readerRecord) []readerSource {
	calls := map[string]*session.ToolCall{}
	var rows []readerSource
	for _, e := range log {
		if e.Seq <= r.Start || e.Seq >= r.Seq || e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		if c := d.Part.ToolCall; c != nil && d.Role == session.RoleAssistant && c.Parent == "" && c.CallID != "" && readOnlyTools[c.Name] {
			calls[c.CallID] = c
		}
		if v := d.Part.ToolResult; v != nil && d.Role == session.RoleTool {
			c := calls[v.CallID]
			if c == nil {
				continue
			}
			delete(calls, v.CallID)
			id := readerHash([]any{r.Child, r.Run, e.Seq, c, v})[:24]
			rows = append(rows, readerSource{id, e.Seq, toolCallBrief{name: c.Name, args: evidenceArgs(c.Name, c.Args)}, v, e.TS, c.Args})
		}
	}
	return rows
}

// Compare metadata only. Never replay the read or follow a path outside the
// workspace. A matching stamp cannot prove that file contents are unchanged.
func (src readerSource) fileStamp(workdir string) string {
	if src.call.name != "read" || src.result.IsError || src.observed.IsZero() {
		return ""
	}
	path := src.call.args
	if filepath.IsAbs(path) {
		rel, err := filepath.Rel(workdir, path)
		if err != nil {
			return ""
		}
		path = rel
	}
	if !filepath.IsLocal(path) {
		return ""
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return ""
	}
	defer root.Close()
	info, err := root.Stat(path)
	if os.IsNotExist(err) {
		return "missing"
	}
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if info.ModTime().After(src.observed) {
		return "modified"
	}
	return readerHash([]any{info.Size(), info.ModTime().UnixNano(), info.Mode()})
}

func readerEnvironment() string {
	return readerHash([]string{runtime.GOOS, runtime.GOARCH, runtime.Version(), os.Getenv("LANG"), os.Getenv("LC_ALL"), os.Getenv("TZ")})
}

func readerComparison(previous, current string) string {
	if previous == "" || current == "" {
		return "unknown"
	}
	if previous != current || current == "modified" || current == "missing" {
		return "changed"
	}
	return "match"
}

// Scope the check to the selected completed run. Do not copy paths, file
// contents, environment values or another reader's conclusions into the note.
func readerDrift(workdir string, previous readerRecord, log []event.Event) string {
	changed := 0
	for _, src := range readerSources(log, previous) {
		if stamp := previous.FileMetadata[src.id]; stamp != "" && readerComparison(stamp, src.fileStamp(workdir)) != "match" {
			changed++
		}
	}
	env := readerComparison(previous.Environment, readerEnvironment())
	if changed == 0 && env == "match" {
		return ""
	}
	return fmt.Sprintf("\n\nHistorical context: %d prior file observations changed or unavailable, runtime environment: %s. Recheck affected assumptions.", changed, env)
}

func (a *App) readerHistory(ctx context.Context, r readerRecord) ([]event.Event, error) {
	log, err := a.store.Read(ctx, r.Child, 0)
	if err != nil {
		return nil, err
	}
	for i, e := range log {
		if e.Seq != r.Seq || e.Type != event.TypeReaderRun {
			continue
		}
		var receipt readerRecord
		if json.Unmarshal(e.Data, &receipt) == nil && receipt.Child == r.Child && receipt.Owner == r.Owner && receipt.Run == r.Run && receipt.Digest == r.Digest && receipt.Seq == e.Seq {
			return log[:i], nil
		}
	}
	return nil, fmt.Errorf("reader: original boundary unavailable")
}

func readerBranch(r readerRecord, log []event.Event) (event.Event, error) {
	msgs := reconstruct(log)
	if len(msgs) == 0 || len(checkpointHistoryBoundary(msgs)) != len(msgs) {
		return event.Event{}, fmt.Errorf("incomplete reader history")
	}
	b, err := json.Marshal(event.CheckpointContextData{Messages: msgs, SourceSession: string(r.Child), Digest: readerHash(msgs)})
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{Type: event.TypeCheckpointContext, Actor: event.Actor{Kind: event.ActorSystem, ID: "reader"}, TS: time.Now(), Data: b}, nil
}

func (a *App) readerEvidence(ctx context.Context, s session.Session, r readerRecord, q port.ReaderRequest) (port.SpawnResult, error) {
	var zero port.SpawnResult
	if !slices.Contains(r.Evidence, q.Evidence) {
		return zero, fmt.Errorf("reader evidence not issued for run")
	}
	log, err := a.readerHistory(ctx, r)
	if err != nil {
		return zero, err
	}
	for _, src := range readerSources(log, r) {
		if src.id != q.Evidence {
			continue
		}
		raw := resultText(src.result.Content)
		lines := strings.Split(strings.TrimSuffix(readerRedact(raw), "\n"), "\n")
		start, end := q.First, q.Last
		if start == 0 {
			start = 1
		}
		if end == 0 {
			end = start + 19
		}
		if start < 1 || start > len(lines) || end < start {
			return zero, fmt.Errorf("invalid evidence range")
		}
		end = min(end, len(lines))
		part := strings.Join(lines[start-1:end], "\n")
		text := readerSnippet(part, 4096)
		end = start + strings.Count(text, "\n")
		status := "ok"
		if src.result.IsError {
			status = "error"
		}
		rev := readerRevision(ctx, s.Workdir)
		return readerReply(map[string]any{
			"run": r.Run, "ref": r.Ref, "evidence": src.id, "seq": src.seq, "call_id": readerSnippet(src.result.CallID, 256),
			"source": readerSnippet(evidenceLine(src.call, status, ""), 512), "observation": text, "failed": src.result.IsError,
			"first": start, "last": end, "total_lines": len(lines), "bytes": len(raw), "truncated": len(text) < len(part) || start > 1 || end < len(lines),
			"file_metadata":       readerComparison(r.FileMetadata[src.id], src.fileStamp(s.Workdir)),
			"runtime_environment": readerComparison(r.Environment, readerEnvironment()),
			"historical":          true, "observed_at": src.observed, "revision": r.Revision, "current_revision": rev, "same_revision": rev != "" && rev == r.Revision,
		})
	}
	return zero, fmt.Errorf("original reader evidence missing or changed")
}
