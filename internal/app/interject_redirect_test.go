package app

import (
	"context"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/command"
)

// #254: the person says "drop that, just do X". Whatever had been folded into the old task must
// go with it — not be claimed answered at the finish, and not left standing in the transcript as
// a live steer the agent and the council keep judging against.
func TestARedirectSetsAsideWhatWasFoldedIntoTheOldTask(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t)
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A leftover folded into the task at its start, exactly as reviewWaitingAtTurnStart does it.
	task, _ := a.applyInterjectRoute(ctx, sid, "append", "OLD ship the release", "m-stale", "STALE re-verify every doc", func() {})
	a.noteFolded(sid, "m-stale")

	got, changed := a.applyInterjectRoute(ctx, sid, "redirect", task, "m-new", "NEW drop the rest, only push main", func() {})
	if !changed || got != "NEW drop the rest, only push main" {
		t.Fatalf("redirect must re-anchor on the new request alone, got (%q, %v)", got, changed)
	}
	if strings.Contains(got, "STALE") || strings.Contains(got, "OLD") {
		t.Errorf("the task the council judges still carries set-aside work: %q", got)
	}
	if left := a.takeFolded(sid); len(left) != 0 {
		t.Errorf("a folded message set aside by the redirect would be claimed answered at the finish: %v", left)
	}
	if !promptContains(t, a, sid, "Direction changed", "NEW drop the rest, only push main", "set aside") {
		t.Error("no word in the transcript that the earlier steers are void; they still read as owed")
	}
}

// The counterpart that must not move: an append still folds in and is still paired at the finish.
func TestAnAppendStillKeepsWhatWasFolded(t *testing.T) {
	ctx := context.Background()
	a := newTestApp(t)
	sid, err := a.CreateSession(ctx, command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.noteFolded(sid, "m-1")
	got, changed := a.applyInterjectRoute(ctx, sid, "append", "TASK", "m-2", "ALSO this", func() {})
	if !changed || !strings.Contains(got, "TASK") || !strings.Contains(got, "ALSO this") {
		t.Fatalf("append must keep both, got (%q, %v)", got, changed)
	}
	if left := a.takeFolded(sid); len(left) != 1 || left[0] != "m-1" {
		t.Errorf("an append must not touch what was folded before it: %v", left)
	}
	if promptContains(t, a, sid, "Direction changed") {
		t.Error("an append is not a change of direction")
	}
}

// Both places the model decides between append and something else name the case: a request that
// sets the work aside is never an append, and a message waiting from before such a task is not
// folded into it.
func TestSettingWorkAsideIsNeverAnAppend(t *testing.T) {
	if !strings.Contains(startTriageSystem, "never append it, choose queue") {
		t.Error("turn-start triage does not keep a waiting message out of a task that sets earlier work aside")
	}
	a := newTestApp(t)
	sid, err := a.CreateSession(context.Background(), command.CreateSession{Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.noteInterjection(sid, "TASK", "m-x", "drop that, just do X")
	// Read the staged note itself: takeInterjectNotes prunes any whose message is not queued.
	a.mu.Lock()
	note := a.stateLocked(sid).interjectNotes["m-x"]
	a.mu.Unlock()
	if !strings.Contains(note, "is a redirect, never an append") {
		t.Errorf("the mid-turn note does not say a set-aside request is a redirect: %q", note)
	}
}
