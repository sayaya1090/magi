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
	name  string
	score int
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
	requestHashes := func(salt string) (string, []string) {
		req := fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00request\x00"+query)))[:24]
		var hs []string
		for _, word := range tokens {
			if len(word) < 4 || len(word) > 40 {
				continue
			}
			hs = append(hs, fmt.Sprintf("%x", sha256.Sum256([]byte(salt+"\x00request\x00"+word)))[:20])
			if len(hs) == 48 {
				break
			}
		}
		return req, hs
	}
	salt := port.RoutineScopeSalt(wd)
	requestHash, hashes := requestHashes(salt)
	var legacyRequestHash string
	var legacyHashes []string
	if salt != wd {
		legacyRequestHash, legacyHashes = requestHashes(wd)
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
		_, examples, _ := strings.Cut(header, "\nexamples: ")
		examples, _, _ = strings.Cut(examples, "\n")
		for _, sample := range strings.Split(examples, "|") {
			sampleLen := len(strings.Fields(sample))
			shared := countHits(sample, hashes)
			if shared >= 2 && shared*4 >= min(len(hashes), sampleLen) {
				score = max(score, shared*3)
			}
			if len(legacyHashes) > 0 {
				lshared := countHits(sample, legacyHashes)
				if lshared >= 2 && lshared*4 >= min(len(legacyHashes), sampleLen) {
					score = max(score, lshared*3)
				}
			}
		}
		if strings.Contains(header, requestHash) || (legacyRequestHash != "" && strings.Contains(header, legacyRequestHash)) {
			score += 50
		}
		words := map[string]bool{}
		for _, word := range skillTokens(s.Description) {
			words[word] = true
		}
		for _, tok := range tokens {
			if len(tok) >= 4 && words[tok] {
				score++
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
		// Unbound wrappers require the caller to supply the whole procedure.
		if !explicit && strings.Contains(header, "\nbinding: manual") {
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
					recent = append(recent, routineMatch{name, count})
				}
			}
			continue
		}
		hits = append(hits, routineMatch{name, score})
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
			manualX, manualY := strings.Contains(x.Body, "\nbinding: manual\n"), strings.Contains(y.Body, "\nbinding: manual\n")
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
