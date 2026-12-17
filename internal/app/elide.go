package app

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// elisionCandidate summarizes what the session log proves about one active tool result:
//   - delivered: the result was sent to the model and followed by a normally committed
//     assistant response (non-blank text or a top-level tool call, not invalidated by a
//     cut, error, retry, or cancellation).
//   - evidenced: a normally committed follow-up assistant text preserved concrete evidence
//     from this result (not merely whitespace or a silent next tool call).
//   - unresolvedError: the result failed (IsError or MayHaveRun) and no later matching
//     successful call or human resolution has cleared it.
type elisionCandidate struct {
	seq             int64
	callID          string
	toolName        string
	bytes           int
	batchID         int
	delivered       bool
	evidenced       bool
	isError         bool
	mayHaveRun      bool
	unresolvedError bool
	targetKey       string
	identityKey     string
	anchors         resultAnchors
	uniqueAssigned  bool
	uniqueStrong    []string
	uniqueTerms     []string
}

type resultAnchors struct {
	strong []string
	terms  []string
}

type elisionAnalysis struct {
	results     []elisionCandidate
	already     map[string]bool
	lastBatchID int
}

type pendingAssistantResp struct {
	msgID           string
	texts           []string
	hasNonBlankText bool
	hasToolCall     bool
}

type toolOutcomeRecord struct {
	seq        int64
	toolName   string
	targetKey  string
	isError    bool
	mayHaveRun bool
}

// analyzeElisionCandidates replays the event log to classify every active tool result
// before budget-driven elision chooses which ones can safely be stubbed.
func analyzeElisionCandidates(evs []event.Event, activeResults map[string]int) elisionAnalysis {
	inner := map[string]bool{}
	calls := map[string]*session.ToolCall{}
	already := map[string]bool{}
	resolvedCalls := map[string]bool{}

	var allOutcomes []toolOutcomeRecord
	var results []elisionCandidate
	var pendingBatch []int
	var openResp *pendingAssistantResp

	nextBatchID := 0
	inResultBatch := false
	userIntervened := false

	commitOpenResp := func() {
		if openResp == nil {
			return
		}
		resp := openResp
		openResp = nil
		if !resp.hasNonBlankText && !resp.hasToolCall {
			// Whitespace-only text or reasoning alone is not a committed response.
			return
		}
		fullText := strings.Join(resp.texts, "\n")
		if len(pendingBatch) > 0 {
			assignBatchUniqueAnchors(results, pendingBatch)
			for _, idx := range pendingBatch {
				results[idx].delivered = true
			}
			if resp.hasNonBlankText {
				if len(pendingBatch) == 1 && !userIntervened {
					results[pendingBatch[0]].evidenced = true
				} else {
					for _, idx := range pendingBatch {
						if matchesResultEvidence(results[idx], fullText) {
							results[idx].evidenced = true
						}
					}
				}
			}
			pendingBatch = nil
			userIntervened = false
		}
		if resp.hasNonBlankText {
			// A later committed explanation can preserve evidence for an earlier
			// delivered-but-unevidenced result (for example after a text-less tool call
			// or a partial parallel explanation) when it cites that result's anchors.
			for i := range results {
				if results[i].delivered && !results[i].evidenced && matchesResultEvidence(results[i], fullText) {
					results[i].evidenced = true
				}
			}
		}
	}

	invalidateOpenResp := func() {
		openResp = nil
		inResultBatch = false
	}

	for _, ev := range evs {
		switch ev.Type {
		case event.TypeResultElided:
			var d event.ResultElidedData
			if json.Unmarshal(ev.Data, &d) == nil && d.CallID != "" {
				already[d.CallID] = true
			}

		case event.TypeToolResolved:
			var d event.ToolResolvedData
			if json.Unmarshal(ev.Data, &d) == nil && d.CallID != "" && d.Verdict != "" && d.Verdict != "deferred" {
				resolvedCalls[d.CallID] = true
			}

		case event.TypeError, event.TypePromptAbandoned:
			invalidateOpenResp()

		case event.TypeTurnFinished:
			var d event.TurnFinishedData
			if len(ev.Data) > 0 && json.Unmarshal(ev.Data, &d) != nil {
				invalidateOpenResp()
				continue
			}
			if (ev.Actor.Kind == event.ActorSystem && d.Usage == (event.Usage{}) && d.Held == nil) || d.Unverified {
				// Teardown finish from cancellation/error or an unverified stop does not
				// count as a normally committed response.
				invalidateOpenResp()
			} else {
				commitOpenResp()
				inResultBatch = false
			}

		case event.TypePromptSubmitted:
			var d event.PromptSubmittedData
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			if ev.Actor.Kind == event.ActorSystem && isCutSystemNote(d.Parts) {
				invalidateOpenResp()
				continue
			}
			commitOpenResp()
			inResultBatch = false
			if ev.Actor.Kind == event.ActorUser && len(pendingBatch) > 0 {
				userIntervened = true
			}

		case event.TypePartAppended:
			var d event.PartAppendedData
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			if c := d.Part.ToolCall; c != nil && c.Parent != "" {
				inner[c.CallID] = true
				continue
			}
			if r := d.Part.ToolResult; r != nil && inner[r.CallID] {
				continue
			}
			if d.Role == session.RoleAssistant {
				switch {
				case d.Part.ToolCall != nil:
					calls[d.Part.ToolCall.CallID] = d.Part.ToolCall
					if openResp != nil && openResp.msgID != d.MessageID {
						commitOpenResp()
					}
					if openResp == nil {
						openResp = &pendingAssistantResp{msgID: d.MessageID}
					}
					openResp.hasToolCall = true
					inResultBatch = false

				case d.Part.Kind == session.PartText:
					if openResp != nil && openResp.msgID != d.MessageID {
						commitOpenResp()
					}
					if openResp == nil {
						openResp = &pendingAssistantResp{msgID: d.MessageID}
					}
					if hasMeaningfulText(d.Part.Text) {
						openResp.hasNonBlankText = true
						openResp.texts = append(openResp.texts, d.Part.Text)
					}
					inResultBatch = false

				case d.Part.Kind == session.PartReasoning:
					inResultBatch = false
				}
			}
			if r := d.Part.ToolResult; r != nil {
				commitOpenResp()
				call := calls[r.CallID]
				toolName := ""
				var toolArgs json.RawMessage
				if call != nil {
					toolName = call.Name
					toolArgs = call.Args
				}
				targetKey, identityKey := toolTargetAndIdentity(toolName, toolArgs)
				allOutcomes = append(allOutcomes, toolOutcomeRecord{
					seq:        ev.Seq,
					toolName:   toolName,
					targetKey:  targetKey,
					isError:    r.IsError,
					mayHaveRun: r.MayHaveRun,
				})
				if activeResults[r.CallID] <= 0 {
					continue
				}
				if !inResultBatch {
					nextBatchID++
					inResultBatch = true
				}
				results = append(results, elisionCandidate{
					seq:         ev.Seq,
					callID:      r.CallID,
					toolName:    toolName,
					bytes:       len(r.Content),
					batchID:     nextBatchID,
					isError:     r.IsError,
					mayHaveRun:  r.MayHaveRun,
					targetKey:   targetKey,
					identityKey: identityKey,
					anchors:     extractResultAnchors(call, r.Content),
				})
				pendingBatch = append(pendingBatch, len(results)-1)
			}
		}
	}

	commitOpenResp()

	// Resolve error protection: an error or mayHaveRun result stays protected unless a
	// later matching call succeeded or a human resolved the uncertain call.
	for i := range results {
		c := &results[i]
		if !c.isError && !c.mayHaveRun {
			continue
		}
		if c.mayHaveRun && resolvedCalls[c.callID] {
			continue
		}
		if !errorResolvedByLaterOutcome(*c, allOutcomes) {
			c.unresolvedError = true
		}
	}

	lastBatchID := 0
	if len(results) > 0 {
		lastBatchID = results[len(results)-1].batchID
	}
	return elisionAnalysis{
		results:     results,
		already:     already,
		lastBatchID: lastBatchID,
	}
}

func (c elisionCandidate) protected(already map[string]bool, lastBatchID int) bool {
	return c.callID == "" || already[c.callID] || c.batchID == lastBatchID || !c.delivered || c.unresolvedError
}

func isCutSystemNote(parts []session.Part) bool {
	for _, p := range parts {
		if p.Kind != session.PartText {
			continue
		}
		if strings.Contains(p.Text, cutByOutputCapNote) ||
			strings.Contains(p.Text, cutBeforeActingNote) ||
			strings.Contains(p.Text, cutByLostStreamNote) {
			return true
		}
	}
	return false
}

// hasMeaningfulText reports whether s carries non-whitespace alphanumeric/CJK content.
// Pure whitespace or punctuation-only filler is never treated as a committed explanation.
func hasMeaningfulText(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func errorResolvedByLaterOutcome(c elisionCandidate, outcomes []toolOutcomeRecord) bool {
	if c.toolName == "" || c.targetKey == "" {
		return false
	}
	for _, o := range outcomes {
		if o.seq <= c.seq || o.isError || o.mayHaveRun {
			continue
		}
		if o.toolName == c.toolName && o.targetKey == c.targetKey {
			return true
		}
	}
	return false
}

func toolTargetAndIdentity(toolName string, args json.RawMessage) (targetKey, identityKey string) {
	trimmedArgs := strings.TrimSpace(string(args))
	if toolName != "" && trimmedArgs != "" && trimmedArgs != "{}" {
		identityKey = toolName + ":" + trimmedArgs
	}
	if len(args) == 0 {
		return "", identityKey
	}
	var obj map[string]any
	if json.Unmarshal(args, &obj) != nil {
		return "", identityKey
	}
	for _, key := range []string{"path", "file", "file_path", "filepath", "target", "dir", "directory", "command", "cmd", "pattern", "query", "topic", "url"} {
		if v, ok := obj[key].(string); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				if key == "path" || key == "file" || key == "file_path" || key == "filepath" || key == "target" || key == "dir" || key == "directory" {
					v = normalizeAnchorPath(v)
				}
				return key + "=" + strings.ToLower(v), identityKey
			}
		}
	}
	if trimmedArgs != "" && trimmedArgs != "{}" {
		return "args=" + strings.ToLower(trimmedArgs), identityKey
	}
	return "", identityKey
}

func normalizeAnchorPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimSuffix(p, "/...")
	return strings.TrimSuffix(p, "/")
}

func assignBatchUniqueAnchors(results []elisionCandidate, batch []int) {
	if len(batch) == 1 {
		idx := batch[0]
		results[idx].uniqueAssigned = true
		results[idx].uniqueStrong = results[idx].anchors.strong
		results[idx].uniqueTerms = results[idx].anchors.terms
		return
	}
	// Count how many distinct calls in this batch claim each anchor so shared paths or
	// boilerplate identifiers cannot falsely attribute one call's mention to another.
	strongOwners := map[string]map[string]bool{}
	termOwners := map[string]map[string]bool{}
	ownerID := func(i int) string {
		if results[i].identityKey != "" {
			return results[i].identityKey
		}
		return results[i].callID
	}
	for _, idx := range batch {
		id := ownerID(idx)
		for _, a := range results[idx].anchors.strong {
			if strongOwners[a] == nil {
				strongOwners[a] = map[string]bool{}
			}
			strongOwners[a][id] = true
		}
		for _, a := range results[idx].anchors.terms {
			if termOwners[a] == nil {
				termOwners[a] = map[string]bool{}
			}
			termOwners[a][id] = true
		}
	}
	for _, idx := range batch {
		var us, ut []string
		for _, a := range results[idx].anchors.strong {
			if len(strongOwners[a]) == 1 {
				us = append(us, a)
			}
		}
		for _, a := range results[idx].anchors.terms {
			if len(termOwners[a]) == 1 {
				ut = append(ut, a)
			}
		}
		results[idx].uniqueAssigned = true
		results[idx].uniqueStrong = us
		results[idx].uniqueTerms = ut
	}
}

func matchesResultEvidence(c elisionCandidate, text string) bool {
	lower := strings.ToLower(text)
	strong := c.anchors.strong
	terms := c.anchors.terms
	if c.uniqueAssigned {
		strong = c.uniqueStrong
		terms = c.uniqueTerms
	}
	for _, a := range strong {
		if containsAnchor(lower, a) {
			return true
		}
	}
	matched := 0
	for _, a := range terms {
		if containsAnchor(lower, a) {
			matched++
			if matched >= 2 {
				return true
			}
		}
	}
	return false
}

func containsAnchor(lowerText, anchor string) bool {
	if anchor == "" || !strings.Contains(lowerText, anchor) {
		return false
	}
	// Non-ASCII anchors (e.g. Korean words) match across agglutinative suffixes/particles.
	if !isPureASCII(anchor) {
		return true
	}
	start := 0
	for {
		i := strings.Index(lowerText[start:], anchor)
		if i < 0 {
			return false
		}
		pos := start + i
		end := pos + len(anchor)
		leftOK := pos == 0 || !isASCIIIdentByte(lowerText[pos-1])
		rightOK := end == len(lowerText) || !isASCIIIdentByte(lowerText[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isASCIIIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func extractResultAnchors(call *session.ToolCall, raw json.RawMessage) resultAnchors {
	strongSeen := map[string]bool{}
	termSeen := map[string]bool{}
	var strong, terms []string

	addStrong := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.Trim(s, "'\"`()[]{},;:!?<>.")
		if len(s) < 3 || strongSeen[s] || elideStopwords[s] {
			return
		}
		strongSeen[s] = true
		strong = append(strong, s)
	}
	addPath := func(p string) {
		p = normalizeAnchorPath(p)
		if p == "" || p == "." {
			return
		}
		addStrong(p)
		parts := strings.Split(p, "/")
		if len(parts) >= 2 {
			addStrong(parts[len(parts)-2] + "/" + parts[len(parts)-1])
		}
		base := filepath.Base(p)
		if len(base) >= 4 && (strings.Contains(base, ".") || len(base) >= 5) {
			addStrong(base)
		}
	}
	addTerm := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || termSeen[s] || strongSeen[s] || elideStopwords[s] {
			return
		}
		if isPureASCII(s) {
			if len(s) < 5 {
				return
			}
		} else if utf8.RuneCountInString(s) < 2 {
			return
		}
		termSeen[s] = true
		terms = append(terms, s)
	}

	// 1. Anchors from ToolCall arguments.
	if call != nil && len(call.Args) > 0 {
		var obj map[string]any
		if json.Unmarshal(call.Args, &obj) == nil {
			for _, key := range []string{"path", "file", "file_path", "filepath", "target", "dir", "directory", "root", "cwd"} {
				if v, ok := obj[key].(string); ok && v != "" {
					addPath(v)
				}
			}
			for _, key := range []string{"pattern", "glob", "query", "topic", "symbol", "name", "id", "key", "url", "ref", "branch"} {
				if v, ok := obj[key].(string); ok && v != "" {
					addStrong(v)
				}
			}
			for _, key := range []string{"command", "cmd"} {
				if v, ok := obj[key].(string); ok && v != "" {
					for _, tok := range strings.Fields(v) {
						tok = strings.Trim(tok, "'\"`()[]{},;|&")
						if tok == "" || strings.HasPrefix(tok, "-") {
							continue
						}
						if strings.Contains(tok, "/") || strings.Contains(tok, ".") {
							addPath(tok)
						} else if isDistinctiveIdentifier(tok) || len(tok) >= 5 {
							addStrong(tok)
						}
					}
				}
			}
		}
	}

	// 2. Anchors from ToolResult text (bounded head+tail sample so large outputs stay cheap).
	text := resultText(raw)
	if len(text) > 20*1024 {
		text = text[:16*1024] + "\n" + text[len(text)-4*1024:]
	}
	const maxStrong, maxTerms = 64, 64
	for _, rawTok := range strings.FieldsFunc(text, isAnchorSeparator) {
		if len(strong) >= maxStrong && len(terms) >= maxTerms {
			break
		}
		tok := strings.Trim(rawTok, "'\"`()[]{},;!?<>.")
		if tok == "" {
			continue
		}
		// Strip trailing :line or :line:col from path/file references, and trailing colons.
		if idx := strings.IndexByte(tok, ':'); idx > 0 {
			suffix := tok[idx+1:]
			if len(suffix) > 0 && suffix[0] >= '0' && suffix[0] <= '9' {
				tok = tok[:idx]
			}
		}
		tok = strings.Trim(tok, ":")
		if tok == "" {
			continue
		}
		if len(strong) < maxStrong {
			if looksLikeAnchorPath(tok) {
				addPath(tok)
				continue
			}
			if isDistinctiveIdentifier(tok) {
				addStrong(tok)
				continue
			}
		}
		if len(terms) < maxTerms {
			addTerm(tok)
		}
	}
	return resultAnchors{strong: strong, terms: terms}
}

func isAnchorSeparator(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '(', ')', '[', ']', '{', '}', ',', ';', '"', '\'', '`', '=', '<', '>', '|', '\\':
		return true
	}
	return false
}

func looksLikeAnchorPath(tok string) bool {
	if len(tok) < 4 || strings.HasPrefix(tok, "http://") || strings.HasPrefix(tok, "https://") {
		return false
	}
	if strings.Contains(tok, "/") {
		// Require at least one letter so dates/ratios like 1/2 or 2026/12/17 are excluded.
		for _, r := range tok {
			if unicode.IsLetter(r) {
				return true
			}
		}
		return false
	}
	if dot := strings.LastIndexByte(tok, '.'); dot > 0 && dot < len(tok)-1 {
		ext := strings.ToLower(tok[dot+1:])
		switch ext {
		case "go", "ts", "tsx", "js", "jsx", "py", "rs", "java", "kt", "md", "json", "yaml", "yml", "toml", "sql", "sh", "css", "html", "txt", "log", "xml", "proto", "lua":
			return true
		}
	}
	return false
}

func isDistinctiveIdentifier(tok string) bool {
	if len(tok) < 5 || !isPureASCII(tok) {
		return false
	}
	hasLower, hasUpper, hasDigit, hasSep := false, false, false, false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '_' || c == '-':
			hasSep = true
		default:
			return false
		}
	}
	if !hasLower && !hasUpper {
		return false
	}
	// CamelCase/PascalCase (e.g. validateToken, TestFoo), snake_case/UPPER_SNAKE
	// (e.g. max_retries, ALPHA_MARKER), or hyphenated code/case IDs (e.g. CASE-259).
	if hasUpper && hasLower && tok[0] >= 'a' && tok[0] <= 'z' {
		return true // camelCase
	}
	if hasUpper && hasLower {
		// PascalCase with at least a second uppercase letter (e.g. TestFoo, CompactionData).
		uppers := 0
		for i := 0; i < len(tok); i++ {
			if tok[i] >= 'A' && tok[i] <= 'Z' {
				uppers++
			}
		}
		if uppers >= 2 {
			return true
		}
	}
	if hasSep && (hasLower || hasUpper) {
		return true
	}
	if hasUpper && hasDigit {
		return true
	}
	return false
}

var elideStopwords = map[string]bool{
	// Common shell/tool/code boilerplate that appears across unrelated outputs.
	"true": true, "false": true, "null": true, "nil": true,
	"func": true, "return": true, "const": true, "import": true, "package": true,
	"struct": true, "interface": true, "string": true, "error": true, "context": true,
	"bytes": true, "lines": true, "output": true, "result": true, "results": true,
	"command": true, "status": true, "passed": true, "failed": true, "stdout": true, "stderr": true,
	"bash": true, "read": true, "grep": true, "glob": true, "list": true, "edit": true, "write": true,
	"echo": true, "test": true, "tests": true, "file": true, "files": true,
	"the": true, "and": true, "for": true, "with": true, "from": true, "that": true, "this": true,
	"have": true, "were": true, "been": true, "into": true, "about": true, "after": true,
	"확인": true, "완료": true, "진행": true, "결과": true, "내용": true, "파일": true, "다음": true, "작업": true, "오류": true,
}
