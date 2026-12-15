package git

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sayaya1090/magi/internal/port"
)

func managedChange() port.ExperienceChange {
	return port.ExperienceChange{ObjectID: "stable-object", OperationID: "op1", ObservationID: "observation1", Owner: "plugin:engram", Kind: "memory", State: "active", Memory: &port.Memory{Text: "compiler port memory original"}, Source: "plugin:engram"}
}

func TestManagedExperienceCorrectionWithdrawalAndRetry(t *testing.T) {
	ctx := context.Background()
	s := New(t.TempDir())
	c := managedChange()
	first, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.ApplyExperience(ctx, c)
	if err != nil || retry != first {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	c.OperationID = "op2"
	c.ExpectedRevision = first.Revision
	c.Memory = &port.Memory{Text: "compiler port memory corrected"}
	second, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	mem, _, err := s.Retrieve(ctx, "compiler", nil)
	if err != nil || len(mem) != 1 || mem[0].Text != c.Memory.Text {
		t.Fatalf("correction duplicated/stale: %+v %v", mem, err)
	}
	stale := c
	stale.OperationID = "stale"
	if _, err := s.ApplyExperience(ctx, stale); err == nil {
		t.Fatal("stale update accepted")
	}
	c.OperationID = "withdraw"
	c.State = "withdrawn"
	c.ExpectedRevision = second.Revision
	c.Memory = nil
	withdrawn, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	retry, err = s.ApplyExperience(ctx, c)
	if err != nil || retry != withdrawn {
		t.Fatalf("withdraw retry: %+v %v", retry, err)
	}
	mem, _, err = s.Retrieve(ctx, "compiler", nil)
	if err != nil || len(mem) != 0 {
		t.Fatalf("withdrawn object still retrieved: %+v %v", mem, err)
	}
	c.OperationID = "restore"
	c.State = "active"
	c.ExpectedRevision = withdrawn.Revision
	c.Memory = &port.Memory{Text: "compiler port restored"}
	if _, err := s.ApplyExperience(ctx, c); err != nil {
		t.Fatal(err)
	}
	inv, err := s.Inventory(ctx)
	if err != nil || len(inv) != 1 || inv[0].Name != "managed:stable-object" {
		t.Fatalf("managed inventory: %+v %v", inv, err)
	}
	if err := s.Forget(ctx, inv[0].Name); err != nil {
		t.Fatal(err)
	}
	mem, _, err = s.Retrieve(ctx, "compiler", nil)
	if err != nil || len(mem) != 0 {
		t.Fatalf("forgotten managed object still active: %+v %v", mem, err)
	}
}

func TestManagedExperienceRejectsForeignOwnerAndOperationReuse(t *testing.T) {
	ctx := context.Background()
	s := New(t.TempDir())
	c := managedChange()
	r, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	c.Memory = &port.Memory{Text: "different"}
	if _, err := s.ApplyExperience(ctx, c); err == nil {
		t.Fatal("operation reuse accepted")
	}
	c.OperationID = "foreign"
	c.ExpectedRevision = r.Revision
	c.Owner = "plugin:other"
	if _, err := s.ApplyExperience(ctx, c); err == nil {
		t.Fatal("foreign owner accepted")
	}
	c = managedChange()
	c.ObjectID = "../escape"
	if _, err := s.ApplyExperience(ctx, c); err == nil {
		t.Fatal("unsafe ID accepted")
	}
}

func TestManagedExperienceTwoStoreInstancesCAS(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := New(dir)
	c := managedChange()
	r, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, op := range []string{"a", "b"} {
		wg.Add(1)
		go func(op string) {
			defer wg.Done()
			<-start
			next := c
			next.ExpectedRevision = r.Revision
			next.OperationID = op
			_, err := New(dir).ApplyExperience(ctx, next)
			results <- err
		}(op)
	}
	close(start)
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("one CAS writer must win, got %d", success)
	}
}

func TestManagedAutomaticSkillRejectsUnverified(t *testing.T) {
	c := managedChange()
	c.Kind = "skill"
	c.Memory = nil
	c.Skill = &port.Skill{Name: "compiler", Body: "run compiler"}
	c.HostOutcome = "error"
	if _, err := New(t.TempDir()).ApplyExperience(context.Background(), c); err == nil {
		t.Fatal("unverified skill accepted")
	}
}

func TestManagedNewObservationDoesNotChangeContentIdentity(t *testing.T) {
	ctx := context.Background()
	s := New(t.TempDir())
	c := managedChange()
	first, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := s.Retrieve(ctx, "compiler", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.ExpectedRevision = first.Revision
	c.OperationID = "independent-op"
	c.ObservationID = "independent-observation"
	second, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := s.Retrieve(ctx, "compiler", nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision == second.Revision || first.ContentRevision != second.ContentRevision || len(before) != 1 || len(after) != 1 || before[0].ID != after[0].ID {
		t.Fatalf("observation changed content identity: %+v %+v %+v %+v", first, second, before, after)
	}
}

func TestManagedHistoryKeepsRetryAndVisibility(t *testing.T) {
	ctx := context.Background()
	s := New(t.TempDir())
	first := managedChange()
	receipt, err := s.ApplyExperience(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	prev := receipt
	for i := 0; i < hotReceiptLimit+2; i++ {
		c := first
		c.OperationID = fmt.Sprintf("update%d", i)
		c.ExpectedRevision = prev.Revision
		prev, err = s.ApplyExperience(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "managed", first.ObjectID+".json"))
	var record managedRecord
	if err != nil || json.Unmarshal(b, &record) != nil || record.Version != 2 || len(record.Operations) > hotReceiptLimit {
		t.Fatal(err, record.Version)
	}
	if got, err := s.ApplyExperience(ctx, first); err != nil || got != receipt {
		t.Fatal(got, err)
	}
	first.HostOutcome = "changed"
	if _, err := s.ApplyExperience(ctx, first); err == nil {
		t.Fatal("accepted changed retry")
	}
	if got, err := s.SearchManagedExperience(ctx, "", "memory", 0, 0); err != nil || len(got) != 1 || got[0].Revision != prev.Revision {
		t.Fatal(got, err)
	}
}

func TestManagedSnapshotMatchesLiveRankingWithoutMutatingInventory(t *testing.T) {
	t.Setenv("MAGI_CONFIG_DIR", t.TempDir())
	s := New(t.TempDir())
	ctx := context.Background()
	for i, text := range []string{"compiler checks", "archive database", "compiler expired"} {
		c := managedChange()
		c.ObjectID = fmt.Sprintf("record%d", i)
		c.Memory.Text = text
		if i == 2 {
			c.Memory.ValidUntil = "2001-02-03"
		}
		if _, err := s.ApplyExperience(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.SearchManagedExperience(ctx, "", "memory", 0, 0)
	if err != nil || len(rows) != 3 {
		t.Fatal(rows, err)
	}
	before := digestJSON(rows)
	for _, q := range []string{"compiler", "database", "compiler"} {
		want, err := s.SearchManagedExperience(ctx, q, "memory", 0, 6)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.RankManagedSnapshot(ctx, rows, q, 0, 6)
		if err != nil || len(got) != 1 || digestJSON(got) != digestJSON(want) || digestJSON(rows) != before {
			t.Fatalf("%s: %v %v %v", q, got, want, err)
		}
	}
}

func TestManagedInventoryReportsIncompleteRead(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "managed")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root).SearchManagedExperience(context.Background(), "", "memory", 0, 0); err == nil {
		t.Fatal("corrupt inventory reported as empty")
	}
}
