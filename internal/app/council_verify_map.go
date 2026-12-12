package app

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// verificationMap lines up the task verification items against the commands this turn ran, with
// how each ended. Members kept asking for a check that had run and printed its verdict earlier
// (CASE-96, 101, 117), and could not tell "I did not find it" from "it was not run". The table is
// built from the record alone, no model is asked, so it says only what the log says: a matched
// command and its exit status, or that nothing this turn named the item.
func verificationMap(task string, evs []event.Event) string {
	items := verificationItems(task)
	if len(items) == 0 {
		return ""
	}
	runs := turnBashRuns(evs)
	var b strings.Builder
	b.WriteString("── TASK VERIFICATION ITEMS → COMMANDS RUN THIS TURN (built by magi from the record, no model involved; an item is matched on the identifiers it names) ──\n")
	for i, it := range items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, clipLine(it, verifyItemCap))
		toks := verifyTokens(it)
		if len(toks) == 0 {
			b.WriteString("   NO IDENTIFIER to match on: look for it in the evidence below\n")
			continue
		}
		var hits []string
		for _, r := range runs {
			if mentionsAny(r.cmd, toks) {
				hits = append(hits, fmt.Sprintf("   ran: %s → exit %s", clipLine(strings.Join(strings.Fields(r.cmd), " "), verifyCmdCap), r.exit))
			}
		}
		if len(hits) == 0 {
			fmt.Fprintf(&b, "   NOT RUN (미실행): no command this turn names %s\n", strings.Join(toks, ", "))
			continue
		}
		if len(hits) > verifyHitsCap {
			fmt.Fprintf(&b, "   …%d earlier matching commands not listed\n", len(hits)-verifyHitsCap)
			hits = hits[len(hits)-verifyHitsCap:]
		}
		b.WriteString(strings.Join(hits, "\n") + "\n")
	}
	b.WriteString("NOT RUN means no command THIS turn named the item. It is not proof the check never ran (another turn, or a command that names it differently), and a matched line is a command, not its verdict: read its output below.")
	return b.String()
}

const (
	verifyItemCap = 200
	verifyCmdCap  = 160
	verifyHitsCap = 3
)

var (
	verifyHeading = regexp.MustCompile(`(?i)^\s*(?:#+\s*)?(?:검증|verification|verify|acceptance criteria)\s*[:：]?\s*$`)
	verifyItem    = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)])\s+(.+)$`)
	verifyToken   = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_./:-]{3,}`)
	exitHeader    = regexp.MustCompile(`^exit (-?\d+)`)
)

// verifyStop are words too common to identify a check by.
var verifyStop = map[string]bool{"with": true, "that": true, "this": true, "from": true, "when": true,
	"then": true, "each": true, "only": true, "same": true, "must": true, "should": true, "into": true,
	"have": true, "does": true, "will": true, "were": true, "what": true, "pass": true, "passes": true,
	"fail": true, "fails": true, "check": true, "result": true, "results": true, "after": true, "before": true,
	"clean": true, "reports": true, "nothing": true, "new": true}

// verificationItems returns the list items under the first line that is only a verification
// heading ("검증:", "Verification:"). The list ends at the first line that is not an item.
func verificationItems(task string) []string {
	var items []string
	in := false
	for _, ln := range strings.Split(task, "\n") {
		if verifyHeading.MatchString(ln) {
			in = true
			continue
		}
		if !in {
			continue
		}
		if m := verifyItem.FindStringSubmatch(ln); m != nil {
			items = append(items, strings.TrimSpace(m[1]))
			continue
		}
		if strings.TrimSpace(ln) == "" && len(items) == 0 {
			continue
		}
		in = false
	}
	return items
}

func verifyTokens(item string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range verifyToken.FindAllString(item, -1) {
		t = strings.TrimRight(t, ".:/-")
		if len(t) < 4 || verifyStop[strings.ToLower(t)] || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func mentionsAny(cmd string, toks []string) bool {
	for _, t := range toks {
		if strings.Contains(cmd, t) {
			return true
		}
	}
	return false
}

type ranCommand struct{ cmd, exit string }

// turnBashRuns is every bash command since the user last spoke, with the exit status its result
// header states ("exit N"); a result without one reads "unknown", or "error" when it failed.
func turnBashRuns(evs []event.Event) []ranCommand {
	cmds := map[string]string{}
	var runs []ranCommand
	for _, e := range evs {
		if e.Type == event.TypePromptSubmitted && e.Actor.Kind == event.ActorUser {
			cmds = map[string]string{}
			runs = nil
			continue
		}
		if e.Type != event.TypePartAppended {
			continue
		}
		var d event.PartAppendedData
		if json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		switch d.Part.Kind {
		case session.PartToolCall:
			if tc := d.Part.ToolCall; tc != nil && tc.Name == "bash" {
				var a struct {
					Command string `json:"command"`
				}
				if json.Unmarshal(tc.Args, &a) == nil && strings.TrimSpace(a.Command) != "" {
					cmds[tc.CallID] = a.Command
				}
			}
		case session.PartToolResult:
			tr := d.Part.ToolResult
			if tr == nil {
				continue
			}
			c, ok := cmds[tr.CallID]
			if !ok {
				continue
			}
			exit := "unknown"
			if m := exitHeader.FindStringSubmatch(strings.TrimSpace(resultText(tr.Content))); m != nil {
				exit = m[1]
			} else if tr.IsError {
				exit = "error"
			}
			runs = append(runs, ranCommand{cmd: c, exit: exit})
		}
	}
	return runs
}
