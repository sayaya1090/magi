package routinefiles

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sayaya1090/magi/internal/atomicfile"
)

// Migrate copies legacy assets once, keeping the old bytes as a backup.
// A per-name receipt prevents a later deletion from resurrecting a routine.
// No attempt history, approvals or other private files enter the checkout.
func (s Store) Migrate() error {
	legacy := filepath.Join(s.State, "routines")
	entries, err := os.ReadDir(legacy)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		rel := "routines/" + name + "/routine.md"
		if s.Path(rel) == "" {
			continue
		}
		receipt := filepath.Join(s.State, "migrated", name)
		if _, err := os.Stat(receipt); err == nil {
			continue
		}
		if err := s.migrate(name, rel, receipt); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

func (s Store) migrate(name, rel, receipt string) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Stat(receipt); err == nil {
		return nil
	}
	old, err := os.OpenRoot(s.State)
	if err != nil {
		return err
	}
	defer old.Close()
	body, err := read(old, rel)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := s.Read(rel)
	if os.IsNotExist(err) {
		if err = s.write(rel, body, true); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !bytes.Equal(current, body) {
		return fmt.Errorf("different project routine already exists, kept both copies")
	}
	skill, err := read(old, "skills/"+name+".routine.md")
	if err == nil && bytes.Contains(skill, []byte("\nsource: routine-skill\n")) {
		if err = s.write("routines/"+name+"/skill.md", skill, true); err != nil && !os.IsExist(err) {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(receipt), 0700); err != nil {
		return err
	}
	return atomicfile.Write(receipt, []byte("migrated\n"), 0600)
}
