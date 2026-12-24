package port

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RepositoryID identifies the git repository a workspace belongs to without
// exposing its filesystem path. Linked worktrees share the main repository's
// common git directory so structural observations and learned routines stay
// reusable across temporary worktrees. Forged .git pointers without a matching
// reverse gitdir backlink are rejected.
func RepositoryID(wd string) string {
	git := repositoryGitDir(wd)
	if git == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(git)))
}

func repositoryGitDir(wd string) string {
	if strings.TrimSpace(wd) == "" {
		return ""
	}
	root, err := filepath.EvalSymlinks(wd)
	if err != nil || root == "" {
		return ""
	}
	git := filepath.Join(root, ".git")
	info, err := os.Lstat(git)
	if err != nil {
		return ""
	}
	if info.Mode().IsRegular() {
		data, err := os.ReadFile(git)
		if err != nil {
			return ""
		}
		dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
		if !ok {
			return ""
		}
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return ""
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil || filepath.Base(filepath.Dir(dir)) != "worktrees" {
			return ""
		}
		backRaw, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			return ""
		}
		back := strings.TrimSpace(string(backRaw))
		if back == "" {
			return ""
		}
		if !filepath.IsAbs(back) {
			back = filepath.Join(dir, back)
		}
		backReal, err := filepath.EvalSymlinks(back)
		if err != nil || backReal != git {
			return ""
		}
		git = filepath.Dir(filepath.Dir(dir))
	} else if !info.IsDir() {
		return ""
	}
	if _, err := os.Stat(filepath.Join(git, "HEAD")); err != nil {
		return ""
	}
	return git
}

// RoutineRepoDir locates project assets in the main checkout, even when
// called from a linked worktree. Never infer a parent for a bare repository.
func RoutineRepoDir(dataDir, wd string) string {
	git := repositoryGitDir(wd)
	if dataDir == "" || filepath.Base(git) != ".git" {
		return ""
	}
	root := filepath.Dir(git)
	for _, path := range []string{git, filepath.Join(root, ".magi"), filepath.Join(root, ".magi", "routines")} {
		if fi, err := os.Lstat(path); err == nil && !fi.IsDir() || err != nil && !os.IsNotExist(err) {
			return ""
		}
	}
	return filepath.Join(root, ".magi")
}

// RoutineStateDir holds private state and pre-migration copies, never project files.
func RoutineStateDir(dataDir, wd string) string {
	if dataDir == "" {
		return ""
	}
	id := RepositoryID(wd)
	if id == "" {
		return ""
	}
	return filepath.Join(dataDir, "plugin-data", "dummy-plug", "repos", id)
}

// RoutineScopeSalt returns the hash salt used for learned routine cues and IDs.
// Worktrees of the same git repository share "repo:<id>"; non-git directories
// keep their raw workspace path.
func RoutineScopeSalt(wd string) string {
	if id := RepositoryID(wd); id != "" {
		return "repo:" + id
	}
	return wd
}
