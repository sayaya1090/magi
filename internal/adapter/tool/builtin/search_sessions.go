package builtin

import (
	"context"
	"encoding/json"

	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// SearchSessions finds work from earlier days in this workspace.
//
// There are now three ways to remember something, and a model holding all three needs the lines
// between them drawn sharply or it will reach for the wrong one and conclude the thing is gone:
//
//	recall_context  — THIS session, the detail that compaction summarised away
//	recall_memory   — the curated store, what somebody chose to write down with `remember`
//	search_sessions — other days, raw, whatever was actually said
//
// The last is the only one that can find something nobody thought to save at the time, which is
// most of what turns out to matter later.
type SearchSessions struct{}

type searchSessionsArgs struct {
	Query string `json:"query"`
	Open  string `json:"open"`
}

func (SearchSessions) Name() string { return "search_sessions" }

func (SearchSessions) Description() string {
	return "Search earlier workspace sessions by {query} (returns s_id#seq hits) or pass {open} ('s_id#seq') to read a turn verbatim. Distinct from recall_context and recall_memory."
}

func (SearchSessions) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"open":{"type":"string","description":"turn id e.g. s_abc123#42"}}}`)
}

func (SearchSessions) Execute(ctx context.Context, raw json.RawMessage, env port.ToolEnv) (session.ToolResult, error) {
	if env.SearchSessions == nil {
		return errResult("", "searching earlier sessions is not available here"), nil
	}
	var a searchSessionsArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errResult("", "invalid arguments: "+err.Error()), nil
	}
	if a.Query == "" && a.Open == "" {
		return errResult("", "provide a {query} to search for, or an {open} turn id from an earlier search"), nil
	}
	out, err := env.SearchSessions(a.Query, a.Open)
	if err != nil {
		return errResult("", "search failed: "+err.Error()), nil
	}
	return okText("", out), nil
}
