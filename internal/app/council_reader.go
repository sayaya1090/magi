package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/core/text"
	"github.com/sayaya1090/magi/internal/port"
)

// A review has no permission UI, hook runner, child launcher or main-session writer.
func (a *App) councilReader(s session.Session, evs []event.Event) *port.CouncilReader {
	if a.tools == nil || a.policy == nil || len(a.cfg.Hooks) > 0 || !filepath.IsAbs(s.Workdir) {
		return nil
	}
	root, err := filepath.EvalSymlinks(s.Workdir)
	if err != nil {
		return nil
	}
	agent := a.agentFor(s)
	if agent.isolated() {
		return nil
	}
	tools := map[string]port.Tool{}
	r := &port.CouncilReader{}
	for _, name := range []string{"read", "grep", "glob", "list", "recall_context"} {
		t, ok := a.tools.Get(name)
		if !ok || !agent.allows(name) || !ClientRoleAllows(a.cfg.ClientRole, name) || !port.VisibleToSession(t, string(s.ID)) {
			continue
		}
		if _, ok := t.(interface{ CouncilReadOnly() }); !ok {
			continue
		}
		tools[name] = t
		desc := t.Description()
		if name == "recall_context" {
			desc = "Retrieve a logged Tool result from this turn by topic result-<journal number>, optionally with #Lstart-end or #find=literal."
		}
		r.Tools = append(r.Tools, port.ToolSpec{Name: name, Description: desc, Schema: t.Schema()})
	}
	if len(tools) == 0 {
		return nil
	}
	allowed := func(name string, args json.RawMessage) bool {
		verdict, _ := a.policy.Decide(name, args)
		return verdict == "" && (!a.dangerGated(name) || a.policy.AllowedByRule(name, args))
	}
	var used atomic.Int32
	r.Remaining = func() int { return max(0, port.CouncilReadLimit-int(used.Load())) }
	r.Execute = func(ctx context.Context, tc session.ToolCall) session.ToolResult {
		fail := func(msg string) session.ToolResult {
			b, _ := json.Marshal(msg)
			return session.ToolResult{CallID: tc.CallID, IsError: true, Content: b}
		}
		if ctx.Err() != nil || used.Add(1) > port.CouncilReadLimit {
			return fail("review budget exhausted")
		}
		t := tools[tc.Name]
		if t == nil || tc.Parent != "" || !allowed(tc.Name, tc.Args) {
			return fail("unavailable to reviewer")
		}
		env := port.ToolEnv{Workdir: s.Workdir, Recall: func(q string) (string, error) { return recallCouncilResult(evs, q) },
			AllowFileRead: func(path string) bool {
				if ctx.Err() != nil {
					return false
				}
				real, err := filepath.EvalSymlinks(path)
				if err != nil {
					return false
				}
				info, err := os.Stat(real)
				if err != nil || !info.Mode().IsRegular() || (tc.Name == "grep" && info.Size() > 10<<20) {
					return false
				}
				rel, err := filepath.Rel(root, real)
				if err != nil || !filepath.IsLocal(rel) {
					return false
				}
				args, _ := json.Marshal(map[string]string{"path": filepath.ToSlash(rel)})
				return allowed("read", args)
			}}
		out, err := t.Execute(port.WithBoundedFileSearch(ctx), tc.Args, env)
		if err != nil {
			return fail("review tool failed")
		}
		out.CallID = tc.CallID
		fmt.Fprintf(os.Stderr, "magi: council read tool=%s error=%t bytes=%d\n", tc.Name, out.IsError, len(out.Content))
		if len(out.Content) > 8192 {
			out.Content, _ = json.Marshal(text.HeadTail(resultText(out.Content), 8192))
		}
		return out
	}
	return r
}

// Use the same turn boundary and result numbering as the journal. Never open
// a newer event or a different session while an asynchronous review runs.
func recallCouncilResult(evs []event.Event, topic string) (string, error) {
	key, sel, has := strings.Cut(topic, "#")
	var body string
	walkCouncilHistory(evs, func(_ toolCallBrief, _ string, raw json.RawMessage) string { return resultText(raw) }, func(seq int64, label, raw string) {
		if label == "Tool result" && key == "result-"+strconv.FormatInt(seq, 10) {
			body = raw
		}
	})
	if body == "" {
		return "", fmt.Errorf("unknown turn result")
	}
	if has {
		return selectOutput(body, sel)
	}
	return body, nil
}
