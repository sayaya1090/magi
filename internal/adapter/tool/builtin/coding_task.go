package builtin

import (
	"context"
	"encoding/json"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

type CodingTask struct{}

func (CodingTask) Name() string { return "coding_task" }
func (CodingTask) Description() string {
	return "Prepare, inspect, or remove an isolated coding task. prepare only creates files (never switches this session's file-tool root; follow returned execution guidance and never pass the task workspace to read/grep/edit). diff/review never apply changes (applying requires CLI review); remove cleans up worktree/branch/tags after integration."
}
func (CodingTask) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"operation":{"type":"string","enum":["prepare","list","status","diff","review","remove"]},"requestId":{"type":"string","description":"prepare only: ASCII slug (reuse only for identical retry)"},"taskId":{"type":"string","description":"status/diff/review/remove only: ID from prepare"},"path":{"type":"string","description":"review only: changed file path relative to task root"},"mode":{"type":"string","enum":["auto","git","copy"],"description":"prepare only: git from commit, copy preserves uncommitted files"},"base":{"type":"string","description":"prepare git mode: ref/commit (excludes uncommitted changes)"},"purpose":{"type":"string","description":"prepare only: short description"}},"required":["operation"]}`)
}
func (CodingTask) Execute(ctx context.Context, raw json.RawMessage, env port.ToolEnv) (session.ToolResult, error) {
	if env.CodingTask == nil {
		return errResult("", "Coding workspaces are unavailable for this client."), nil
	}
	result, err := env.CodingTask(ctx, raw)
	if err != nil {
		return errResult("", err.Error()), nil
	}
	return okText("", result), nil
}
