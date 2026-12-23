package app

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
)

// Keep volatile review guidance after the common cache prefix. A trimmed
// journal can lose the plan, so recover the latest public snapshot here.
func progressContext(evs []event.Event, fresh map[int64]bool, trimmed bool) string {
	var ids []int64
	var plan, claim string
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Type == event.TypeTurnFinished {
			break
		}
		if fresh[e.Seq] && len(ids) < 32 {
			ids = append(ids, e.Seq)
		}
		if !trimmed {
			if len(ids) == min(32, len(fresh)) {
				break
			}
			continue
		}
		switch e.Type {
		case event.TypeTodosChanged:
			if plan == "" {
				plan = text.HeadTail(string(e.Data), 1024)
			}
		case event.TypePartAppended:
			if claim != "" {
				continue
			}
			var d event.PartAppendedData
			if json.Unmarshal(e.Data, &d) == nil && d.Role == session.RoleAssistant && d.Part.Kind == session.PartText {
				claim = text.HeadTail(strings.TrimSpace(d.Part.Text), 512)
			}
		}
	}
	slices.Reverse(ids)
	out := fmt.Sprintf("Fresh Tool result numbers (latest 32): %v. Cite only a visible result in this set.", ids)
	if trimmed {
		out += "\nPublic plan and latest claim (intent only): " + plan + "\n" + claim + "\n" + executionRecord(evs, 2048)
	}
	return out
}

type reviewRecord struct {
	ReviewMS         int64             `json:"reviewMs,omitempty"`
	AdditionalStarts *int              `json:"additionalToolStarts,omitempty"`
	Time             time.Time         `json:"time"`
	Session          session.SessionID `json:"session"`
	Seq              int64             `json:"reviewThrough"`
	Phase            string            `json:"phase"`
	Status           string            `json:"status,omitempty"`
	Raw              string            `json:"raw,omitempty"`
	Advice           string            `json:"advice,omitempty"`
	Step             int               `json:"step,omitempty"`
	Message          string            `json:"messageId,omitempty"`
	Tools            []string          `json:"proposedTools,omitempty"`
}

// Inspect the actual projection on each attempt, including after compaction.
func carriesCouncilNote(messages []session.Message, hint string) bool {
	if hint == "" {
		return false
	}
	for _, m := range messages {
		if m.Role != session.RoleSystem || m.Author != "council" {
			continue
		}
		for _, part := range m.Parts {
			if part.Kind == session.PartText && part.Text == hint {
				return true
			}
		}
	}
	return false
}

// The private audit stream is never replayed. Only the delivered system
// note belongs in main history. Council evidence excludes system notes.
func (a *App) auditReview(sid session.SessionID, r reviewRecord) {
	if a.cfg.StoreDir == "" || os.Getenv("MAGI_COUNCIL_AUDIT") == "off" {
		return
	}
	r.Time = time.Now().UTC()
	r.Session = sid
	if err := writeReview(a.cfg.StoreDir, r); err != nil {
		log.Printf("council observation log unavailable: %v", err)
	}
}

func writeReview(root string, r reviewRecord) error {
	dir := filepath.Join(root, "council-audit")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if !filepath.IsLocal(string(r.Session)) || filepath.Base(string(r.Session)) != string(r.Session) {
		return fmt.Errorf("invalid session id")
	}
	f, err := os.OpenFile(filepath.Join(dir, string(r.Session)+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(r)
}
