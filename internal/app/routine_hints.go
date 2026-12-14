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
	name, hint string
	score      int
}

func (a *App) rankRoutines(sid session.SessionID, wd, query string, skills []port.Skill) []routineMatch {
	var hits, recent []routineMatch
	sessionHash := fmt.Sprintf("%x", sha256.Sum256([]byte(wd+"\x00"+string(sid))))[:20]
	tokens := skillTokens(query)
	if len(tokens) == 0 {
		return nil
	}
	requestHash := fmt.Sprintf("%x", sha256.Sum256([]byte(wd+"\x00request\x00"+query)))[:24]
	var hashes []string
	for _, word := range tokens {
		if len(word) < 4 || len(word) > 40 {
			continue
		}
		hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256([]byte(wd+"\x00request\x00"+word)))[:20])
		if len(hashes) == 48 {
			break
		}
	}
	semantic := a.routineSimilarity(query, skills)
	for _, s := range skills {
		if !routineSkillFile(s) {
			continue
		}
		name := strings.TrimSuffix(s.Name, ".routine")
		header, _, _ := strings.Cut(s.Body, "\n---")
		_, terms, _ := strings.Cut(header, "\nterms: ")
		terms, _, _ = strings.Cut(terms, "\n")
		matches := 0
		for _, h := range hashes {
			if strings.Contains(terms, h) {
				matches++
			}
		}
		score := 0
		if matches >= 2 {
			score = matches * 4
		}
		_, examples, _ := strings.Cut(header, "\nexamples: ")
		examples, _, _ = strings.Cut(examples, "\n")
		for _, sample := range strings.Split(examples, "|") {
			shared := 0
			for _, h := range hashes {
				if strings.Contains(sample, h) {
					shared++
				}
			}
			if shared >= 2 && shared*4 >= min(len(hashes), len(strings.Fields(sample))) {
				score = max(score, shared*3)
			}
		}
		if strings.Contains(header, requestHash) {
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
					recent = append(recent, routineMatch{name, oneLineHint(s.Description), count})
				}
			}
			continue
		}
		hits = append(hits, routineMatch{name, oneLineHint(s.Description), score})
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

func (a *App) routineHints(sid session.SessionID, wd, query string, seq int64) string {
	hits := a.rankRoutines(sid, wd, query, a.availableSkills(wd))
	if len(hits) == 0 {
		return ""
	}
	var eligible, shown []string
	var out strings.Builder
	out.WriteString("# Relevant skills (skill{name: \"<name>.routine\"} for details, run_routine uses the base name)")
	for _, h := range hits {
		eligible = append(eligible, h.name)
		if len(shown) >= 3 {
			continue
		}
		line := "\n- " + h.name + ".routine: " + h.hint
		out.WriteString(line)
		shown = append(shown, fmt.Sprintf("%s=%d", h.name, len(line)))
	}
	if o, ok := a.cfg.Observer.(interface {
		RoutineImpressions(string, string, string, string)
	}); ok {
		o.RoutineImpressions(string(sid), fmt.Sprint(seq), strings.Join(eligible, ","), strings.Join(shown, ","))
	}
	return out.String()
}
