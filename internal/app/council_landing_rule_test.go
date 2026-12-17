package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// #253: one rule for when the council stops turning the agent away. When the evidence says the
// agent has no means left to meet what remains, or the same block comes back with nothing
// changed, the turn goes to the person or lands UNVERIFIED instead of another rejection. Each
// table row below is one shape of that rule: the three in the issue and the one observed while
// working on it (a relay reply standing in for a person who was never reached).

func TestTheCouncilHandsThePersonOnlyWhatNoVoiceLeftToTheAgent(t *testing.T) {
	done := council.Verdict{Decision: council.Done}
	need := func(s string) council.Verdict {
		return council.Verdict{Decision: council.Continue, Feedback: "ask them", NeedsPerson: s}
	}
	work := council.Verdict{Decision: council.Continue, Feedback: "run the tests"}
	silent := council.Verdict{Decision: council.Abstain, Silent: true}
	cases := []struct {
		name string
		d    council.Deliberation
		want int
	}{
		{"two done and one continue that needs the person",
			council.Deliberation{Verdicts: []council.Verdict{done, done, need("which account")}}, 1},
		{"every continue needs the person",
			council.Deliberation{Verdicts: []council.Verdict{need("which account"), need("the token"), done}}, 2},
		{"one continue names work the agent can do",
			council.Deliberation{Verdicts: []council.Verdict{need("which account"), work, done}}, 0},
		{"a silent member is not a voice",
			council.Deliberation{Verdicts: []council.Verdict{need("which account"), silent, done}}, 1},
		{"nobody continues",
			council.Deliberation{Verdicts: []council.Verdict{done, done, done}}, 0},
		{"the close needs the person though every member is done",
			council.Deliberation{Verdicts: []council.Verdict{done, done, done},
				CloseDecision: council.Continue, CloseNeedsPerson: "the token"}, 1},
		{"the close names agent work over a member that needs the person",
			council.Deliberation{Verdicts: []council.Verdict{need("which account"), done, done},
				CloseDecision: council.Continue}, 0},
		{"an accepting close does not cancel a member that needs the person",
			council.Deliberation{Verdicts: []council.Verdict{need("which account"), done, done},
				CloseDecision: council.Done}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := personOnlyNeeds(c.d); len(got) != c.want {
				t.Errorf("personOnlyNeeds = %q, want %d needs", got, c.want)
			}
		})
	}
}

// silentSaying is a round nobody voted in, each member giving the reason its backend failed.
func silentSaying(why ...string) council.Deliberation {
	var vs []council.Verdict
	for i, w := range why {
		vs = append(vs, council.Verdict{Member: []string{"Melchior", "Balthasar", "Casper"}[i%3],
			Decision: council.Abstain, Silent: true, Rationale: w})
	}
	_, b := council.Tally(vs, council.RuleMajority)
	return council.Deliberation{Round: 1, Decision: council.Continue, Verdicts: vs, Breakdown: b}
}

const notLoggedIn = "council member unavailable: provider stream: Not logged in · Please run /login"

func TestASilentCouncilLandsWhenNoRetryCanHelpOrTheSameFailureReturns(t *testing.T) {
	limit := "council member unavailable: provider stream: You have hit your 5-hour limit · resets 9:10am"
	cases := []struct {
		name   string
		rounds []council.Deliberation
		landAt int
		said   string
	}{
		{"a refused login lands on the first",
			[]council.Deliberation{silentSaying(notLoggedIn, notLoggedIn, notLoggedIn)}, 1, "Not logged in"},
		{"a spent quota lands on the first",
			[]council.Deliberation{silentSaying(limit, limit, limit)}, 1, "5-hour limit"},
		{"an unlisted failure lands on its second unchanged showing",
			[]council.Deliberation{silentSaying("council member unavailable: EOF"), silentSaying("council member unavailable: EOF")},
			2, "EOF"},
		{"a new request id does not make the same failure new",
			[]council.Deliberation{silentSaying("stalled after 30s (req 4411)"), silentSaying("stalled after 30s (req 9032)")},
			2, "stalled"},
		{"a failure that changes is not landed early",
			[]council.Deliberation{silentSaying("council member unavailable: EOF"), silentSaying("unparseable council reply"),
				silentSaying("council member unavailable: EOF")}, councilUnjudgedCap, "EOF"},
		{"a council that says nothing lands at the cap",
			[]council.Deliberation{unjudgedRound(), unjudgedRound(), unjudgedRound()}, councilUnjudgedCap, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, wd := newApp(t, workingLLM(textStep("x")), Config{})
			sid, err := a.CreateSession(context.Background(), command.CreateSession{Workdir: wd})
			if err != nil {
				t.Fatal(err)
			}
			landed, msg := 0, ""
			for i, r := range c.rounds {
				if msg = a.noteUnjudged(sid, r); strings.Contains(msg, "magi is landing") {
					landed = i + 1
					break
				}
			}
			if landed != c.landAt {
				t.Errorf("%s: landed at declaration %d, want %d\n%s", c.name, landed, c.landAt, msg)
				return
			}
			if !strings.Contains(msg, c.said) {
				t.Errorf("%s: the landing does not carry what the backends said (%q):\n%s", c.name, c.said, msg)
			}
		})
	}
}

// The whole path for the issue case: a refused login is not asked again and is not told to the
// agent as "declare again". One council call, and the turn lands with the refusal on the record.
func TestARefusedLoginLandsTheTurnOnTheFirstDeclaration(t *testing.T) {
	fc := &fakeCouncil{delibs: []council.Deliberation{silentSaying(notLoggedIn, notLoggedIn, notLoggedIn),
		{Round: 1, Decision: council.Done}}}
	llm := workingLLM(toolStep("council", `{"complete":true}`), textStep("not verified"), toolStep("council", `{"complete":true}`))
	a, wd := newApp(t, llm, Config{Council: fc, Permission: "allow"})
	ctx := context.Background()
	sid, _ := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	a.Submit(ctx, command.SubmitPrompt{
		SessionID: sid,
		Parts:     []session.Part{{Kind: session.PartText, Text: "sum the column"}},
		Actor:     event.Actor{Kind: event.ActorUser, ID: "tui"},
	})
	var fin event.TurnFinishedData
	for _, e := range waitForTerminal(t, a, sid) {
		if e.Type == event.TypeTurnFinished {
			_ = json.Unmarshal(e.Data, &fin)
		}
	}
	if !fin.Unverified || !strings.Contains(fin.Reason, "Not logged in") {
		t.Errorf("the landing does not name the refusal: %+v", fin)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.calls != 1 {
		t.Errorf("council calls = %d, want 1: a refused login is neither retried nor declared again", fc.calls)
	}
}

// The fourth shape: the operator side answers with something that is not an answer (NERV sends a
// fixed line when nobody can be reached), the agent changes nothing, and the council asks the
// same thing again. The question is not put a second time: the turn lands with it.
func TestTheSameQuestionWithNothingChangedIsNotAskedTwice(t *testing.T) {
	needsPerson := council.Deliberation{Round: 1, Decision: council.Continue, Verdicts: []council.Verdict{
		{Member: "Melchior", Decision: council.Continue, Feedback: "ask", NeedsPerson: "Which account should the deploy use?"},
		{Member: "Balthasar", Decision: council.Done},
		{Member: "Casper", Decision: council.Done},
	}}
	fc := &fakeCouncil{delibs: []council.Deliberation{needsPerson, needsPerson, needsPerson}}
	llm := workingLLM(toolStep("council", `{"complete":true}`), toolStep("council", `{"complete":true}`),
		textStep("which account?"), toolStep("council", `{"complete":true}`))
	a, wd := appAnswerable(t, llm, Config{Council: fc, Permission: "allow", Interactive: true}, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	if err != nil {
		t.Fatal(err)
	}
	ch, stop, err := a.Subscribe(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := a.Submit(ctx, command.SubmitPrompt{SessionID: sid, Parts: []session.Part{{Kind: session.PartText, Text: "deploy it"}}, Actor: event.Actor{Kind: event.ActorUser, ID: "test"}}); err != nil {
		t.Fatal(err)
	}
	const standIn = "사용자 확인이 필요합니다. 질문과 선택지를 텍스트 응답으로 정리해 마무리해 주세요."
	questions := 0
	for e := range ch {
		switch e.Type {
		case event.TypeQuestionRequested:
			var q event.QuestionRequestedData
			if err := json.Unmarshal(e.Data, &q); err != nil {
				t.Fatal(err)
			}
			questions++
			if err := a.RespondQuestion(ctx, command.RespondQuestion{SessionID: sid, CallID: q.CallID, Answer: standIn}); err != nil {
				t.Fatal(err)
			}
		case event.TypeTurnFinished:
			var fin event.TurnFinishedData
			_ = json.Unmarshal(e.Data, &fin)
			if questions != 1 {
				t.Errorf("questions put to the person = %d, want 1", questions)
			}
			if !fin.Unverified || !strings.Contains(fin.Reason, "asked already") {
				t.Errorf("the turn did not land with the question: %+v", fin)
			}
			fc.mu.Lock()
			calls := fc.calls
			fc.mu.Unlock()
			if calls != 2 {
				t.Errorf("council calls = %d, want 2", calls)
			}
			return
		}
	}
	t.Fatal("turn did not finish")
}
