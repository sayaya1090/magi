package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

const previewThreshold = 6 << 10
const resultTopic = "output-"

var outputTopicPattern = regexp.MustCompile("^" + resultTopic + "[0-9a-f]{24}$")

var diagnosticLine = regexp.MustCompile(`(?i)(^|[^a-z])(errors?|fail(ed|ure|ures)?|fatal|panic|exception|traceback|assertion|warnings?)([^a-z]|$)`)

func canPreview(specs []port.ToolSpec, available map[string]bool) bool {
	if !available["dummy_plug"] {
		return false
	}
	if available["recall_context"] {
		return true
	}
	for _, s := range specs {
		if s.Name == "load_tool" {
			_, list, _ := strings.Cut(s.Description, " Available: ")
			for _, name := range strings.Split(strings.TrimSuffix(list, "."), ", ") {
				if name == "recall_context" {
					return true
				}
			}
		}
	}
	return false
}

// The reference is deterministic across request rebuilds, including after a
// restart. It never names a filesystem path. Resolve only in this session.
func outputTopic(r *session.ToolResult) string {
	h := sha256.Sum256(r.Content)
	return fmt.Sprintf("%s%x", resultTopic, h[:12])
}

func previewText(text, topic string) string {
	if len(text) <= previewThreshold {
		return text
	}
	head := truncateContextBytes(text, 1024)
	tail := len(text) - 1024
	for !utf8.RuneStart(text[tail]) {
		tail++
	}
	var b strings.Builder
	b.WriteString(strings.Replace(head, " — all of it is above)", " — full capture on disk)", 1))
	fmt.Fprintf(&b, "\n[Preview of %d bytes. Middle omitted except selected diagnostics. For stored output use recall_context with topic %q (load_tool if needed).]\n", len(text), topic)
	budget := 1024
	lines := strings.Split(text[len(head):tail], "\n")
	last := -1
	for i, line := range lines {
		match := diagnosticLine.FindStringIndex(line)
		if match == nil {
			continue
		}
		for j := max(last+1, i-1); j <= min(i+1, len(lines)-1); j++ {
			part := lines[j]
			if j == i && match[0] > 160 {
				start := match[0] - 160
				for !utf8.RuneStart(part[start]) {
					start++
				}
				part = part[start:]
			}
			snippet := truncateContextBytes(part, min(320, budget))
			b.WriteString(snippet)
			b.WriteByte('\n')
			last = j
			budget -= len(snippet) + 1
			if budget <= 0 {
				break
			}
		}
		if budget <= 0 {
			break
		}
	}
	b.WriteString("[... tail ...]\n")
	b.WriteString(strings.Replace(text[tail:], " — all of it is above)", " — full capture on disk)", 1))
	return b.String()
}

// Only top-level calls with a recoverable text result qualify.
func previewCandidates(msgs []session.Message) iter.Seq2[*session.Part, string] {
	return func(yield func(*session.Part, string) bool) {
		names := map[string]string{}
		for _, m := range msgs {
			for j, p := range m.Parts {
				if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant && c.Parent == "" {
					names[c.CallID] = c.Name
				}
				r := p.ToolResult
				if r == nil || m.Role != session.RoleTool || r.Background || len(r.Content) <= previewThreshold {
					continue
				}
				switch name := names[r.CallID]; name {
				case "bash", "dummy_plug", "run_routine":
					if !yield(&m.Parts[j], name) {
						return
					}
				}
			}
		}
	}
}

func previewBody(name string, r *session.ToolResult) string {
	var body string
	if json.Unmarshal(r.Content, &body) != nil || len(body) <= previewThreshold {
		return ""
	}
	if name == "bash" {
		// Review needs every hunk, including deletions in the middle.
		if !strings.Contains(body, "\noutput: ") || strings.Contains(body, "\ndiff --git ") || strings.Contains(body, "\n@@ ") || strings.HasPrefix(body, "diff --git ") || strings.HasPrefix(body, "@@ ") {
			return ""
		}
	} else if json.Valid([]byte(body)) {
		return ""
	}
	return body
}

// Share rendered previews between compaction sizing and the live request.
// The cache lives for one request and never mutates stored tool data.
type resultPreviews map[string]json.RawMessage

func (cache resultPreviews) apply(msgs []session.Message) {
	for part, name := range previewCandidates(msgs) {
		r := part.ToolResult
		topic := outputTopic(r)
		key := name + topic
		content, ok := cache[key]
		if !ok {
			if body := previewBody(name, r); body != "" {
				content, _ = json.Marshal(previewText(body, topic))
			}
			cache[key] = content
		}
		if content != nil {
			copy := *r
			copy.Content = content
			part.ToolResult = &copy
		}
	}
}

func recallOutput(evs []event.Event, topic string, guard *runGuard) (string, error) {
	for part, name := range previewCandidates(reconstructWhole(evs)) {
		r := part.ToolResult
		if outputTopic(r) != topic {
			continue
		}
		if text := previewBody(name, r); text != "" {
			if guard != nil {
				if ok, why := guard.allowRecall(topic); !ok {
					return why, nil
				}
			}
			return text, nil
		}
	}
	return "", fmt.Errorf("no stored output for %s in this session", topic)
}
