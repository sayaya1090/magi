package builtin

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Skill loads a named skill's instructions or searches the full skill catalog
// (including skills omitted from the capped system-prompt list). (skill capability)
type Skill struct{}

type skillArgs struct {
	Name  string `json:"name"`
	Query string `json:"query"`
}

func (Skill) Name() string { return "skill" }
func (Skill) Description() string {
	return "Load a skill by {name}, or search all skills (including omitted ones) with {query} ('*' lists all)."
}
func (Skill) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"query":{"type":"string"}}}`)
}

func (Skill) Execute(ctx context.Context, raw json.RawMessage, env port.ToolEnv) (session.ToolResult, error) {
	if env.LoadSkill == nil && env.SearchSkills == nil {
		return errResult("", "skills are not available in this context"), nil
	}
	var a skillArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errResult("", "invalid arguments: "+err.Error()), nil
	}
	a.Name = strings.TrimSpace(a.Name)
	a.Query = strings.TrimSpace(a.Query)
	if a.Name != "" {
		if env.LoadSkill == nil {
			return errResult("", "skills are not available in this context"), nil
		}
		body, ok := env.LoadSkill(a.Name)
		if ok {
			return okText("", body), nil
		}
		msg := "unknown skill: " + a.Name
		if env.SearchSkills != nil {
			if hits := env.SearchSkills(a.Name); len(hits) > 0 {
				if len(hits) > 5 {
					hits = hits[:5]
				}
				names := make([]string, len(hits))
				for i, h := range hits {
					names[i] = h.Name
				}
				msg += " (closest: " + strings.Join(names, ", ") + ")"
			}
		}
		return errResult("", msg), nil
	}
	if a.Query != "" {
		if env.SearchSkills == nil {
			return errResult("", "skill search is not available in this context"), nil
		}
		hits := env.SearchSkills(a.Query)
		if len(hits) == 0 {
			return okText("", "no skills matched: "+a.Query), nil
		}
		var b strings.Builder
		for _, h := range hits {
			b.WriteString("- " + h.Name)
			if h.Description != "" {
				b.WriteString(": " + h.Description)
			}
			b.WriteByte('\n')
		}
		return okText("", strings.TrimRight(b.String(), "\n")), nil
	}
	return errResult("", "provide name to load a skill or query to search skills"), nil
}
