// Package routinefiles owns the two project files shared by linked worktrees.
// Neither a Lua path nor a file in a checkout may redirect writes outside them.
package routinefiles

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/atomicfile"
	"github.com/sayaya1090/magi/internal/filelock"
)

var asset = regexp.MustCompile(`^routines/([a-zA-Z0-9_-]+)/(routine|skill)\.md$`)

type Store struct {
	Project string // main checkout's .magi
	State   string // private plugin data
}

func (s Store) Path(rel string) string {
	if s.Project == "" || !asset.MatchString(rel) {
		return ""
	}
	return filepath.Join(s.Project, rel)
}

// Open each real directory separately. Root-relative operations also confine
// replacements racing with a symlink change.
func (s Store) dir(rel string, create bool) (*os.Root, error) {
	if s.Path(rel) == "" {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(filepath.Dir(s.Project))
	if err != nil {
		return nil, err
	}
	for _, part := range []string{".magi", "routines", strings.Split(rel, "/")[1]} {
		if create {
			if err := root.Mkdir(part, 0700); err != nil && !os.IsExist(err) {
				root.Close()
				return nil, err
			}
		}
		fi, err := root.Lstat(part)
		if err != nil || !fi.IsDir() {
			root.Close()
			if err != nil {
				return nil, err
			}
			return nil, os.ErrPermission
		}
		next, err := root.OpenRoot(part)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func (s Store) Read(rel string) ([]byte, error) {
	root, err := s.dir(rel, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return read(root, filepath.Base(rel))
}

func read(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	return root.ReadFile(name)
}

func (s Store) lock() (func(), error) {
	if s.Project == "" || s.State == "" {
		return nil, os.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return filelock.Acquire(ctx, filepath.Join(filepath.Dir(s.Project), ".git", "magi-routines.lock"))
}

// Ignore only the managed files. Sibling fixtures and authored routines can
// still be versioned. Serialize with other MAGI hosts across worktrees.
func (s Store) exclude(rel string) error {
	git, err := os.OpenRoot(filepath.Join(filepath.Dir(s.Project), ".git"))
	if err != nil {
		return err
	}
	defer git.Close()
	if err := git.Mkdir("info", 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if fi, err := git.Lstat("info"); err != nil || !fi.IsDir() {
		return os.ErrPermission
	}
	info, err := git.OpenRoot("info")
	if err != nil {
		return err
	}
	defer info.Close()
	old, err := read(info, "exclude")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	line := "/.magi/" + rel
	if strings.Contains("\n"+string(old)+"\n", "\n"+line+"\n") {
		return nil
	}
	if len(old) > 0 && old[len(old)-1] != '\n' {
		old = append(old, '\n')
	}
	return publish(info, "exclude", append(old, line+"\n"...), false)
}

func publish(root *os.Root, name string, b []byte, createOnly bool) error {
	tmp := ".magi-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if name == "exclude" {
		if fi, err := root.Lstat(name); err == nil {
			if err := f.Chmod(fi.Mode().Perm()); err != nil {
				f.Close()
				return err
			}
		}
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if createOnly {
		return root.Link(tmp, name)
	}
	return root.Rename(tmp, name)
}

// Only skills matching the last published bytes are managed. Hand edits
// survive regeneration and catalog pruning.
func (s Store) Write(rel string, b []byte, createOnly bool) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer release()
	return s.write(rel, b, createOnly)
}

func (s Store) write(rel string, b []byte, createOnly bool) error {
	root, err := s.dir(rel, b != nil)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(rel)
	old, err := read(root, name)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && createOnly {
		return os.ErrExist
	}
	stamp := filepath.Join(s.State, "generated", strings.Split(rel, "/")[1])
	if name == "skill.md" {
		if fi, e := root.Lstat("routine.md"); e != nil || !fi.Mode().IsRegular() {
			return os.ErrPermission
		}
		if err == nil {
			digest, e := os.ReadFile(stamp)
			if e != nil || !bytes.Equal(digest, fmt.Appendf(nil, "%x", sha256.Sum256(old))) {
				return os.ErrPermission
			}
		}
		if b == nil {
			return root.Remove(name)
		}
	}
	if os.IsNotExist(err) {
		if e := s.exclude(rel); e != nil {
			return e
		}
	}
	if err := publish(root, name, b, createOnly); err != nil {
		return err
	}
	if name == "skill.md" {
		if err := os.MkdirAll(filepath.Dir(stamp), 0700); err != nil {
			return err
		}
		return atomicfile.Write(stamp, fmt.Appendf(nil, "%x", sha256.Sum256(b)), 0600)
	}
	return nil
}
