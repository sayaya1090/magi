package app

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/port"
)

type readerTrace struct {
	parent, question string
	start            time.Time
	record           readerRecord
	reads            map[string]int
}

// Only compare completed, read-only child work. Never replay commands, emit
// prompts, or use the later child's result to construct its search query.
func loadReaderTrace(path string) (readerTrace, error) {
	var tr readerTrace
	f, err := os.Open(path)
	if err != nil {
		return tr, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var log []event.Event
	for {
		var e event.Event
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			return tr, err
		}
		if len(log) == 0 {
			var meta event.SessionCreatedData
			if e.Type != event.TypeSessionCreated || json.Unmarshal(e.Data, &meta) != nil || meta.Parent == "" {
				return tr, nil
			}
			tr.parent = readerHash([]any{meta.Parent, meta.Workdir, meta.Model})
			tr.start = e.TS
		}
		if e.Type == event.TypePromptSubmitted && (e.Actor.Kind == event.ActorUser || e.Actor.Kind == event.ActorAgent) && tr.question == "" {
			var prompt event.PromptSubmittedData
			if json.Unmarshal(e.Data, &prompt) == nil {
				tr.question = partsText(prompt.Parts)
			}
		}
		log = append(log, e)
	}
	if tr.question == "" || tr.start.IsZero() || log[len(log)-1].Type != event.TypeTurnFinished {
		return readerTrace{}, nil
	}
	for _, step := range stepsOf(log, false) {
		if !readOnlyTools[step.Name] || step.Pending {
			return readerTrace{}, nil
		}
	}
	tr.record = readerRecord{readerResult: readerResult{Ref: readerHash(path), Seq: log[len(log)-1].Seq + 1, Updated: log[len(log)-1].TS, Topic: readerSnippet(tr.question, 160), Summary: readerSnippet(lastTurnAssistantText(log), 2048), State: "completed"}}
	if tr.record.Summary == "" {
		return readerTrace{}, nil
	}
	tr.reads = map[string]int{}
	calls := map[string]string{}
	for _, e := range log {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		if c := d.Part.ToolCall; c != nil && c.Parent == "" {
			var args any
			if json.Unmarshal(c.Args, &args) == nil {
				calls[c.CallID] = readerHash([]any{c.Name, args})
			}
		}
		if v := d.Part.ToolResult; v != nil && !v.IsError && calls[v.CallID] != "" {
			text := resultText(v.Content)
			if strings.TrimSpace(text) != "" {
				tr.reads[readerHash([]string{calls[v.CallID], text})] = len(text)
			}
			delete(calls, v.CallID)
		}
	}
	return tr, nil
}

func TestReaderReplayLocal(t *testing.T) {
	dirs := filepath.SplitList(os.Getenv("MAGI_READER_REPLAY"))
	if len(dirs) == 0 {
		t.Skip("set MAGI_READER_REPLAY to session directories")
	}
	for i, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "s_*.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var traces []readerTrace
		skipped := 0
		for _, path := range files {
			tr, err := loadReaderTrace(path)
			if err != nil {
				skipped++
				continue
			}
			if len(tr.reads) > 0 {
				traces = append(traces, tr)
			}
		}
		var eligible, possible, exact, ranked, first, totalBytes, overlapBytes, listed, recent1, recent5, returned, hitBytes, recentBytes, recentMatched int
		for _, cur := range traces {
			prev := map[string]readerRecord{}
			candidates := map[string]int{}
			overlap := map[string]int{}
			literal := false
			for _, old := range traces {
				if old.parent != cur.parent || !old.record.Updated.Before(cur.start) || old.record.Updated.Before(old.start) {
					continue
				}
				prev[old.record.Ref] = old.record
				for key, size := range cur.reads {
					if _, ok := old.reads[key]; ok {
						candidates[old.record.Ref] += size
						overlap[key] = size
						if strings.Contains(strings.ToLower(old.record.Topic+" "+old.record.Summary), strings.ToLower(cur.question)) {
							literal = true
						}
					}
				}
			}
			if len(prev) == 0 {
				continue
			}
			eligible++
			for _, size := range cur.reads {
				totalBytes += size
			}
			for _, size := range overlap {
				overlapBytes += size
			}
			if len(candidates) > 0 {
				possible++
			}
			if literal {
				exact++
			}
			recent, err := readerList(prev, port.ReaderRequest{})
			recentBytes += len(recent.Text)
			var latest []readerResult
			if err != nil || json.Unmarshal([]byte(recent.Text), &latest) != nil {
				t.Fatal("invalid recent page")
			}
			for j, r := range latest {
				if candidates[r.Ref] > 0 {
					recent5++
					recentMatched += candidates[r.Ref]
					if j == 0 {
						recent1++
					}
					break
				}
			}
			res, err := readerList(prev, port.ReaderRequest{Query: cur.question})
			returned += len(res.Text)
			var rows []readerResult
			if err != nil || json.Unmarshal([]byte(res.Text), &rows) != nil {
				t.Fatal("invalid result")
			}
			if len(rows) > 0 {
				listed++
			}
			for j, r := range rows {
				if candidates[r.Ref] > 0 {
					ranked++
					hitBytes += candidates[r.Ref]
					if j == 0 {
						first++
					}
					break
				}
			}
		}
		t.Logf("dir=%d files=%d decode_errors=%d read_children=%d eligible=%d repeated=%d literal=%d listed=%d hit1=%d hit5=%d duplicate_bytes=%d eligible_bytes=%d recent1=%d recent5=%d returned_bytes=%d matched_bytes=%d recent_bytes=%d recent_matched=%d", i, len(files), skipped, len(traces), eligible, possible, exact, listed, first, ranked, overlapBytes, totalBytes, recent1, recent5, returned, hitBytes, recentBytes, recentMatched)
	}
}
