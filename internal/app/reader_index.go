package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/lexical"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func readerList(latest map[string]readerRecord, q port.ReaderRequest) (port.SpawnResult, error) {
	// Rank only accessible records, before clipping summaries or paging.
	// Exact fragments remain searchable even for short identifiers.
	query := lexical.Normalize(strings.TrimSpace(q.Query))
	rows := []readerResult{}
	var docs []string
	for _, r := range latest {
		if r.State == readerArchived {
			continue
		}
		if query != "" {
			docs = append(docs, r.Topic+" "+r.Summary)
		}
		rows = append(rows, r.readerResult)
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
		Ref        string      `json:"ref"`
		Run        string      `json:"run"`
		State      readerState `json:"state"`
		Seq        int64       `json:"seq"`
		Topic      string      `json:"topic"`
		Updated    time.Time   `json:"updated"`
		QuestionID string      `json:"question_id,omitempty"`
		Summary    string      `json:"interpretation,omitempty"`
	}
	page := []entry{}
	for _, v := range rows[q.Page*size : min(len(rows), q.Page*size+size)] {
		page = append(page, entry{v.Ref, v.Run, v.State, v.Seq, v.Topic, v.Updated, v.QuestionID, readerSnippet(v.Summary, 120)})
	}
	return readerReply(page)
}

// readerSelection keeps the three distinct references used for the requested
// transition together: latest by ref, prior by request, source by run or seq.
type readerSelection struct {
	latest        map[string]readerRecord
	prior, source readerRecord
}

func (a *App) readerIndex(ctx context.Context, evs []event.Event, s session.Session, locks readerLocker, q port.ReaderRequest, access string) (readerSelection, error) {
	latest := map[string]readerRecord{}
	var prior, source readerRecord
	for _, r := range readerRecords(evs, s.ID) {
		if r.State != readerArchived && r.Request == q.Request && q.Request != "" {
			prior = r
		}
		if r.Access != access {
			continue
		}
		latest[r.Ref] = r
		if r.State != readerArchived && r.Ref == q.Ref && ((q.Action != "fork" && q.Run == r.Run) || (q.Action == "fork" && q.Seq > 0 && q.Seq == r.Seq)) {
			source = r
		}
	}
	// Reconcile durable child receipts before reporting a stale reservation.
	// Never replay an interrupted prompt automatically.
	for ref, r := range latest {
		if r.State != readerRunning || (q.Action != "list" && q.Ref != ref && q.Request != r.Request) {
			continue
		}
		recovered, err := a.reconcileReader(ctx, locks, s, r)
		if err != nil {
			return readerSelection{}, err
		}
		latest[ref] = recovered
		if prior.Run == r.Run {
			prior = recovered
		}
		if source.Run == r.Run {
			source = recovered
		}
	}
	return readerSelection{latest: latest, prior: prior, source: source}, nil
}

func (a *App) readerLookup(ctx context.Context, s session.Session, q port.ReaderRequest, latest map[string]readerRecord, source readerRecord) (port.SpawnResult, error) {
	var zero port.SpawnResult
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
		if !found || current.State == readerRunning || current.State == readerWaiting {
			return zero, fmt.Errorf("reader not idle")
		}
		if current.State != readerArchived {
			current.State = readerArchived
			if err := a.recordReader(ctx, s.ID, current); err != nil {
				return zero, err
			}
		}
		return readerReply(current.readerResult)
	}
	return zero, fmt.Errorf("unknown reader operation")
}
