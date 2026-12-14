package app

import (
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
)

func TestResurfacedBranchesStayOneRequestAfterFailure(t *testing.T) {
	a, s, _ := spawnApp(t, &readerEvidenceLLM{})
	evs := []event.Event{userPromptEvt(t, "seed", "first"), userPromptEvt(t, "a", "queued")}
	for _, pair := range [][2]string{{"b", "a"}, {"c", "a"}, {"d", "b"}, {"e", "c"}} {
		e := promptEv(t, pair[0], "queued", pair[1])
		e.Actor.Kind = event.ActorUser
		evs = append(evs, e)
	}
	for i := range evs {
		evs[i].Seq = int64(i + 1)
	}
	if msgs := reconstruct(evs); len(msgs) != 2 {
		t.Fatal(len(msgs))
	}
	tc := turnCtx{s: s}
	seed, baseline := a.seedTurnTask(t.Context(), tc, evs)
	if seed != "first" || baseline != len(evs) {
		t.Fatal(seed, baseline)
	}
	pending := a.deferredInterjectIDs(s.ID)
	if len(pending) != 1 || !pending["e"] {
		t.Fatal(pending)
	}
	if hasUnansweredPrompt(evs[1:], pending) {
		t.Fatal("obsolete copies triggered another turn")
	}
	evs = append(evs, userPromptEvt(t, "new", "queued"))
	if got := userPromptEntries(dropResurfacedOrigins(evs)); len(got) != 3 || got[2].MsgID != "new" {
		t.Fatal(got)
	}
	n, _ := a.detectInterjections(t.Context(), tc, evs, seed, baseline)
	if n != len(evs) || !a.deferredInterjectIDs(s.ID)["new"] {
		t.Fatal(n)
	}
}
