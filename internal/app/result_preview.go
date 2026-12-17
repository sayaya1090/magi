package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"strconv"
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

func isMCPTool(name string) bool {
	return strings.HasPrefix(name, "mcp__")
}

func canRecall(specs []port.ToolSpec, available map[string]bool) bool {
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

func canPreviewText(specs []port.ToolSpec, available map[string]bool) bool {
	return available["dummy_plug"] && canRecall(specs, available)
}

func canPreviewMCP(specs []port.ToolSpec, available map[string]bool) bool {
	return canRecall(specs, available)
}

func canPreview(specs []port.ToolSpec, available map[string]bool) bool {
	return canPreviewText(specs, available) || canPreviewMCP(specs, available)
}

func (a *App) recallAllowed(specs []port.ToolSpec, available map[string]bool) bool {
	if !canRecall(specs, available) {
		return false
	}
	if a.policy != nil {
		if v, _ := a.policy.Decide("recall_context", json.RawMessage(`{"topic":"output-000000000000000000000000"}`)); v == "deny" {
			return false
		}
		if !available["recall_context"] {
			if v, _ := a.policy.Decide("load_tool", json.RawMessage(`{"names":["recall_context"]}`)); v == "deny" {
				return false
			}
		}
	}
	return true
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
	fmt.Fprintf(&b, "\n[Preview %d bytes, %d lines. Middle omitted except selected diagnostics. recall_context topic %q for stored text, append #L5-20 or #find=literal.]\n", len(text), lineCount(text), topic)
	budget := 1024
	lines := strings.Split(text[len(head):tail], "\n")
	last := -1
	base := 1 + strings.Count(head, "\n")
	shown := map[string]bool{}
	for i, line := range lines {
		if shown[line] {
			continue
		}
		match := diagnosticLine.FindStringIndex(line)
		if match == nil {
			continue
		}
		shown[line] = true
		startLine := max(last+1, i-1)
		if startLine > last+1 || last < 0 {
			budget -= len(fmt.Sprintf("[L%d]\n", base+startLine))
			if budget <= 0 {
				break
			}
			fmt.Fprintf(&b, "[L%d]\n", base+startLine)
		}
		for j := startLine; j <= min(i+1, len(lines)-1); j++ {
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

// Only top-level calls with a recoverable result qualify. Pre-storage truncated
// results (capToolResult) are excluded so we never emit an unrecoverable link.
func previewCandidates(msgs []session.Message) iter.Seq2[*session.Part, string] {
	return func(yield func(*session.Part, string) bool) {
		names := map[string]string{}
		for _, m := range msgs {
			for j, p := range m.Parts {
				if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant && c.Parent == "" {
					names[c.CallID] = c.Name
				}
				r := p.ToolResult
				if r == nil || m.Role != session.RoleTool || r.Background || len(r.Content) <= previewThreshold || isCappedToolResult(r.Content) {
					continue
				}
				name := names[r.CallID]
				switch {
				case name == "bash" || name == "dummy_plug" || name == "run_routine" || isMCPTool(name):
					if !yield(&m.Parts[j], name) {
						return
					}
				}
			}
		}
	}
}

func previewBody(name string, r *session.ToolResult) string {
	if isCappedToolResult(r.Content) || isMCPTool(name) {
		return ""
	}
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

func renderPreview(name string, r *session.ToolResult, topic string) json.RawMessage {
	if isMCPTool(name) {
		doc, ok := extractMCPJSON(r.Content)
		if !ok {
			return nil
		}
		rendered := previewJSON(doc, topic)
		if rendered == "" {
			return nil
		}
		out, err := json.Marshal(rendered)
		if err != nil || len(out) >= len(r.Content) {
			return nil
		}
		return out
	}
	if body := previewBody(name, r); body != "" {
		out, err := json.Marshal(previewText(body, topic))
		if err == nil {
			return out
		}
	}
	return nil
}

// Share rendered previews between compaction sizing and the live request.
// The cache lives for one request and never mutates stored tool data.
type resultPreviews map[string]json.RawMessage

func (cache resultPreviews) apply(msgs []session.Message) {
	cache.applyAllowed(msgs, true, true)
}

func (cache resultPreviews) applyAllowed(msgs []session.Message, allowText, allowMCP bool) {
	for part, name := range previewCandidates(msgs) {
		if isMCPTool(name) {
			if !allowMCP {
				continue
			}
		} else if !allowText {
			continue
		}
		r := part.ToolResult
		topic := outputTopic(r)
		key := name + topic
		content, ok := cache[key]
		if !ok {
			content = renderPreview(name, r, topic)
			cache[key] = content
		}
		if content != nil {
			copy := *r
			copy.Content = content
			part.ToolResult = &copy
		}
	}
}

func recallOutput(evs []event.Event, query string, guard *runGuard) (string, error) {
	topic, selector, partial := strings.Cut(query, "#")
	for part, name := range previewCandidates(reconstructWhole(evs)) {
		r := part.ToolResult
		if outputTopic(r) != topic {
			continue
		}
		if isMCPTool(name) {
			doc, ok := extractMCPJSON(r.Content)
			if !ok {
				continue
			}
			var text string
			if partial && selector != "" {
				var err error
				text, err = selectJSONOutput(doc, selector)
				if err != nil {
					return "", err
				}
			} else {
				text = resultText(r.Content)
			}
			if guard != nil {
				if ok, why := guard.allowRecall(query); !ok {
					return why, nil
				}
			}
			return text, nil
		}
		if text := previewBody(name, r); text != "" {
			if partial {
				var err error
				text, err = selectOutput(text, selector)
				if err != nil {
					return "", err
				}
			}
			if guard != nil {
				if ok, why := guard.allowRecall(query); !ok {
					return why, nil
				}
			}
			return text, nil
		}
	}
	return "", fmt.Errorf("no stored output for %s in this session", topic)
}

func lineCount(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// Select against the original stored text so adjacent windows have stable
// coordinates. A literal search returns one line of context on either side.
func selectOutput(text, selector string) (string, error) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	needle, search := strings.CutPrefix(selector, "find=")
	first, last := 1, len(lines)
	if search {
		if len(needle) == 0 || len(needle) > 256 || strings.ContainsAny(needle, "\r\n") {
			return "", fmt.Errorf("expected a single literal of 1 to 256 bytes")
		}
	} else {
		span, ok := strings.CutPrefix(selector, "L")
		a, b, ranged := strings.Cut(span, "-")
		if !ranged {
			b = a
		}
		var err1, err2 error
		first, err1 = strconv.Atoi(a)
		last, err2 = strconv.Atoi(b)
		if !ok || err1 != nil || err2 != nil || first < 1 || first > len(lines) || last < first {
			return "", fmt.Errorf("use #Lstart-end within 1..%d or #find=literal", len(lines))
		}
		last = min(last, len(lines))
	}
	var out strings.Builder
	written, hits := 0, 0
	truncated := false
	for n := first; n <= last; n++ {
		start, end := n, n
		if search {
			if !strings.Contains(lines[n-1], needle) {
				continue
			}
			hits++
			start, end = max(1, n-1), min(n+1, last)
		}
		if truncated {
			continue
		}
		for i := max(written+1, start); i <= end; i++ {
			line := fmt.Sprintf("%d | %s\n", i, lines[i-1])
			if out.Len()+len(line) > 4000 {
				out.WriteString(truncateContextBytes(line, 4000-out.Len()))
				fmt.Fprintf(&out, "\n[cut at line %d, use full topic for omitted text]\n", i)
				truncated = true
				break
			}
			out.WriteString(line)
			written = i
		}
	}
	if search {
		fmt.Fprintf(&out, "[%d matching lines]", hits)
	}
	return out.String(), nil
}
