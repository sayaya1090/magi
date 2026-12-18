package port

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestRepositoryIDMatchesRealGitWorktreesAndIsolatesSeparateRepos(t *testing.T) {
	main := t.TempDir()
	runGitTest(t, main, "init", "-q")
	if err := os.WriteFile(filepath.Join(main, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, main, "add", "README.md")
	runGitTest(t, main, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "init")

	wtA := filepath.Join(t.TempDir(), "wt-a")
	wtB := filepath.Join(t.TempDir(), "wt-b")
	runGitTest(t, main, "worktree", "add", "-q", "-b", "branch-a", wtA)
	runGitTest(t, main, "worktree", "add", "-q", "-b", "branch-b", wtB)

	mainID := RepositoryID(main)
	idA := RepositoryID(wtA)
	idB := RepositoryID(wtB)
	if mainID == "" || idA != mainID || idB != mainID {
		t.Fatalf("worktrees must share repository ID: main=%q A=%q B=%q", mainID, idA, idB)
	}
	if RoutineScopeSalt(wtA) != "repo:"+mainID || RoutineScopeSalt(wtB) != RoutineScopeSalt(wtA) {
		t.Fatalf("unexpected scope salt: A=%q B=%q", RoutineScopeSalt(wtA), RoutineScopeSalt(wtB))
	}

	other := t.TempDir()
	runGitTest(t, other, "init", "-q")
	otherID := RepositoryID(other)
	if otherID == "" || otherID == mainID {
		t.Fatalf("separate repository collided: main=%q other=%q", mainID, otherID)
	}

	plain := t.TempDir()
	if got := RepositoryID(plain); got != "" {
		t.Fatalf("non-git dir got repository ID %q", got)
	}
	if got := RoutineScopeSalt(plain); got != plain {
		t.Fatalf("non-git salt = %q, want %q", got, plain)
	}

	// Forged .git pointer without reverse backlink must be rejected.
	forged := t.TempDir()
	rawGit, err := os.ReadFile(filepath.Join(wtA, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, ".git"), rawGit, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := RepositoryID(forged); got != "" {
		t.Fatalf("forged worktree got repository ID %q (raw=%q)", got, strings.TrimSpace(string(rawGit)))
	}
}
