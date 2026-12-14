package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/lexical"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Resolve a continuation against the preceding user task. Never send tool
// output, shell arguments, or the expanded query to plugin context providers.
func memoryQuery(q string, evs []event.Event) string {
	if !continuation(q) {
		return q
	}
	current := false
	var paths []string
	for i := len(evs) - 1; i >= 0 && len(evs)-i <= 512; i-- {
		e := evs[i]
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind != event.ActorSystem {
			if e.Actor.Kind != event.ActorUser {
				return ""
			}
			var d event.PromptSubmittedData
			if json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			prompt := strings.TrimSpace(partsText(d.Parts))
			if !current {
				if prompt != q {
					return ""
				}
				current = true
				continue
			}
			if prompt == "" || continuation(prompt) {
				continue
			}
			return strings.TrimSpace(truncateContextBytes(prompt, 512) + " " + strings.Join(paths, " "))
		}
		if !current || len(paths) >= 2 || e.Type != event.TypePartAppended || e.Actor.Kind != event.ActorAgent {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil || d.Part.Kind != session.PartToolCall || d.Part.ToolCall == nil {
			continue
		}
		tc := d.Part.ToolCall
		switch tc.Name {
		case "read", "grep", "glob", "list":
		default:
			continue
		}
		var a struct{ Path string }
		if json.Unmarshal(tc.Args, &a) != nil || a.Path == "" {
			continue
		}
		name := filepath.Base(a.Path)
		if len(name) > 96 || strings.ContainsAny(name, "\r\n\t") || name == "." || len(paths) > 0 && paths[0] == name {
			continue
		}
		paths = append(paths, name)
	}
	return ""
}

func continuation(q string) bool {
	s := strings.Trim(lexical.Normalize(q), " \t\r\n.!?…")
	switch s {
	case "계속", "계속해", "계속해줘", lexical.Normalize("ㄱㄱ"), lexical.Normalize("ㄱㅖㅅㅗㄱ"), "고쳐", "해봐", "진행", "진행해", "진행해라", "더", "다시", "continue", "go on", "keep going", "do it", "try again", "yes", "네", "응", lexical.Normalize("ㅇㅇ"):
		return true
	}
	return false
}

// Track the rendered passage, not the entire memory. A different passage or
// corrected description remains eligible. Only acknowledge after assembly.
func selectPassages(mems []port.Memory, seen map[string]string) (string, map[string]string) {
	var out []port.Memory
	pending := map[string]string{}
	for _, m := range mems {
		m.Description = truncateContextBytes(excerptStatement(strings.Join(strings.Fields(m.Description), " ")), 360)
		m.Excerpt = truncateContextBytes(excerptStatement(strings.Join(strings.Fields(m.Excerpt), " ")), 720)
		line := experienceExcerpts([]port.Memory{m})
		if line == "" {
			continue
		}
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(line)))
		if seen[m.ID] == digest {
			continue
		}
		next := append(out, m)
		if len(experienceExcerpts(next)) > 1800 {
			continue
		}
		pending[m.ID] = digest
		out = next
		if len(out) >= 3 {
			break
		}
	}
	return experienceExcerpts(out), pending
}
