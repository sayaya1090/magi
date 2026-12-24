package routinefiles

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func fixture(t *testing.T) Store {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return Store{Project: filepath.Join(dir, ".magi"), State: t.TempDir()}
}

func put(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

const def = "routines/auto-test/routine.md"
const skill = "routines/auto-test/skill.md"

func TestMigrateOnceAndPreserveEdits(t *testing.T) {
	s := fixture(t)
	put(t, filepath.Join(s.State, def), "old")
	put(t, filepath.Join(s.State, "skills/auto-test.routine.md"), "---\nsource: routine-skill\n---\nbody")
	put(t, filepath.Join(s.State, "routines/auto-test/decisions.jsonl"), "private")
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if b, e := s.Read(def); e != nil || string(b) != "old" {
		t.Fatal(e, string(b))
	}
	if b, e := s.Read(skill); e != nil || !bytes.Contains(b, []byte("body")) {
		t.Fatal(e, string(b))
	}
	if _, err := os.Stat(filepath.Join(s.Project, "routines/auto-test/decisions.jsonl")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, path := range []string{def, skill} {
		if err := exec.Command("git", "-C", filepath.Dir(s.Project), "check-ignore", "-q", ".magi/"+path).Run(); err != nil {
			t.Fatal(path, err)
		}
	}
	if err := exec.Command("git", "-C", filepath.Dir(s.Project), "check-ignore", "-q", ".magi/routines/team/routine.md").Run(); err == nil {
		t.Fatal("unrelated manual routine ignored")
	}
	if err := s.Write(skill, []byte("refresh"), false); err != nil {
		t.Fatal(err)
	}
	put(t, s.Path(skill), "user change")
	for _, b := range [][]byte{nil, []byte("generated")} {
		if err := s.Write(skill, b, false); err == nil {
			t.Fatal("overwrote edited skill")
		}
	}
	if b, _ := s.Read(skill); string(b) != "user change" {
		t.Fatal(string(b))
	}
	if err := os.RemoveAll(filepath.Dir(s.Path(def))); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(def); !os.IsNotExist(err) {
		t.Fatal("deleted file came back", err)
	}
}

func TestRejectSymlinkAndCompetingWrites(t *testing.T) {
	s := fixture(t)
	var wg sync.WaitGroup
	wins := make(chan int, 5)
	for i := range 5 {
		wg.Go(func() {
			if err := s.Write(def, []byte(strings.Repeat("x", i+1)), true); err == nil {
				wins <- i
			} else if !os.IsExist(err) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(wins) != 1 {
		t.Fatal(len(wins))
	}
	if b, e := s.Read(def); e != nil || len(b) != 1+<-wins {
		t.Fatal(e, string(b))
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.Project, "routines", "redirect")); err != nil {
		t.Skip(err)
	}
	for _, rel := range []string{"routines/redirect/routine.md", "routines/../routine.md", "routines/a/other.md"} {
		if err := s.Write(rel, []byte("test"), true); err == nil {
			t.Fatal(rel)
		}
	}
}

func TestMigrationConflictPreservesBothDefinitions(t *testing.T) {
	s := fixture(t)
	put(t, filepath.Join(s.State, def), "legacy")
	put(t, s.Path(def), "authored")
	if err := s.Migrate(); err == nil {
		t.Fatal("expected a migration conflict")
	}
	for path, want := range map[string]string{filepath.Join(s.State, def): "legacy", s.Path(def): "authored"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", path, got, err)
		}
	}
}
