package app

import (
	"context"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/command"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// A question a person was asked waits for that person, whatever the permission mode says.
//
// The daemon bound (cmd/magi: daemonAnswerWait) is there so a viewer closed hours ago does not
// leave a TOOL PROMPT standing for ever, and under auto and allow that prompt has a policy to fall
// back on. ask_user has none: its fallback was "decide for yourself", so three minutes of silence
// turned into the agent picking its own recommendation while NERV still held the question card in
// the inbox, built on the premise that work is left alone for a long time. Measured on CASE-184
// (2026-12-13): the question went unanswered for three minutes and the run went on without it.
//
// Cancelling the turn still lets go of the question; that path is not a timer.
func TestADaemonQuestionWaitsForAPersonWhateverTheMode(t *testing.T) {
	for _, mode := range []string{"auto", "allow", "ask"} {
		t.Run(mode, func(t *testing.T) {
			a, wd := newApp(t, &fakeLLM{}, Config{AnswerWait: 50 * time.Millisecond, Permission: mode, Interactive: true})
			sid, _ := a.CreateSession(context.Background(), command.CreateSession{Workdir: wd})
			ask := a.askUserFn(context.Background(), session.Session{ID: sid}, 0,
				&session.ToolCall{CallID: "q_wait", Name: "ask_user"})
			type result struct {
				ans string
				err error
			}
			got := make(chan result, 1)
			go func() {
				ans, err := ask(port.Question{Text: "기다린다", Options: []string{"예", "아니오"}})
				got <- result{ans, err}
			}()
			select {
			case r := <-got:
				t.Fatalf("the question gave up on the person after the tool-prompt bound: %q, %v", r.ans, r.err)
			case <-time.After(400 * time.Millisecond): // eight times the bound a tool prompt has here
			}
			if err := a.RespondQuestion(context.Background(), command.RespondQuestion{
				SessionID: sid, CallID: "q_wait#0", Answer: "예"}); err != nil {
				t.Fatalf("a late answer was refused: %v", err)
			}
			select {
			case r := <-got:
				if r.err != nil || r.ans != "예" {
					t.Fatalf("the late answer was not the one used: %q, %v", r.ans, r.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("answered, and the question kept waiting")
			}
		})
	}
}

// The two bounds part where the prompts part: a tool prompt keeps the daemon bound in auto and
// allow (and none under ask), a question has none in a person's turn, and a turn nobody started
// bounds both — with the configured bound, or unattendedAnswerWait when none is configured.
func TestAQuestionAndAToolPromptAreBoundedSeparately(t *testing.T) {
	a := newTestApp(t)
	a.cfg.AnswerWait = 3 * time.Minute
	ctx := context.Background()
	wd := t.TempDir()
	person, _ := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	job, _ := a.CreateSession(ctx, command.CreateSession{Workdir: wd})
	a.mu.Lock()
	a.stateLocked(job).unattended = isUnattended(cronActor("nightly"))
	a.mu.Unlock()

	for _, c := range []struct {
		mode        string
		toolPrompt  time.Duration
		question    time.Duration
		jobQuestion time.Duration
	}{
		{"auto", 3 * time.Minute, 0, 3 * time.Minute},
		{"allow", 3 * time.Minute, 0, 3 * time.Minute},
		{"ask", 0, 0, 3 * time.Minute},
	} {
		a.SetPermission(c.mode)
		if got := a.answerBound(person); got != c.toolPrompt {
			t.Errorf("%s: a tool prompt waits %v, want %v", c.mode, got, c.toolPrompt)
		}
		if got := a.questionBound(person); got != c.question {
			t.Errorf("%s: a person's question gives up after %v", c.mode, got)
		}
		if got := a.questionBound(job); got != c.jobQuestion {
			t.Errorf("%s: a scheduled question waits %v, want %v", c.mode, got, c.jobQuestion)
		}
	}
	a.cfg.AnswerWait = 0
	if got := a.questionBound(job); got != unattendedAnswerWait {
		t.Errorf("with no bound configured a scheduled question waits %v, want %v", got, unattendedAnswerWait)
	}
}
