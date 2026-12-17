package app

import (
	"context"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// What magi says to the agent mid-turn, on its own initiative.
//
// These are the surviving injections after the planning stages came out. Each carries something
// the agent could not otherwise have: a council's reading of its work, or a steer the user typed
// while the turn was running. Neither is a contract and neither is hidden — they arrive as
// ordinary messages in the conversation, attributed to who wrote them, which is the whole
// difference between telling the agent something and doing something behind it.

// injectRedirectNotice tells the running turn that a redirect replaced its task. The steer
// constraints an earlier "append" wrote stay in the transcript, each saying "make sure it does
// before you finish"; without a later word that they are void, the agent and the council kept
// treating the set-aside work as owed (#254).
func (a *App) injectRedirectNotice(ctx context.Context, sid session.SessionID, task string) {
	text := "# Direction changed (from the user)\n\n" + task + "\n\n---\n" +
		"This replaces the task you were working on. The earlier task, and every mid-task steer folded into it, " +
		"is set aside: do not carry it out and do not count it toward finishing. Work only on the request above."
	a.notePromptText(ctx, sid, event.Actor{Kind: event.ActorSystem, ID: "steer"}, text)
}

// injectSteerConstraint folds a mid-turn "append" steer into the RUNNING turn as a constraint.
// The steer adjusts HOW the in-progress work is carried out, not what the task is; the loop keeps
// turnTask = original+steer, so the finish gate judges against both.
func (a *App) injectSteerConstraint(ctx context.Context, sid session.SessionID, steer string) {
	text := "# Mid-task steer (from the user)\n\n" + steer + "\n\n---\n" +
		"Apply this as a constraint on the work already in progress — do NOT restart. Adjust how you " +
		"carry out what remains so this holds, and make sure it does before you finish."
	a.notePromptText(ctx, sid, event.Actor{Kind: event.ActorSystem, ID: "steer"}, text)
}
