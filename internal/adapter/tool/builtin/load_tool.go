package builtin

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// LoadTool activates deferred built-in tools on demand so their full JSON schemas
// are omitted from the initial request until needed.
type LoadTool struct{}

type loadToolArgs struct {
	Names []string `json:"names"`
	Name  string   `json:"name"`
	Query string   `json:"query"`
}

func (LoadTool) Name() string { return "load_tool" }
func (LoadTool) Description() string {
	return "Enable deferred tools by {names} or search them by {query} ('*' lists all)."
}
func (LoadTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"names":{"type":"array","items":{"type":"string"}},"query":{"type":"string"}}}`)
}

func (LoadTool) Execute(ctx context.Context, raw json.RawMessage, env port.ToolEnv) (session.ToolResult, error) {
	if env.LoadTools == nil {
		return errResult("", "deferred tool loading is not available in this context"), nil
	}
	var a loadToolArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errResult("", "invalid arguments: "+err.Error()), nil
	}
	if n := strings.TrimSpace(a.Name); n != "" {
		a.Names = append(a.Names, n)
	}
	out, err := env.LoadTools(a.Names, strings.TrimSpace(a.Query))
	if err != nil {
		return errResult("", err.Error()), nil
	}
	return okText("", out), nil
}
