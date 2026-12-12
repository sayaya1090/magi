package app

import (
	"fmt"
	"strings"
	"testing"
)

// longGoTest is a bash result the way the council reads it: the "exit N" header, thousands of
// lines of test chatter, and the verdict at the very end — where text.Clip used to cut it off.
func longGoTest(verdict ...string) string {
	var b strings.Builder
	b.WriteString("exit 1\n")
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&b, "=== RUN   TestNumber%d\n", i)
	}
	for _, v := range verdict {
		b.WriteString(v + "\n")
	}
	return strings.TrimSpace(strings.ReplaceAll(b.String(), "\n", evidenceSep))
}

func TestCouncilEvidenceKeepsHowALongRunEnded(t *testing.T) {
	res := longGoTest("--- FAIL: TestTheOneThatMatters (0.01s)", "FAIL", "FAIL\tgithub.com/x/pkg\t0.512s")
	line := evidenceLine(toolCallBrief{name: "bash", args: "go test ./..."}, "ok", res)
	for _, want := range []string{"exit 1", "--- FAIL: TestTheOneThatMatters", "FAIL\tgithub.com/x/pkg\t0.512s",
		fmt.Sprintf("%d bytes in all", len(res))} {
		if !strings.Contains(line, want) {
			t.Errorf("the council line lost %q; a member reading it cannot tell how the run ended:\n…%s", want, line[len(line)-400:])
		}
	}
	if got := len(clipEvidenceResult(res, councilActionCap)); got > councilActionCap {
		t.Errorf("clipped result is %d bytes, over the cap %d", got, councilActionCap)
	}
}

func TestCouncilEvidenceKeepsAPassingVerdictInAKeptLine(t *testing.T) {
	res := longGoTest("ok  \tgithub.com/x/pkg\t0.4s")
	got := clipEvidenceResult(res, evidenceKeptLineCap)
	if !strings.Contains(got, "ok  \tgithub.com/x/pkg\t0.4s") || !strings.Contains(got, "exit 1") {
		t.Errorf("kept line lost the verdict or the exit status:\n%s", got)
	}
	if len(got) > evidenceKeptLineCap {
		t.Errorf("kept line is %d bytes, over %d", len(got), evidenceKeptLineCap)
	}
}

func TestCouncilEvidenceLeavesAShortResultAlone(t *testing.T) {
	s := "exit 0" + evidenceSep + "ok"
	if got := clipEvidenceResult(s, councilActionCap); got != s {
		t.Errorf("short result changed: %q", got)
	}
}
