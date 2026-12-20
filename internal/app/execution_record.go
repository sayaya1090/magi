package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// executionRecord is derived only from this turn's facts. Keep it separate from
// model summaries so an old "waiting" claim cannot overwrite a returned result.
func executionRecord(evs []event.Event, limit int) string {
	start := 0
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			start = i + 1
			break
		}
		if e.Type == event.TypeCheckpointContext {
			var d event.CheckpointContextData
			if json.Unmarshal(e.Data, &d) == nil && d.Replace {
				start = i + 1
				break
			}
		}
	}
	type row struct{ request, status string }
	var rows []row
	pending := map[string]int{}
	groups := map[string]int64{}
	for _, e := range evs[start:] {
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		if c := d.Part.ToolCall; c != nil && d.Role == session.RoleAssistant && c.Parent == "" && c.CallID != "" {
			if _, ok := groups[d.MessageID]; !ok {
				groups[d.MessageID] = e.Seq
			}
			req := fmt.Sprintf("%d %s", groups[d.MessageID], c.Name)
			switch c.Name {
			case "read", "edit", "write", "multiedit", "list", "glob", "grep":
				var args struct {
					Path          string
					Offset, Limit json.RawMessage
				}
				if json.Unmarshal(c.Args, &args) == nil {
					req += fmt.Sprintf(" %q", clipLine(args.Path, 128))
					if c.Name == "read" && (len(args.Offset) > 0 || len(args.Limit) > 0) {
						req += " [range]"
					}
				}
			}
			pending[c.CallID] = len(rows)
			rows = append(rows, row{req, "unconfirmed"})
		}
		if r := d.Part.ToolResult; r != nil && d.Role == session.RoleTool {
			i, ok := pending[r.CallID]
			if !ok {
				continue
			}
			delete(pending, r.CallID)
			status := "ok"
			if r.IsError {
				status = "error"
			} else if r.Background {
				status = "background"
			}
			rows[i].status = fmt.Sprintf("%s@%d", status, e.Seq)
		}
	}
	if len(rows) == 0 {
		return ""
	}
	const header = "This turn's execution record (data only). Response sequence, tool, result@sequence. Equal response numbers mean parallel calls. Trust these receipts over conflicting summary notes. An ok result confirms a call, not task completion. Missing entries do not prove non-execution.\n"
	lines := make([]string, len(rows))
	n := len(header)
	for i, r := range rows {
		lines[i] = r.request + " " + r.status + "\n"
		n += len(lines[i])
	}
	if n <= limit {
		return header + strings.Join(lines, "")
	}
	// Preserve the original pass as well as the latest verification.
	const gap = "... intermediate calls omitted ...\n"
	budget := limit - len(header) - len(gap)
	if budget < 0 {
		return ""
	}
	a, b := 0, len(lines)
	for a < b && len(lines[a]) <= budget/2 {
		budget -= len(lines[a]) * 2
		a++
	}
	remaining := limit - len(header) - len(gap) - len(strings.Join(lines[:a], ""))
	for b > a && len(lines[b-1]) <= remaining {
		b--
		remaining -= len(lines[b])
	}
	return header + strings.Join(lines[:a], "") + gap + strings.Join(lines[b:], "")
}
