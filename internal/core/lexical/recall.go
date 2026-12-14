package lexical

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Function words are frequent in questions but can be rare in terse notes,
// making their inverse document frequencies misleading. Keep short identifiers.
var questionWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields("a an the is am are was were be been being do does did have has had would could should may might can must will shall what when where why how which who whose whom if then else as of on at in by for it its with or and to from that this those these there here we our you your i my me us they their them he she his her about into after before some any all not just please tell get got want need like 무슨 어떤 어떻게 언제 어디 뭐야 뭐가 뭐지 알려줘 해줘 하는 있는 없는 하면 대한 다시 좀 지금") {
		m[w] = true
	}
	return m
}()

// RecallScores ignores isolated Hangul syllables in longer queries: a shared
// grammatical syllable does not identify the subject. Keep explicit one-word
// searches, Han characters and identifiers such as CI.
func RecallScores(query string, docs []string) []float64 {
	return recallScores(query, docs, explicitRecall)
}

// PromptScores is for unsolicited hints. An explicit recall still searches
// partial matches, including common vocabulary.
func PromptScores(query string, docs []string) []float64 {
	return recallScores(query, docs, promptRecall)
}

func recallScores(query string, docs []string, mode searchMode) []float64 {
	words := strings.FieldsFunc(query, isCodeDelimiter)
	var kept []string
	for _, w := range words {
		if len(words) > 1 && (questionWords[Normalize(w)] || (utf8.RuneCountInString(w) == 1 && HasCJK(w) && !unicode.Is(unicode.Han, []rune(w)[0]))) {
			continue
		}
		kept = append(kept, w)
	}
	return scoresWithGroups(strings.Join(kept, " "), docs, DefaultK1, DefaultB, mode)
}

// Repeated occurrences and overlapping bigrams do not add independent
// coverage. A single match must be distinctive in the visible corpus.
func distinctiveMatch(groups [][]string, counts, df map[string]int, size int) bool {
	for _, group := range groups {
		for _, word := range group {
			if counts[word] == 0 || df[word] > max(1, size/10) {
				continue
			}
			n := utf8.RuneCountInString(word)
			if n >= 3 || n == 2 && HasCJK(word) {
				return true
			}
		}
	}
	return false
}
