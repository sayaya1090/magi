package app

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/lexical"
	"github.com/sayaya1090/magi/internal/core/session"
)

// accumulatedRecallTopics walks valid compaction events in log order and collects
// both the formatted recallHint labels and the raw recallable topic keys, matching
// reconstruct's deduplication order.
func accumulatedRecallTopics(evs []event.Event) (labels, topics []string) {
	seen := map[string]bool{}
	for _, ev := range evs {
		if ev.Type != event.TypeCompaction {
			continue
		}
		var d event.CompactionData
		if json.Unmarshal(ev.Data, &d) != nil || event.CompactionSummaryError(d.Summary) {
			continue
		}
		for _, sh := range d.Shards {
			if sh.Topic == "" || seen[sh.Topic] {
				continue
			}
			seen[sh.Topic] = true
			label := `"` + sh.Topic + `"`
			if sh.Brief != "" {
				label += " — " + sh.Brief
			}
			labels = append(labels, label)
			topics = append(topics, sh.Topic)
		}
	}
	return labels, topics
}

// validRecallTopics returns the ordered unique shard topics that recall_context
// can resolve once the pending compaction with shards is committed.
func validRecallTopics(evs []event.Event, shards []event.ContextShard) []string {
	_, prior := accumulatedRecallTopics(evs)
	seen := make(map[string]bool, len(prior)+len(shards))
	out := make([]string, 0, len(prior)+len(shards))
	for _, t := range prior {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, sh := range shards {
		if sh.Topic != "" && !seen[sh.Topic] {
			seen[sh.Topic] = true
			out = append(out, sh.Topic)
		}
	}
	return out
}

// measureCompaction measures the post-compaction reconstructed history total and
// attributes it into summary body, accumulated recall hint, retained recent
// messages, and fixed prompt overhead.
func measureCompaction(evs []event.Event, data event.CompactionData, fixedTokens, briefCap int) (int, *event.CompactionBreakdown) {
	seq := int64(1)
	for _, e := range evs {
		if e.Seq >= seq {
			seq = e.Seq + 1
		}
	}
	raw, _ := json.Marshal(data)
	after := append(append([]event.Event(nil), evs...), event.Event{Seq: seq, Type: event.TypeCompaction, Data: raw})
	msgs := reconstruct(after)
	tokensAfter := estimateTokens("", msgs)

	labels, _ := accumulatedRecallTopics(after)
	summaryText := data.Summary
	if summaryText != "" {
		summaryText = briefHeader + "\n\n" + summaryText
	}
	hintText := recallHint(labels)
	var recent []session.Message
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "compaction-") {
			continue
		}
		recent = append(recent, m)
	}
	bd := &event.CompactionBreakdown{
		Summary:     len(summaryText) / 4,
		RecallHint:  len(hintText) / 4,
		Recent:      estimateTokens("", recent),
		Fixed:       fixedTokens,
		BriefTokens: briefTokens(data.Summary),
		BriefCap:    briefCap,
	}
	return tokensAfter, bd
}

// fixedPromptTokens estimates the immutable system prompt and tool catalog size
// when the caller did not already assemble the live system prompt (e.g. manual
// /compact or overflow fold).
func (a *App) fixedPromptTokens(sid session.SessionID, s session.Session, agent AgentSpec, evs []event.Event) int {
	sys := a.systemFor(agent, s.Workdir)
	if dir := a.sessionLangDirective(sid, a.liveEvents(sid, evs)); dir != "" {
		sys = dir + "\n\n" + sys
	}
	shownSk, omittedSk := selectPromptSkills(a.availableSkills(s.Workdir), taskSeedText(evs), a.maxPromptSkills())
	sys += renderSkillBlockSelected(shownSk, omittedSk)
	specs := a.sessionToolSpecs(sid, agent)
	return estimateTokens(sys, nil) + toolSpecTokens(specs)
}

type briefSectionKind int

const (
	sectionOther briefSectionKind = iota
	sectionRequest
	sectionDecisions
	sectionDone
	sectionOpen
	sectionNames
)

type briefItem struct {
	text        string
	protected   bool
	omission    bool
	omittedN    int
	citedTopics []string
}

type briefSection struct {
	kind    briefSectionKind
	heading string
	inline  string // separator between heading and first inline body item when heading carried inline text
	items   []briefItem
	raw     string // original body when non-Done or unparsed
}

var (
	leadingNumberRe   = regexp.MustCompile(`^\d+\s*[.)]\s*`)
	bulletPrefixRe    = regexp.MustCompile(`^(\s*)(?:[-*•]|\d+[.)])\s+`)
	omissionMarkerRe  = regexp.MustCompile(`^(?:[-*•]\s*)?\[(?:이전 완료 이력 (\d+)건 축소|(\d+) earlier completed item\(s\) collapsed)[^\]]*\]$`)
	quotedTopicRe     = regexp.MustCompile(`"([^"]+)"`)
	headingSepPattern = []string{" — ", " – ", " - ", ": "}
)

// reduceBriefForBudget deterministically shrinks an over-budget running brief
// before (or without) spending a condense LLM call:
//  1. Deduplicates repeated completed (Done) items across accumulated folds.
//  2. Collapses older non-protected Done items oldest-first while preserving
//     goals (Request), decisions/rationale (Decisions), unresolved errors and
//     remaining verification conditions (Open), exact names (Names), and any
//     unclassified prose or protected Done items. Emits a single coalesced note
//     citing only verified recall_context topics present in validRecallTopics.
//  3. If still over cap, removes exact-duplicate items repeated across appended
//     Request/Decisions/Open/Names sections without ever dropping unique items
//     or arbitrarily truncating protected text.
func reduceBriefForBudget(brief string, capTokens int, recallTopics []string) (string, bool) {
	if capTokens <= 0 || briefTokens(brief) <= capTokens {
		return brief, false
	}
	sections := parseBriefSections(brief)
	if len(sections) == 0 {
		return brief, false
	}

	validSet := make(map[string]bool, len(recallTopics))
	for _, t := range recallTopics {
		if t != "" {
			validSet[t] = true
		}
	}
	changed := false
	priorOmitted := 0
	var cited []string
	citedSeen := map[string]bool{}
	addCited := func(topic string) {
		if topic == "" || !validSet[topic] || citedSeen[topic] {
			return
		}
		citedSeen[topic] = true
		cited = append(cited, topic)
	}

	// Absorb any prior omission markers so repeated compactions coalesce into
	// one accurate note instead of stacking markers.
	for si := range sections {
		if sections[si].kind != sectionDone {
			continue
		}
		kept := sections[si].items[:0]
		for _, it := range sections[si].items {
			if it.omission {
				priorOmitted += it.omittedN
				for _, t := range it.citedTopics {
					addCited(t)
				}
				continue
			}
			kept = append(kept, it)
		}
		sections[si].items = kept
	}

	// Stage 1: deduplicate repeated non-protected Done items across folds,
	// keeping the newest occurrence.
	lastSeen := map[string][2]int{}
	for si := range sections {
		if sections[si].kind != sectionDone {
			continue
		}
		for ii, it := range sections[si].items {
			if it.protected {
				continue
			}
			key := normalizeBriefItem(it.text)
			if key != "" {
				lastSeen[key] = [2]int{si, ii}
			}
		}
	}
	for si := range sections {
		if sections[si].kind != sectionDone {
			continue
		}
		kept := make([]briefItem, 0, len(sections[si].items))
		for ii, it := range sections[si].items {
			if !it.protected {
				key := normalizeBriefItem(it.text)
				if key != "" && lastSeen[key] != [2]int{si, ii} {
					changed = true
					continue
				}
			}
			kept = append(kept, it)
		}
		sections[si].items = kept
	}

	newlyCollapsed := 0
	placeOmissionNote := func(secs []briefSection, totalOmitted int, topics []string) string {
		var copySecs []briefSection
		copySecs = append(copySecs, secs...)
		if totalOmitted > 0 {
			note := formatOmissionNote(brief, totalOmitted, topics, recallTopics)
			lastDone := -1
			for i := len(copySecs) - 1; i >= 0; i-- {
				if copySecs[i].kind == sectionDone {
					lastDone = i
					break
				}
			}
			if lastDone >= 0 {
				items := append([]briefItem(nil), copySecs[lastDone].items...)
				items = append(items, briefItem{text: note, omission: true, omittedN: totalOmitted})
				copySecs[lastDone].items = items
			}
		}
		return renderBriefSections(copySecs)
	}

	rendered := placeOmissionNote(sections, priorOmitted, cited)

	// Stage 2: while still over cap, collapse older non-protected Done items
	// oldest-first and retain verified recall_context topics.
	if briefTokens(rendered) > capTokens {
		for si := range sections {
			if sections[si].kind != sectionDone {
				continue
			}
			for ii := 0; ii < len(sections[si].items); {
				if briefTokens(rendered) <= capTokens {
					break
				}
				it := sections[si].items[ii]
				if it.protected {
					ii++
					continue
				}
				for _, t := range matchRecallTopics(it.text, recallTopics) {
					addCited(t)
				}
				sections[si].items = append(sections[si].items[:ii], sections[si].items[ii+1:]...)
				newlyCollapsed++
				changed = true
				rendered = placeOmissionNote(sections, priorOmitted+newlyCollapsed, cited)
			}
			if briefTokens(rendered) <= capTokens {
				break
			}
		}
	}

	// Stage 3: if still over cap, remove ONLY exact-duplicate items across
	// repeated Request/Decisions/Open/Names blocks (zero unique content lost).
	if briefTokens(rendered) > capTokens {
		if dedupProtectedSections(sections) {
			changed = true
			rendered = placeOmissionNote(sections, priorOmitted+newlyCollapsed, cited)
		}
	}

	if !changed {
		return brief, false
	}
	// Never adopt a deterministic rewrite that made the brief longer.
	if briefTokens(rendered) >= briefTokens(brief) {
		return brief, false
	}
	return rendered, true
}

func dedupProtectedSections(sections []briefSection) bool {
	changed := false
	for _, kind := range []briefSectionKind{sectionRequest, sectionDecisions, sectionOpen, sectionNames} {
		lastSeen := map[string][2]int{}
		for si := range sections {
			if sections[si].kind != kind {
				continue
			}
			for ii, it := range sections[si].items {
				key := normalizeBriefItem(it.text)
				if key != "" {
					lastSeen[key] = [2]int{si, ii}
				}
			}
		}
		for si := range sections {
			if sections[si].kind != kind {
				continue
			}
			kept := make([]briefItem, 0, len(sections[si].items))
			for ii, it := range sections[si].items {
				key := normalizeBriefItem(it.text)
				if key != "" && lastSeen[key] != [2]int{si, ii} {
					changed = true
					continue
				}
				kept = append(kept, it)
			}
			sections[si].items = kept
		}
	}
	return changed
}

func parseBriefSections(brief string) []briefSection {
	lines := strings.Split(brief, "\n")
	var sections []briefSection
	var cur *briefSection
	var buf []string

	flush := func() {
		if cur == nil {
			return
		}
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		if cur.kind == sectionOther {
			cur.raw = body
		} else {
			cur.items = splitSectionItems(body, cur.kind == sectionDone)
		}
		sections = append(sections, *cur)
		cur = nil
		buf = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[this summary is INCOMPLETE") {
			flush()
			cur = &briefSection{kind: sectionOther}
			buf = []string{line}
			continue
		}
		if kind, heading, sep, inline, ok := classifyBriefHeading(line); ok {
			flush()
			cur = &briefSection{kind: kind, heading: heading, inline: sep}
			if inline != "" {
				buf = []string{inline}
			}
			continue
		}
		if cur == nil {
			cur = &briefSection{kind: sectionOther}
		}
		buf = append(buf, line)
	}
	flush()
	return sections
}

func classifyBriefHeading(line string) (kind briefSectionKind, heading, sep, inline string, ok bool) {
	// Indented or bullet lines are list items, never section headings.
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return sectionOther, "", "", "", false
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return sectionOther, "", "", "", false
	}
	if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "• ") {
		return sectionOther, "", "", "", false
	}

	headPart := trimmed
	for _, candidateSep := range headingSepPattern {
		if left, right, found := strings.Cut(trimmed, candidateSep); found {
			headPart = left
			sep = candidateSep
			inline = strings.TrimSpace(right)
			break
		}
	}
	if sep == "" && strings.HasSuffix(headPart, ":") {
		headPart = strings.TrimSuffix(headPart, ":")
	}

	label := cleanHeadingLabel(headPart)
	if label == "" || utf8.RuneCountInString(label) > 48 {
		return sectionOther, "", "", "", false
	}
	k := matchSectionKind(label)
	if k == sectionOther {
		return sectionOther, "", "", "", false
	}
	if inline != "" {
		return k, strings.TrimSpace(headPart), sep, inline, true
	}
	return k, trimmed, "", "", true
}

func cleanHeadingLabel(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "*_`")
	s = strings.TrimSpace(s)
	s = leadingNumberRe.ReplaceAllString(s, "")
	s = strings.Trim(s, "*_`:")
	return strings.TrimSpace(s)
}

func matchSectionKind(label string) briefSectionKind {
	norm := lexical.Normalize(label)
	// Support bilingual headings like "done (완료)" or "완료 / done".
	parts := strings.FieldsFunc(norm, func(r rune) bool {
		return r == '(' || r == ')' || r == '/' || r == '|' || r == ','
	})
	check := func(s string) briefSectionKind {
		s = strings.TrimSpace(s)
		switch s {
		case "request", "goal", "goals", "user request", "requirements",
			"요청", "요청사항", "요청 사항", "목표", "요구사항", "사용자 요청":
			return sectionRequest
		case "decisions", "decision", "decisions and rationale",
			"결정", "결정사항", "결정 사항", "결정 근거", "의사결정":
			return sectionDecisions
		case "done", "completed", "completed work", "completed tasks", "finished",
			"완료", "완료됨", "완료 작업", "완료된 작업", "완료 이력", "처리 완료", "수행 완료", "끝난 작업":
			return sectionDone
		case "open", "remaining", "unresolved", "pending", "in progress", "next steps",
			"미해결", "남은 작업", "미완료", "진행 중", "진행중", "열린 항목", "오픈", "남은 과제", "미해결 이슈":
			return sectionOpen
		case "names", "identifiers", "terms", "paths",
			"이름", "식별자", "주요 식별자", "용어", "이름 및 경로", "경로":
			return sectionNames
		}
		return sectionOther
	}
	if k := check(norm); k != sectionOther {
		return k
	}
	for _, p := range parts {
		if k := check(p); k != sectionOther {
			return k
		}
	}
	return sectionOther
}

func splitSectionItems(body string, isDone bool) []briefItem {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	lines := strings.Split(body, "\n")
	var rawItems []string
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		if joined != "" {
			rawItems = append(rawItems, joined)
		}
		cur = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		indented := strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t")
		startsBullet := !indented && bulletPrefixRe.MatchString(line)
		if startsBullet {
			flush()
			cur = []string{line}
			continue
		}
		if len(cur) > 0 && indented {
			cur = append(cur, line)
			continue
		}
		// Non-bullet standalone line starts its own item so line-based summaries
		// deduplicate and trim cleanly.
		flush()
		cur = []string{line}
	}
	flush()

	items := make([]briefItem, 0, len(rawItems))
	for _, txt := range rawItems {
		it := briefItem{text: txt}
		if isDone {
			if n, cited, ok := parseOmissionMarker(txt); ok {
				it.omission = true
				it.omittedN = n
				it.citedTopics = cited
			} else {
				it.protected = isProtectedDoneItem(txt)
			}
		}
		items = append(items, it)
	}
	return items
}

func parseOmissionMarker(txt string) (int, []string, bool) {
	m := omissionMarkerRe.FindStringSubmatch(strings.TrimSpace(txt))
	if m == nil {
		return 0, nil, false
	}
	numStr := m[1]
	if numStr == "" {
		numStr = m[2]
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return 0, nil, false
	}
	var cited []string
	for _, qm := range quotedTopicRe.FindAllStringSubmatch(txt, -1) {
		if len(qm) > 1 && qm[1] != "" {
			cited = append(cited, qm[1])
		}
	}
	return n, cited, true
}

// isProtectedDoneItem guards items accidentally placed under Done that still
// carry unresolved errors, remaining verification conditions, user constraints,
// decision rationale, or an incomplete-summary warning.
func isProtectedDoneItem(txt string) bool {
	lower := lexical.Normalize(txt)
	for _, marker := range []string{
		"미해결", "미완료", "미검증", "남은 검증", "남은 작업", "검증 필요", "검증 조건",
		"사용자 제약", "제약 조건", "결정 근거", "선택 이유", "기각 이유", "진행 중", "차단됨",
		"unresolved", "unverified", "still failing", "still fails", "remaining verification",
		"needs verification", "must verify", "user constraint", "constraint:", "decision rationale",
		"rationale:", "ruled out", "in progress", "blocked on", "not yet ", "pending verification",
		"incomplete",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func normalizeBriefItem(txt string) string {
	s := strings.TrimSpace(txt)
	s = bulletPrefixRe.ReplaceAllString(s, "")
	s = lexical.Normalize(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, ".。,;:!? ")
	return s
}

// matchRecallTopics finds verified shard topics mentioned in text (by exact
// topic string or unambiguous basename) so collapsed Done notes point only to
// real recallable topics.
func matchRecallTopics(text string, recallTopics []string) []string {
	if len(recallTopics) == 0 {
		return nil
	}
	normText := lexical.Normalize(text)
	baseCount := map[string]int{}
	for _, t := range recallTopics {
		b := lexical.Normalize(path.Base(t))
		if b != "" && b != "." && b != "/" {
			baseCount[b]++
		}
	}
	var matched []string
	for _, t := range recallTopics {
		nt := lexical.Normalize(t)
		if nt == "" {
			continue
		}
		if strings.Contains(normText, nt) {
			matched = append(matched, t)
			continue
		}
		b := lexical.Normalize(path.Base(t))
		if b != "" && baseCount[b] == 1 && len(b) >= 4 && strings.Contains(normText, b) {
			matched = append(matched, t)
		}
	}
	return matched
}

func formatOmissionNote(brief string, omitted int, matchedTopics, allRecallTopics []string) string {
	const maxCitedTopics = 4
	var chosen []string
	seen := map[string]bool{}
	for _, t := range matchedTopics {
		if t != "" && !seen[t] {
			seen[t] = true
			chosen = append(chosen, t)
			if len(chosen) >= maxCitedTopics {
				break
			}
		}
	}
	if len(chosen) == 0 && len(allRecallTopics) > 0 {
		// Fall back to real indexed topics (preferring non-discussion paths first,
		// then "discussion") without ever inventing a topic.
		for _, t := range allRecallTopics {
			if t != "" && t != "discussion" && !seen[t] {
				seen[t] = true
				chosen = append(chosen, t)
				if len(chosen) >= 3 {
					break
				}
			}
		}
		if len(chosen) == 0 {
			for _, t := range allRecallTopics {
				if t != "" && !seen[t] {
					seen[t] = true
					chosen = append(chosen, t)
					break
				}
			}
		}
	}

	quoted := make([]string, len(chosen))
	for i, t := range chosen {
		quoted[i] = `"` + t + `"`
	}
	korean := hasHangul(brief)
	if len(quoted) == 0 {
		if korean {
			return fmt.Sprintf("- [이전 완료 이력 %d건 축소 — 회상 가능한 토픽 없음]", omitted)
		}
		return fmt.Sprintf("- [%d earlier completed item(s) collapsed — no recall topics indexed]", omitted)
	}
	if korean {
		return fmt.Sprintf("- [이전 완료 이력 %d건 축소 — 상세 회상: recall_context %s]", omitted, strings.Join(quoted, ", "))
	}
	return fmt.Sprintf("- [%d earlier completed item(s) collapsed — recall detail with recall_context %s]", omitted, strings.Join(quoted, ", "))
}

func hasHangul(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

func renderBriefSections(sections []briefSection) string {
	var blocks []string
	for _, sec := range sections {
		if sec.kind == sectionOther {
			if strings.TrimSpace(sec.raw) != "" {
				blocks = append(blocks, strings.TrimSpace(sec.raw))
			}
			continue
		}
		if len(sec.items) == 0 {
			continue
		}
		var b strings.Builder
		if sec.inline != "" && len(sec.items) == 1 && !sec.items[0].omission && !strings.Contains(sec.items[0].text, "\n") {
			b.WriteString(sec.heading)
			b.WriteString(sec.inline)
			b.WriteString(sec.items[0].text)
		} else {
			b.WriteString(sec.heading)
			for _, it := range sec.items {
				b.WriteByte('\n')
				b.WriteString(it.text)
			}
		}
		blocks = append(blocks, b.String())
	}
	return strings.TrimSpace(strings.Join(blocks, "\n\n"))
}
