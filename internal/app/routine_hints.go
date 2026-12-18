package app

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/sayaya1090/magi/internal/core/embed"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

func routineSkillFile(s port.Skill) bool {
	if !strings.HasSuffix(s.Name, ".routine") {
		return false
	}
	header, _, ok := strings.Cut(s.Body, "\n---")
	return ok && strings.HasPrefix(header, "---\n") && strings.Contains(header+"\n", "\nsource: routine-skill\n")
}

func (a *App) routineSimilarity(query string, skills []port.Skill) map[string]float64 {
	cache := a.cfg.RoutineVectors
	if cache == nil || !cache.Peekable() || !cache.Available() || len(query) > 4096 {
		return nil
	}
	texts := []string{query}
	var names []string
	for _, s := range skills {
		if !routineSkillFile(s) || strings.Contains(s.Body, "\nbinding: manual\n") {
			continue
		}
		names = append(names, s.Name)
		texts = append(texts, oneLineHint(s.Description))
	}
	if len(names) == 0 {
		return nil
	}
	vectors, all := cache.Peek(texts)
	if !all {
		cache.Warm(texts)
	}
	if len(vectors) != len(texts) || len(vectors[0]) == 0 {
		return nil
	}
	scores := map[string]float64{}
	for i, name := range names {
		if len(vectors[i+1]) == len(vectors[0]) {
			scores[name] = embed.Cosine(vectors[0], vectors[i+1])
		}
	}
	return scores
}

// Match observed task vocabulary even when the generated prose is in another language.
// Persisted terms are salted by the workspace. Raw prompts never enter the skill.
type routineMatch struct {
	name   string
	score  int
	manual bool
}

var routineKoreanSuffixes = []string{
	"에서는", "으로는", "에서도", "부터는", "까지는", "해줘요", "하세요", "합니다", "들에게",
	"들을", "들이", "들은", "들의",
	"에서", "으로", "에게", "한테", "까지", "부터", "처럼", "보다", "하고", "하는", "하여", "해줘", "해요", "하기", "한다", "했다", "되는", "된다",
	"들", "은", "는", "이", "가", "을", "를", "의", "에", "로", "와", "과", "도", "만",
}

var routineDescStopwords = map[string]bool{
	"file": true, "files": true, "read": true, "call": true, "calls": true,
	"step": true, "steps": true, "line": true, "lines": true, "runs": true,
	"used": true, "uses": true, "with": true, "from": true, "each": true,
	"when": true, "only": true, "that": true, "this": true, "have": true,
	"will": true, "your": true, "into": true, "more": true, "then": true,
	"also": true, "once": true, "same": true, "just": true, "work": true,
	"task": true, "data": true, "text": true, "list": true, "show": true,
	"find": true, "make": true, "check": true, "routine": true, "routines": true,
	"saved": true, "tool": true, "tools": true, "order": true, "input": true,
	"inputs": true, "args": true, "result": true, "results": true, "output": true,
	"observed": true, "during": true, "supply": true, "front": true, "known": true,
	"every": true, "return": true, "returns": true,
	"파일": true, "확인": true, "작업": true, "요청": true, "결과": true,
	"실행": true, "호출": true, "단계": true, "루틴": true, "입력": true, "출력": true,
}

func routineHasHangul(s string) bool {
	for _, r := range s {
		if r >= 0xAC00 && r <= 0xD7A3 {
			return true
		}
	}
	return false
}

func isASCIIAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// routineStem produces a deterministic lightweight stem matching plugins/dummy-plug/init.lua.
func routineStem(word string) string {
	w := strings.ToLower(strings.TrimSpace(word))
	if len(w) < 4 || len(w) > 40 {
		return ""
	}
	if routineHasHangul(w) {
		for _, suf := range routineKoreanSuffixes {
			if strings.HasSuffix(w, suf) {
				base := strings.TrimSuffix(w, suf)
				if len([]rune(base)) >= 2 && len(base) >= 6 {
					return base
				}
			}
		}
		return w
	}
	if !isASCIIAlpha(w) {
		return w
	}
	stem := w
	switch {
	case len(w) >= 7 && strings.HasSuffix(w, "ings"):
		stem = w[:len(w)-4]
	case len(w) >= 6 && strings.HasSuffix(w, "ing"):
		stem = w[:len(w)-3]
	case len(w) >= 6 && (strings.HasSuffix(w, "ied") || strings.HasSuffix(w, "ies")):
		stem = w[:len(w)-3] + "y"
	case len(w) >= 6 && strings.HasSuffix(w, "ed"):
		stem = w[:len(w)-2]
	case len(w) >= 6 && strings.HasSuffix(w, "es"):
		stem = w[:len(w)-2]
	case len(w) >= 5 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		stem = w[:len(w)-1]
	}
	if len(stem) >= 5 && strings.HasSuffix(stem, "e") {
		stem = stem[:len(stem)-1]
	}
	return stem
}

func routineNormalizedRequestHash(salt, query string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	if len(norm) < 4 {
		return ""
	}
	if len(norm) > 4096 {
		norm = norm[:4096]
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00request_norm\x00"+norm)))[:24]
}

func (a *App) rankRoutines(sid session.SessionID, wd, query string, skills []port.Skill) []routineMatch {
	return matchRoutines(sid, wd, query, skills, a.routineSimilarity(query, skills))
}

func matchRoutines(sid session.SessionID, wd, query string, skills []port.Skill, semantic map[string]float64) []routineMatch {
	var hits, recent []routineMatch
	sessionHash := fmt.Sprintf("%x", sha256.Sum256([]byte(wd+"\x00"+string(sid))))[:20]
	tokens := skillTokens(query)
	if len(tokens) == 0 {
		return nil
	}
	requestHashes := func(salt string) (string, string, []string, []string) {
		req := fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00request\x00"+query)))[:24]
		normReq := routineNormalizedRequestHash(salt, query)
		var hs, shs []string
		seenStems := map[string]bool{}
		for _, word := range tokens {
			if len(word) < 4 || len(word) > 40 {
				continue
			}
			hs = append(hs, fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00request\x00"+word)))[:20])
			if stem := routineStem(word); stem != "" && !seenStems[stem] {
				seenStems[stem] = true
				shs = append(shs, fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00stem\x00"+stem)))[:20])
			}
			if len(hs) == 48 {
				break
			}
		}
		return req, normReq, hs, shs
	}
	salt := port.RoutineScopeSalt(wd)
	requestHash, normRequestHash, hashes, stemHashes := requestHashes(salt)
	var legacyRequestHash, legacyNormRequestHash string
	var legacyHashes, legacyStemHashes []string
	if salt != wd {
		legacyRequestHash, legacyNormRequestHash, legacyHashes, legacyStemHashes = requestHashes(wd)
	}
	countHits := func(haystack string, hs []string) int {
		n := 0
		for _, h := range hs {
			if strings.Contains(haystack, h) {
				n++
			}
		}
		return n
	}
	for _, s := range skills {
		if !routineSkillFile(s) {
			continue
		}
		name := strings.TrimSuffix(s.Name, ".routine")
		header, _, _ := strings.Cut(s.Body, "\n---")
		_, terms, _ := strings.Cut(header, "\nterms: ")
		terms, _, _ = strings.Cut(terms, "\n")
		matches := countHits(terms, hashes)
		if len(legacyHashes) > 0 {
			matches = max(matches, countHits(terms, legacyHashes))
		}
		score := 0
		if matches >= 2 {
			score = matches * 4
		}
		_, stems, _ := strings.Cut(header, "\nstems: ")
		stems, _, _ = strings.Cut(stems, "\n")
		stemMatches := countHits(stems, stemHashes)
		if len(legacyStemHashes) > 0 {
			stemMatches = max(stemMatches, countHits(stems, legacyStemHashes))
		}
		if stemMatches >= 2 {
			score = max(score, stemMatches*3)
		}
		_, examples, _ := strings.Cut(header, "\nexamples: ")
		examples, _, _ = strings.Cut(examples, "\n")
		exampleMatch := false
		for _, sample := range strings.Split(examples, "|") {
			sampleLen := len(strings.Fields(sample))
			shared := countHits(sample, hashes)
			if shared >= 2 && shared*4 >= min(len(hashes), sampleLen) {
				exampleMatch = true
				score = max(score, shared*3)
			}
			if len(legacyHashes) > 0 {
				lshared := countHits(sample, legacyHashes)
				if lshared >= 2 && lshared*4 >= min(len(legacyHashes), sampleLen) {
					exampleMatch = true
					score = max(score, lshared*3)
				}
			}
		}
		_, stemExamples, _ := strings.Cut(header, "\nstem_examples: ")
		stemExamples, _, _ = strings.Cut(stemExamples, "\n")
		for _, sample := range strings.Split(stemExamples, "|") {
			sampleLen := len(strings.Fields(sample))
			shared := countHits(sample, stemHashes)
			if shared >= 2 && shared*4 >= min(len(stemHashes), sampleLen) {
				exampleMatch = true
				score = max(score, shared*3)
			}
			if len(legacyStemHashes) > 0 {
				lshared := countHits(sample, legacyStemHashes)
				if lshared >= 2 && lshared*4 >= min(len(legacyStemHashes), sampleLen) {
					exampleMatch = true
					score = max(score, lshared*3)
				}
			}
		}
		exactRequest := strings.Contains(header, requestHash) ||
			(normRequestHash != "" && strings.Contains(header, normRequestHash)) ||
			(legacyRequestHash != "" && strings.Contains(header, legacyRequestHash)) ||
			(legacyNormRequestHash != "" && strings.Contains(header, legacyNormRequestHash))
		if exactRequest {
			score += 50
		}
		manual := strings.Contains(header, "\nbinding: manual")
		if !manual {
			words := map[string]bool{}
			for _, word := range skillTokens(s.Description) {
				if !routineDescStopwords[word] {
					words[word] = true
					if st := routineStem(word); st != "" && !routineDescStopwords[st] {
						words[st] = true
					}
				}
			}
			for _, tok := range tokens {
				if len(tok) < 4 || routineDescStopwords[tok] {
					continue
				}
				if words[tok] {
					score++
				} else if st := routineStem(tok); st != "" && !routineDescStopwords[st] && words[st] {
					score++
				}
			}
		}
		if similarity := semantic[s.Name]; similarity >= 0.75 {
			score += int(10 * similarity)
		}
		explicit := false
		for _, field := range strings.Fields(strings.ToLower(query)) {
			if field == strings.ToLower(name) || field == strings.ToLower(s.Name) {
				explicit = true
			}
		}
		if explicit {
			score += 100
		}
		// Unbound manual wrappers require explicit mention or observed task-request
		// match (exact request, shared terms/stems, or request examples) rather than
		// weak generic description overlap.
		if manual && !explicit && !exactRequest && matches < 2 && stemMatches < 2 && !exampleMatch {
			continue
		}
		if score < 2 {
			if len(tokens) <= 2 && sid != "" && strings.Contains(header, "\nrecent: "+sessionHash) {
				_, v, _ := strings.Cut(header, "\nrecent: "+sessionHash+" ")
				v, _, _ = strings.Cut(v, "\n")
				count, _ := strconv.Atoi(v)
				if count >= 2 && (len(recent) == 0 || count >= recent[0].score) {
					if len(recent) > 0 && count > recent[0].score {
						recent = nil
					}
					recent = append(recent, routineMatch{name: name, score: count, manual: manual})
				}
			}
			continue
		}
		hits = append(hits, routineMatch{name: name, score: score, manual: manual})
	}
	if len(hits) == 0 && len(recent) == 1 {
		hits = recent
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if hits[i].manual != hits[j].manual {
			return !hits[i].manual
		}
		return hits[i].name < hits[j].name
	})
	return hits
}

// Routine descriptions have a separate allowance so they never evict an
// authored skill. Only overflow needs semantic ranking. Always render in
// name order so a different query with the same selection costs no prefix.
func (a *App) routineHints(sid session.SessionID, wd, query string, seq int64) string {
	var routines []port.Skill
	for _, s := range a.availableSkills(wd) {
		if routineSkillFile(s) {
			routines = append(routines, s)
		}
	}
	if len(routines) == 0 {
		return ""
	}
	limit := a.maxPromptSkills()
	overflow := limit > 0 && len(routines) > limit
	var semantic map[string]float64
	if overflow && seq > 0 {
		semantic = a.routineSimilarity(query, routines)
	}
	var eligible, shown []string
	scores := map[string]int{}
	for _, m := range matchRoutines(sid, wd, query, routines, semantic) {
		eligible = append(eligible, m.name)
		scores[m.name+".routine"] = m.score
	}
	// Simple/manual wrappers should not be passively exposed on unrelated turns.
	filtered := make([]port.Skill, 0, len(routines))
	for _, s := range routines {
		manual := strings.Contains(s.Body, "\nbinding: manual\n") || strings.Contains(s.Body, "\nwrapper: simple\n")
		if manual && scores[s.Name] == 0 {
			continue
		}
		filtered = append(filtered, s)
	}
	routines = filtered
	if len(routines) == 0 {
		if o, ok := a.cfg.Observer.(interface {
			RoutineImpressions(string, string, string, string)
		}); ok && seq > 0 && len(eligible) > 0 {
			o.RoutineImpressions(string(sid), fmt.Sprint(seq), strings.Join(eligible, ","), "")
		}
		return ""
	}
	overflow = limit > 0 && len(routines) > limit
	omitted := 0
	if overflow {
		priority := map[string]int{}
		for _, s := range routines {
			header, _, _ := strings.Cut(s.Body, "\n---")
			_, value, _ := strings.Cut(header, "\npriority: ")
			value, _, _ = strings.Cut(value, "\n")
			if n, err := strconv.Atoi(value); err == nil && n >= -1 && n <= 11 {
				priority[s.Name] = n
			}
		}
		sort.SliceStable(routines, func(i, j int) bool {
			x, y := routines[i], routines[j]
			if scores[x.Name] != scores[y.Name] {
				return scores[x.Name] > scores[y.Name]
			}
			if priority[x.Name] != priority[y.Name] {
				return priority[x.Name] > priority[y.Name]
			}
			manualX := strings.Contains(x.Body, "\nbinding: manual\n") || strings.Contains(x.Body, "\nwrapper: simple\n")
			manualY := strings.Contains(y.Body, "\nbinding: manual\n") || strings.Contains(y.Body, "\nwrapper: simple\n")
			if manualX != manualY {
				return !manualX
			}
			return x.Observations > y.Observations
		})
		omitted = len(routines) - limit
		routines = routines[:limit]
		sort.Slice(routines, func(i, j int) bool { return routines[i].Name < routines[j].Name })
	}
	var out strings.Builder
	out.WriteString("\n\n# Available routine skills (load details with skill, use the base name with run_routine)")
	for _, s := range routines {
		line := "\n- " + s.Name + ": " + oneLineHint(s.Description)
		out.WriteString(line)
		shown = append(shown, fmt.Sprintf("%s=%d", strings.TrimSuffix(s.Name, ".routine"), len(line)))
	}
	if omitted > 0 {
		fmt.Fprintf(&out, "\n- ... (+%d more, search with skill or routine_catalog)", omitted)
	}
	if o, ok := a.cfg.Observer.(interface {
		RoutineImpressions(string, string, string, string)
	}); ok && seq > 0 {
		o.RoutineImpressions(string(sid), fmt.Sprint(seq), strings.Join(eligible, ","), strings.Join(shown, ","))
	}
	return out.String()
}
