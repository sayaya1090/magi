package app

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sayaya1090/magi/internal/core/text"
)

// evidenceSep is how toolResultText flattens a result: one line per " ⏎ ".
const evidenceSep = " ⏎ "

// verdictLine matches the lines that say how a command ENDED: an exit status, a go test package
// or test verdict, a build result, a tally a test runner prints, an "x-rc=N" a script echoed.
var verdictLine = regexp.MustCompile(`^(exit -?\d+|\[last exit -?\d+\]|ok\s|ok$|FAIL(\s|$)|PASS$|--- (PASS|FAIL|SKIP):|BUILD (SUCCESSFUL|FAILED)|ℹ (tests|pass|fail|skipped) \d+|Tests? run:|\S*rc=-?\d+|\S+=-?\d+$|\d+ (passed|failed))`)

// verdictLineCap bounds one kept verdict line; verdictShare is the most of the budget they take.
const (
	verdictLineCap = 240
	verdictShare   = 2 // 1/verdictShare of n
)

// clipEvidenceResult bounds a flattened tool result at n bytes without losing how it ended.
//
// text.Clip keeps the head and drops the tail, and the tail is where a test run says ok or FAIL:
// a member handed the first 4000 bytes of a long go test saw no verdict and asked for the run
// again (CASE-96, 101, 117). When s is over n, the lines that state an outcome — the bash
// "exit N" header, the last line, and every line verdictLine matches — are kept in order after
// the head, and the cut says how many bytes the result had and how many were left out.
func clipEvidenceResult(s string, n int) string {
	if len(s) <= n || n <= 0 {
		return s
	}
	parts := strings.Split(s, evidenceSep)
	last := len(parts) - 1
	for last > 0 && strings.TrimSpace(parts[last]) == "" {
		last--
	}
	budget := n / verdictShare
	var kept []string
	used := 0
	seen := map[int]bool{}
	take := func(i int) {
		if seen[i] {
			return
		}
		l := text.Clip(strings.TrimSpace(parts[i]), verdictLineCap)
		if l == "" || used+len(l)+len(evidenceSep) > budget {
			return
		}
		seen[i] = true
		kept = append(kept, l)
		used += len(l) + len(evidenceSep)
	}
	// The last line first, so it survives a budget the matches would fill; then the matches in
	// order, newest last, which is the order the reader expects.
	take(last)
	var idx []int
	for i := 1; i < len(parts); i++ {
		if i != last && verdictLine.MatchString(strings.TrimSpace(parts[i])) {
			idx = append(idx, i)
		}
	}
	for j := len(idx) - 1; j >= 0; j-- { // newest first under the budget
		take(idx[j])
	}
	// Restore source order.
	var ordered []string
	for i := 1; i < len(parts); i++ {
		if seen[i] {
			ordered = append(ordered, text.Clip(strings.TrimSpace(parts[i]), verdictLineCap))
		}
	}
	tail := strings.Join(ordered, evidenceSep)
	marker := fmt.Sprintf("%s[…result clipped: %d bytes in all; the middle is left out, the lines that say how it ended are kept below]%s", evidenceSep, len(s), evidenceSep)
	headCap := n - len(tail) - len(marker)
	if headCap < 0 {
		headCap = 0
	}
	head := text.Cut(s, headCap)
	return head + marker + tail
}
