package app

import (
	"bytes"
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

// previewThreshold is the minimum decoded byte size for folding a consumed (used) tool
// result in the main model projection (and for live MCP JSON structural previews).
// Small results (including <=4000-byte partial recalls) stay verbatim; larger results
// collapse once consumed into an immutable stub + recall link.
const previewThreshold = 4 << 10
const resultTopic = "output-"
const foldedStubPrefix = "[Tool result folded after use ("

var outputTopicPattern = regexp.MustCompile("^" + resultTopic + "[0-9a-f]{24}$")
var outputTopicInlinePattern = regexp.MustCompile(resultTopic + "[0-9a-f]{24}")
var cappedTextMetaPattern = regexp.MustCompile(`showing \d+ of (\d+) bytes \((\d+) lines\) — recall_context topic "(output-[0-9a-f]{24})"`)
var cappedStructMetaPattern = regexp.MustCompile(`\[result omitted: (\d+) bytes of structured output \((\d+) lines\) exceeded the \d+-byte result cap — recall_context topic "(output-[0-9a-f]{24})"`)

// outputDictEntry stores the full pre-cap text of an oversized tool result in the
// harness active dictionary so recall_context can serve #/json/pointer, #Lstart-end,
// and #find=literal queries without re-running the tool.
type outputDictEntry struct {
	topic    string
	text     string
	rawBytes int
	lines    int
	capped   bool
	toolName string
	callID   string
}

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
	return canRecall(specs, available)
}

func canPreviewMCP(specs []port.ToolSpec, available map[string]bool) bool {
	return canRecall(specs, available)
}

// canPreview reports whether main-model used-result folding or MCP JSON preview is
// available: the model must be able to invoke recall_context (directly or via load_tool)
// so folded/previewed outputs remain recoverable without re-running tools.
func canPreview(specs []port.ToolSpec, available map[string]bool) bool {
	return canRecall(specs, available)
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

// outputTopicBytes computes a deterministic session-local topic key from raw bytes.
func outputTopicBytes(raw []byte) string {
	h := sha256.Sum256(raw)
	return fmt.Sprintf("%s%x", resultTopic, h[:12])
}

// outputTopic returns the deterministic reference for a stored tool result.
// It never names a filesystem path and resolves only within this session.
func outputTopic(r *session.ToolResult) string {
	return outputTopicBytes(r.Content)
}

// resultBodyText extracts the human-readable body from a ToolResult payload.
// JSON string payloads are unmarshaled; structured JSON or raw bytes are returned verbatim.
func resultBodyText(r *session.ToolResult) string {
	if r == nil {
		return ""
	}
	return decodeRawToolContent(r.Content)
}

func decodeRawToolContent(raw []byte) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// extractCappedMeta recovers the pre-cap topic, byte size, and line count embedded
// by capToolResultWithTopic so folded stubs remain deterministic across restarts.
func extractCappedMeta(body string) (topic string, totalBytes, totalLines int, ok bool) {
	if m := cappedTextMetaPattern.FindStringSubmatch(body); m != nil {
		b, err1 := strconv.Atoi(m[1])
		l, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil {
			return m[3], b, l, true
		}
	}
	if m := cappedStructMetaPattern.FindStringSubmatch(body); m != nil {
		b, err1 := strconv.Atoi(m[1])
		l, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil {
			return m[3], b, l, true
		}
	}
	return "", 0, 0, false
}

// foldedStubText builds the compact, deterministic stub shown to the main model once
// a large tool result has been consumed (used). Pure function of its inputs so the
// prefix remains byte-identical across all subsequent steps.
func foldedStubText(name string, totalBytes, totalLines int, topic string) string {
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf(
		"%s%s: %d bytes, %d lines). Call recall_context with topic %q to restore; append #Lstart-end or #find=literal.]",
		foldedStubPrefix, name, totalBytes, totalLines, topic,
	)
}

// storeOutputDict saves an entry in the session active output dictionary.
func (a *App) storeOutputDict(sid session.SessionID, entry *outputDictEntry) {
	if a == nil || sid == "" || entry == nil || entry.topic == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sid)
	if st.outputDict == nil {
		st.outputDict = map[string]*outputDictEntry{}
	}
	st.outputDict[entry.topic] = entry
}

// lookupOutputDict returns an active dictionary entry by topic.
func (a *App) lookupOutputDict(sid session.SessionID, topic string) (*outputDictEntry, bool) {
	if a == nil || sid == "" || topic == "" {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.states[sid]
	if st == nil || len(st.outputDict) == 0 {
		return nil, false
	}
	e, ok := st.outputDict[topic]
	return e, ok
}

// capAndStoreToolResult stores oversized (>toolResultCap) pre-cap raw outputs in the
// session active dictionary and returns the capped canonical JSON payload pointing to
// the stored topic. Payloads within toolResultCap pass through unchanged.
func (a *App) capAndStoreToolResult(sid session.SessionID, toolName, callID string, raw []byte) []byte {
	if len(raw) <= toolResultCap {
		return raw
	}
	fullText := decodeRawToolContent(raw)
	topic := outputTopicBytes(raw)
	a.storeOutputDict(sid, &outputDictEntry{
		topic:    topic,
		text:     fullText,
		rawBytes: len(fullText),
		lines:    lineCount(fullText),
		capped:   true,
		toolName: toolName,
		callID:   callID,
	})
	return capToolResultWithTopic(raw, topic)
}

// gcOutputDict drops dictionary entries whose topic links and originating tool calls
// are no longer reachable in the session active context window (after compaction or
// checkpoint context replacement).
func (a *App) gcOutputDict(sid session.SessionID, activeMsgs []session.Message) {
	if a == nil || sid == "" {
		return
	}
	liveTopics := map[string]bool{}
	liveCalls := map[string]bool{}
	for _, m := range activeMsgs {
		for _, p := range m.Parts {
			if p.Text != "" {
				for _, tok := range outputTopicInlinePattern.FindAllString(p.Text, -1) {
					liveTopics[tok] = true
				}
			}
			if r := p.ToolResult; r != nil {
				if r.CallID != "" {
					liveCalls[r.CallID] = true
				}
				liveTopics[outputTopic(r)] = true
				for _, tok := range outputTopicInlinePattern.FindAllString(resultBodyText(r), -1) {
					liveTopics[tok] = true
				}
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.states[sid]
	if st == nil || len(st.outputDict) == 0 {
		return
	}
	for topic, entry := range st.outputDict {
		if liveTopics[topic] || (entry != nil && entry.callID != "" && liveCalls[entry.callID]) {
			continue
		}
		delete(st.outputDict, topic)
	}
}

func (a *App) gcOutputDictAfterCompaction(sid session.SessionID, evs []event.Event, data event.CompactionData) {
	if a == nil || sid == "" {
		return
	}
	seq := int64(1)
	for _, e := range evs {
		if e.Seq >= seq {
			seq = e.Seq + 1
		}
	}
	raw, _ := json.Marshal(data)
	after := append(append([]event.Event(nil), evs...), event.Event{Seq: seq, Type: event.TypeCompaction, Data: raw})
	a.gcOutputDict(sid, reconstruct(after))
	a.mu.Lock()
	if st := a.states[sid]; st != nil && seq > st.outputDictBoundarySeq {
		st.outputDictBoundarySeq = seq
	}
	a.mu.Unlock()
}

func lastContextBoundarySeq(evs []event.Event) int64 {
	var out int64
	for _, e := range evs {
		switch e.Type {
		case event.TypeCompaction:
			var d event.CompactionData
			if json.Unmarshal(e.Data, &d) == nil && !event.CompactionSummaryError(d.Summary) && e.Seq > out {
				out = e.Seq
			}
		case event.TypeCheckpointContext:
			var d event.CheckpointContextData
			if json.Unmarshal(e.Data, &d) == nil && d.Replace && e.Seq > out {
				out = e.Seq
			}
		}
	}
	return out
}

func (a *App) gcOutputDictIfBoundaryChanged(sid session.SessionID, evs []event.Event, activeMsgs []session.Message) {
	if a == nil || sid == "" {
		return
	}
	boundary := lastContextBoundarySeq(evs)
	if boundary == 0 {
		return
	}
	a.mu.Lock()
	st := a.states[sid]
	need := st != nil && len(st.outputDict) > 0 && boundary > st.outputDictBoundarySeq
	a.mu.Unlock()
	if !need {
		return
	}
	a.gcOutputDict(sid, activeMsgs)
	a.mu.Lock()
	if st := a.states[sid]; st != nil && boundary > st.outputDictBoundarySeq {
		st.outputDictBoundarySeq = boundary
	}
	a.mu.Unlock()
}

// lastAssistantMessageIndex returns the index of the latest assistant message with
// at least one part. Every tool result strictly before this index has been consumed
// (used) by the model to produce a subsequent response.
func lastAssistantMessageIndex(msgs []session.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == session.RoleAssistant && len(msgs[i].Parts) > 0 {
			return i
		}
	}
	return -1
}

// previewCandidates yields top-level non-background tool results that have been consumed
// (used) by a subsequent assistant response, are not referenced as dedup anchors by later
// tool results, and exceed previewThreshold.
func previewCandidates(msgs []session.Message) iter.Seq2[*session.Part, string] {
	return func(yield func(*session.Part, string) bool) {
		lastAssistant := lastAssistantMessageIndex(msgs)
		if lastAssistant < 0 {
			return
		}
		dedupAnchors := dedupReferencedCalls(msgs)
		names := map[string]string{}
		inner := map[string]bool{}
		for i := range msgs {
			m := &msgs[i]
			for j := range m.Parts {
				p := &m.Parts[j]
				if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant {
					if c.Parent != "" {
						inner[c.CallID] = true
					} else {
						names[c.CallID] = c.Name
					}
				}
				if i >= lastAssistant {
					continue
				}
				r := p.ToolResult
				if r == nil || m.Role != session.RoleTool || r.Background || inner[r.CallID] || dedupAnchors[r.CallID] {
					continue
				}
				if len(resultBodyText(r)) <= previewThreshold {
					continue
				}
				name := names[r.CallID]
				if name == "" {
					name = "tool"
				}
				if !yield(p, name) {
					return
				}
			}
		}
	}
}

// allRecallCandidates yields every top-level non-background tool result in the log
// so recall_context can resolve both used folded outputs and unread capped/previewed outputs.
func allRecallCandidates(msgs []session.Message) iter.Seq2[*session.Part, string] {
	return func(yield func(*session.Part, string) bool) {
		names := map[string]string{}
		inner := map[string]bool{}
		for i := range msgs {
			m := &msgs[i]
			for j := range m.Parts {
				p := &m.Parts[j]
				if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant {
					if c.Parent != "" {
						inner[c.CallID] = true
					} else {
						names[c.CallID] = c.Name
					}
				}
				r := p.ToolResult
				if r == nil || m.Role != session.RoleTool || r.Background || inner[r.CallID] {
					continue
				}
				name := names[r.CallID]
				if name == "" {
					name = "tool"
				}
				if !yield(p, name) {
					return
				}
			}
		}
	}
}

func renderMCPJSONPreview(r *session.ToolResult, topic string) json.RawMessage {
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

// Share rendered folded stubs and MCP previews between compaction sizing and the live request.
// The cache lives for one request and never mutates stored tool data.
type resultPreviews map[string]json.RawMessage

func (cache resultPreviews) apply(msgs []session.Message) {
	cache.applyAllowed(msgs, true, true)
}

func (cache resultPreviews) applyAllowed(msgs []session.Message, allowFold, allowMCP bool) {
	if !allowFold && !allowMCP {
		return
	}
	lastAssistant := lastAssistantMessageIndex(msgs)
	dedupAnchors := dedupReferencedCalls(msgs)
	names := map[string]string{}
	inner := map[string]bool{}
	for i := range msgs {
		m := &msgs[i]
		for j := range m.Parts {
			p := &m.Parts[j]
			if c := p.ToolCall; c != nil && m.Role == session.RoleAssistant {
				if c.Parent != "" {
					inner[c.CallID] = true
				} else {
					names[c.CallID] = c.Name
				}
			}
			r := p.ToolResult
			if r == nil || m.Role != session.RoleTool || r.Background || inner[r.CallID] {
				continue
			}
			name := names[r.CallID]
			if name == "" {
				name = "tool"
			}
			used := lastAssistant >= 0 && i < lastAssistant
			if used {
				if !allowFold || dedupAnchors[r.CallID] {
					continue
				}
				body := resultBodyText(r)
				if len(body) <= previewThreshold {
					continue
				}
				topic, totalBytes, totalLines, capped := extractCappedMeta(body)
				if !capped {
					topic = outputTopic(r)
					totalBytes = len(body)
					totalLines = lineCount(body)
				}
				key := "fold:" + name + ":" + topic
				content, ok := cache[key]
				if !ok {
					content, _ = json.Marshal(foldedStubText(name, totalBytes, totalLines, topic))
					cache[key] = content
				}
				if content != nil {
					cp := *r
					cp.Content = content
					p.ToolResult = &cp
				}
				continue
			}
			if allowMCP && isMCPTool(name) && len(r.Content) > previewThreshold && !isCappedToolResult(r.Content) {
				topic := outputTopic(r)
				key := "mcp:" + name + ":" + topic
				content, ok := cache[key]
				if !ok {
					content = renderMCPJSONPreview(r, topic)
					cache[key] = content
				}
				if content != nil {
					cp := *r
					cp.Content = content
					p.ToolResult = &cp
				}
			}
		}
	}
}

func selectRecalledOutput(text string, rawJSON []byte, selector string) (string, error) {
	if selector == "" {
		return text, nil
	}
	if strings.HasPrefix(selector, "/") {
		doc := rawJSON
		if len(doc) == 0 {
			trimmed := bytes.TrimSpace([]byte(text))
			if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
				doc = trimmed
			}
		}
		if len(doc) > 0 {
			return selectJSONOutput(doc, selector)
		}
	}
	return selectOutput(text, selector)
}

func recallOutput(evs []event.Event, query string, guard *runGuard) (string, error) {
	return (*App)(nil).recallOutput("", evs, query, guard)
}

func (a *App) recallOutput(sid session.SessionID, evs []event.Event, query string, guard *runGuard) (string, error) {
	topic, selector, partial := strings.Cut(query, "#")
	// 1. Active harness dictionary hit (includes full pre-cap oversized raw outputs).
	if entry, ok := a.lookupOutputDict(sid, topic); ok {
		text := entry.text
		if partial && selector != "" {
			var err error
			text, err = selectRecalledOutput(text, nil, selector)
			if err != nil {
				return "", err
			}
		} else if entry.capped && len(text) > recallRenderCap {
			text = truncateContextBytes(text, recallRenderCap) + fmt.Sprintf(
				"\n\n[oversized output %s (%d bytes, %d lines) truncated in full recall — call recall_context with %q+#Lstart-end or #find=literal for specific sections]",
				topic, entry.rawBytes, entry.lines, topic)
		}
		if guard != nil {
			if ok, why := guard.allowRecall(query); !ok {
				return why, nil
			}
		}
		return text, nil
	}
	// 2. Fallback to canonical session event log (survives restarts for non-capped outputs).
	for part, name := range allRecallCandidates(reconstructWhole(evs)) {
		r := part.ToolResult
		body := resultBodyText(r)
		if outputTopic(r) == topic {
			text := body
			var doc []byte
			if isMCPTool(name) {
				doc, _ = extractMCPJSON(r.Content)
			}
			if partial && selector != "" {
				var err error
				text, err = selectRecalledOutput(text, doc, selector)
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
		if cappedTopic, totalBytes, totalLines, ok := extractCappedMeta(body); ok && cappedTopic == topic {
			if guard != nil {
				if ok, why := guard.allowRecall(query); !ok {
					return why, nil
				}
			}
			return fmt.Sprintf(
				"[Stored oversized output %s (%d bytes, %d lines) expired from memory (e.g. after restart or compaction). Only the truncated prefix remains in the session log; re-run the tool with a narrower range or filter (read offset/limit, grep, head/tail) to inspect omitted sections.]",
				topic, totalBytes, totalLines), nil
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
			body := lines[i-1]
			if search && i == n && len(body) > 2000 {
				if pos := strings.Index(body, needle); pos > 200 {
					lo := pos - 200
					for lo < len(body) && !utf8.RuneStart(body[lo]) {
						lo++
					}
					body = "…" + body[lo:]
				}
			}
			line := fmt.Sprintf("%d | %s\n", i, body)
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
