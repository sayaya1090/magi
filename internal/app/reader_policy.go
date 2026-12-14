package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func (a *App) readerAccess(user string, s session.Session, actor event.Actor, spec port.SpawnSpec) (string, error) {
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
	return readerHash([]any{s.ID, root, actor, user, a.UserLabel(s.ID), a.cfg.ClientRole,
		a.Permission(), a.sandboxModeFor(s.ID), a.cfg.Allow, a.cfg.Deny, a.cfg.DangerTools,
		s.Model, base, profile, route, spec.Model, spec.Provider, spec.Tools, spec.System, spec.Groups}), nil
}

// The direct caller and the host's spawn bindings are checked at separate
// boundaries. Keep both checks even when the bundled plugin validates input.
func validateReaderCaller(agent AgentSpec, tc *session.ToolCall, tools []string) error {
	if tc.Parent != "" || agent.isolated() {
		return fmt.Errorf("reader operations require a direct parent call")
	}
	for _, name := range tools {
		if !agent.allows(name) {
			return fmt.Errorf("reader exceeds caller's available tools")
		}
	}
	return nil
}

func (a *App) validateReaderSpawn(ctx context.Context, toolName string, spec port.SpawnSpec) error {
	invalidTool := toolName != "explore" || childCanWrite(spec.Tools)
	experiment := spec.Trial || spec.Review != nil || spec.VerifyPath != "" || spec.CheckpointBranch != "" || exploreComparisonFrom(ctx) != nil
	scoped := spec.Workspace != "" || port.ExploreReadScope(ctx) != ""
	if invalidTool || experiment || scoped || len(a.cfg.Hooks) > 0 {
		return fmt.Errorf("reader: incompatible tool, scope, hooks or workspace")
	}
	return nil
}
