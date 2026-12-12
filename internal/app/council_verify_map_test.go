package app

import (
	"context"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

const verifyTask = "add the thing\n\n검증:\n- TestAlpha passes\n- shellcheck scripts/x.sh clean\n- actionlint reports nothing new\n\n제약: none"

// Three verification items, two commands: the one nobody ran is marked, the two that ran carry
// their exit status, and the table is the same every time it is built.
func TestVerificationMapMarksTheItemNoCommandNamed(t *testing.T) {
	evs := []event.Event{
		evPromptUser(),
		evCall("c1", "bash", map[string]any{"command": "go test -run TestAlpha ./pkg"}),
		evResult("c1", "exit 0\nok  \tpkg\t0.1s", false),
		evCall("c2", "bash", map[string]any{"command": "shellcheck scripts/x.sh"}),
		evResult("c2", "exit 1\nSC2086", false),
	}
	got := verificationMap(verifyTask, evs)
	if n := strings.Count(got, "NOT RUN (미실행)"); n != 1 {
		t.Errorf("want exactly one item marked NOT RUN, got %d:\n%s", n, got)
	}
	for _, want := range []string{"go test -run TestAlpha ./pkg → exit 0", "shellcheck scripts/x.sh → exit 1",
		"NOT RUN (미실행): no command this turn names actionlint"} {
		if !strings.Contains(got, want) {
			t.Errorf("table lacks %q:\n%s", want, got)
		}
	}
	if again := verificationMap(verifyTask, evs); again != got {
		t.Errorf("the table is not deterministic:\n%s\n---\n%s", got, again)
	}
}

func TestVerificationMapIsEmptyWithoutAVerificationSection(t *testing.T) {
	if got := verificationMap("just do it\n- a bullet", nil); got != "" {
		t.Errorf("no verification heading, yet a table: %q", got)
	}
}

// The table reaches the members: it rides the request the council is handed.
func TestTheCouncilIsHandedTheVerificationMap(t *testing.T) {
	fc := &fakeCouncil{delibs: []council.Deliberation{{Round: 1, Decision: council.Done}}}
	llm := workingLLM(toolStep("council", `{"complete":true}`), textStep("done"))
	a, wd := newApp(t, llm, Config{Council: fc, Permission: "allow"})
	ctx := context.Background()
	sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	a.Submit(ctx, command.SubmitPrompt{
		SessionID: sid,
		Parts:     []session.Part{{Kind: session.PartText, Text: verifyTask}},
		Actor:     event.Actor{Kind: event.ActorUser, ID: "tui"},
	})
	waitForTerminal(t, a, sid)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.calls == 0 || !strings.Contains(fc.lastReq.Actions, "NOT RUN (미실행): no command this turn names actionlint") {
		t.Errorf("the council was not handed the verification map (calls=%d):\n%s", fc.calls, fc.lastReq.Actions)
	}
}
