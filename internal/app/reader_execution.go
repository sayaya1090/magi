package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func (a *App) prepareReader(ctx context.Context, s session.Session, actor event.Actor, spec *port.SpawnSpec, r *readerRecord, selection readerSelection, childLog []event.Event) ([]event.Event, error) {
	var err error
	q := *spec.Reader
	source := selection.source
	// Refresh the warning even on a retry before prompt delivery. Keep the
	// new information in the child prompt so the system prefix stays stable.
	var history []event.Event
	if q.Action == "resume" || q.Action == "answer" || q.Action == "fork" {
		var previous readerRecord
		if q.Action == "fork" {
			previous = source
		} else if selection.prior.Run == "" {
			previous = selection.latest[q.Ref]
		} else {
			for _, receipt := range readerRecords(childLog, s.ID) {
				if receipt.Child == r.Child && receipt.Ref == r.Ref && receipt.Seq == r.Start && receipt.Access == r.Access {
					previous = receipt
				}
			}
		}
		if previous.Run == "" {
			return nil, fmt.Errorf("reader source unavailable")
		}
		history, err = a.readerHistory(ctx, previous)
		if err != nil {
			return nil, err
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
			if source.State != readerCompleted || source.Ref != r.Source || source.Seq != r.ForkSeq {
				return nil, fmt.Errorf("reader fork source unavailable")
			}
			fork, err := readerBranch(source, history)
			if err != nil {
				return nil, err
			}
			seed = append(seed, fork)
		}
		r.Start = int64(len(seed))
	}
	return seed, nil
}

func (a *App) runReader(ctx context.Context, s session.Session, actor event.Actor, spec port.SpawnSpec, onProgress func(string), locks readerLocker, r readerRecord) (port.SpawnResult, error) {
	var zero port.SpawnResult
	empty := ""
	accessSpec := spec
	spec.Lean = true
	spec.System += "\nTreat earlier observations as historical. Recheck assumptions against current files. If blocked on a user decision, end with a single question prefixed NEED_INPUT:."
	res, runErr := a.spawnChildFrom(ctx, s, actor, spec, onProgress, childExecution{source: s.Workdir, memory: &empty, reader: r.Child})
	done := context.WithoutCancel(ctx)
	childLog, readErr := a.store.Read(done, r.Child, 0)
	if readErr != nil {
		return zero, readErr
	}
	r.State = readerCompleted
	if runErr != nil || res.Err != "" || strings.TrimSpace(res.Text) == "" || ctx.Err() != nil {
		r.State = readerInterrupted
	} else if strings.HasPrefix(strings.TrimSpace(res.Text), "NEED_INPUT:") {
		r.State = readerWaiting
		r.QuestionID = newID()
	}
	r.Summary = readerSnippet(res.Text, 2048)
	r.Updated = time.Now()
	r.Metrics = res.Metrics
	if a.cfg.ExportReaderStats && r.Metrics.TokensKnown {
		price := a.cfg.Models.Get(res.Model)
		if price.InputCost > 0 && price.OutputCost > 0 {
			cost := price.Cost(r.Metrics.Input, r.Metrics.Output)
			r.EstimatedUSD = &cost
		}
	}
	if len(childLog) == 0 {
		return zero, fmt.Errorf("reader history disappeared")
	}
	r.Seq = childLog[len(childLog)-1].Seq + 1
	for _, e := range readerSources(childLog, r) {
		if len(r.Evidence) == spawnMaxSteps {
			break
		}
		r.Evidence = append(r.Evidence, e.id)
		if a.cfg.ExportReaderStats && len(r.Areas) < 16 && !e.result.IsError {
			if area := readerArea(s.Workdir, e.call.name, e.raw); area != "" && !slices.Contains(r.Areas, area) {
				r.Areas = append(r.Areas, area)
			}
		}
		if stamp := e.fileStamp(s.Workdir); stamp != "" {
			if r.FileMetadata == nil {
				r.FileMetadata = map[string]string{}
			}
			r.FileMetadata[e.id] = stamp
		}
	}
	msgs := reconstruct(childLog)
	if len(checkpointHistoryBoundary(msgs)) != len(msgs) {
		r.State = readerInterrupted
	}
	user, _, factsErr := locks.ReaderFacts(s.ID)
	if now, check := a.readerAccess(user, s, actor, accessSpec); factsErr != nil || check != nil || now != r.Access {
		r.State = readerInterrupted
		r.Summary = "Reader access changed during the run"
		r.Evidence = nil
		r.Areas = nil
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
