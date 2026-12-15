package lua

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	expgit "github.com/sayaya1090/magi/internal/adapter/experience/git"
	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
	"github.com/sayaya1090/magi/internal/port"
)

type journalAnalyzer struct {
	inputs []string
	reply  string
	during func()
}

func (a *journalAnalyzer) Analyze(_ context.Context, _, text, _ string) (string, error) {
	a.inputs = append(a.inputs, text)
	if a.during != nil {
		a.during()
	}
	return a.reply, nil
}
func journalHost(t *testing.T, wd, data string, a *journalAnalyzer) *Host {
	t.Helper()
	h := NewHostWithConfig(HostConfig{ToolSink: builtin.NewRegistry(), ContextReg: &fakeContextReg{}, Analyzer: a, Experience: expgit.New(filepath.Join(wd, "experience")), DataDir: data, Runtime: RuntimeInfo{Workdir: wd}})
	if _, err := h.Load(context.Background(), filepath.Join("..", "..", "..", "..", "plugins", "engram")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.DrainEvents(5 * time.Second) })
	return h
}

func TestEngramFactsRetryAndIsolateBatches(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	k := "engram_inbox_v1:" + wd
	a := &journalAnalyzer{reply: "malformed"}
	h := journalHost(t, wd, data, a)
	h.FireEventWith("user_message", map[string]string{"session": "a", "text": "check the repository journal"})
	h.FireEventWith("turn_finished", map[string]string{"session": "a", "text": "verified the journal state", "outcome": "verified", "memory_shown": "2", "memory_pulls": "1", "memory_hits": "1", "tokens": "42"})
	h.DrainEvents(5 * time.Second)
	m := readEngramStore(t, data)
	if !strings.Contains(fmt.Sprint(m[k]), "journal state") || !strings.Contains(fmt.Sprint(m["recall_stats_v1:"+wd]), `"hit_verified":1`) {
		t.Fatal(m)
	}
	a.reply = `{"lesson":null,"skill":null}`
	a.during = func() {
		state := readEngramStore(nil, data)
		var list []any
		json.Unmarshal([]byte(state[k].(string)), &list)
		list = append(list, map[string]string{"session": "b", "outcome": "unverified", "window": "second pending message"})
		raw, _ := json.Marshal(list)
		state[k] = string(raw)
		writeEngramStore(nil, data, state)
	}
	h = journalHost(t, wd, data, a)
	h.DispatchCommand("/engram-reflect", nil)
	pending := fmt.Sprint(readEngramStore(t, data)[k])
	if len(a.inputs) != 2 || strings.Contains(pending, "journal state") || !strings.Contains(pending, "second pending message") {
		t.Fatalf("inputs %d pending %s", len(a.inputs), pending)
	}
}

func TestEngramFactsCheckpointSurvivesWriteFailure(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	k := "engram_inbox_v1:" + wd
	path := filepath.Join(wd, "experience", "managed")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}

	a := &journalAnalyzer{reply: `{"lesson":{"task":"disk retry","approach":"recover","outcome":"success","lesson":"preserve the initial extraction"}}`}
	a.during = func() {
		if err := os.WriteFile(path, []byte("blocked"), 0600); err != nil {
			t.Error(err)
		}
	}
	h := journalHost(t, wd, data, a)
	h.FireEventWith("user_message", map[string]string{"session": "a", "text": "check the repository journal"})
	h.FireEventWith("turn_finished", map[string]string{"session": "a", "text": "verified the journal state", "outcome": "verified"})
	h.DrainEvents(5 * time.Second)
	if !strings.Contains(fmt.Sprint(readEngramStore(t, data)[k]), "extracted") {
		t.Fatal("no extraction checkpoint")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	h = journalHost(t, wd, data, a)
	state := readEngramStore(t, data)
	state[k] = strings.ReplaceAll(state[k].(string), `"until_epoch":`, `"expired":`)
	writeEngramStore(t, data, state)
	h.DispatchCommand("/engram-flush-facts", nil)
	rows, err := expgit.New(filepath.Join(wd, "experience")).SearchManagedExperience(context.Background(), "", "memory", 0, 0)
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Memory.Text, "initial extraction") || len(a.inputs) != 1 {
		t.Fatalf("calls %d err %v: %v", len(a.inputs), err, rows)
	}
	if _, err := os.Stat(filepath.Join(wd, "SESSION_SUMMARY.md")); !os.IsNotExist(err) {
		t.Fatal("managed learning created a root ledger")
	}
}

func TestEngramReflectionBoundedAndReadOnlyOnPartialText(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	s := expgit.New(filepath.Join(wd, "experience"))
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("memory%d", i)
		if _, err := s.ApplyExperience(ctx, port.ExperienceChange{ObjectID: id, OperationID: "op" + id, ObservationID: "obs" + id, Owner: "plugin:engram", Kind: "memory", State: "active", Memory: &port.Memory{Text: strings.Repeat("journal recovery ", 900) + "tail", Description: "journal recovery"}, Source: "plugin:engram"}); err != nil {
			t.Fatal(err)
		}
	}
	writeEngramStore(t, data, map[string]any{"reflection_inbox_v1:" + wd: `[{"session":"a","text":"journal recovery"}]`})
	a := &journalAnalyzer{reply: `{"actions":[{"op":"update","object_id":"memory0","text":"truncated"}]}`}
	h := journalHost(t, wd, data, a)
	h.DispatchCommand("/engram-reflect", nil)
	if len(a.inputs) != 1 || len(a.inputs[0]) > 4400 || !strings.Contains(a.inputs[0], "read-only excerpt") {
		t.Fatalf("unexpected reflection input: %.200s", fmt.Sprint(a.inputs))
	}
	got, err := s.SearchManagedExperience(ctx, "memory0", "memory", 0, 1)
	if err != nil || len(got) != 1 || !strings.HasSuffix(got[0].Memory.Text, "tail") {
		t.Fatal("partial update", err)
	}
}

func TestEngramFactsOnlyBatchSameSessionAndOutcome(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	a := &journalAnalyzer{reply: `{"lesson":null,"skill":null}`}
	h := journalHost(t, wd, data, a)
	turn := func(sid, outcome, text string) {
		h.FireEventWith("user_message", map[string]string{"session": sid, "text": text})
		h.FireEventWith("turn_finished", map[string]string{"session": sid, "text": "same short observation", "outcome": outcome})
		h.DrainEvents(5 * time.Second)
	}
	turn("alpha", "unverified", "pending first")
	turn("beta", "unverified", "pending second")
	turn("gamma", "verified", "different settled observation")
	turn("gamma", "verified", "different settled observation")
	if len(a.inputs) != 1 || strings.Contains(a.inputs[0], "pending") {
		t.Fatal(a.inputs)
	}
	h.DispatchCommand("/engram-flush-facts", nil)
	if len(a.inputs) != 2 || !strings.Contains(a.inputs[1], "pending first") || strings.Contains(a.inputs[1], "pending second") {
		t.Fatal(a.inputs)
	}
}

func TestEngramIdleDreamFailureDoesNotSpendInterval(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	s := expgit.New(filepath.Join(wd, "experience"))
	_, err := s.ApplyExperience(context.Background(), port.ExperienceChange{ObjectID: "alpha", OperationID: "op", ObservationID: "obs", Owner: "plugin:engram", Kind: "memory", State: "active", Memory: &port.Memory{Text: "observed value", Status: "conflicted", Tier: "reference"}})
	if err != nil {
		t.Fatal(err)
	}
	dirty, epoch := "dream_dirty_v1:"+wd, "dream_last_epoch_v1:"+wd
	writeEngramStore(t, data, map[string]any{dirty: "1"})
	a := &journalAnalyzer{reply: "invalid"}
	h := journalHost(t, wd, data, a)
	idle := func() { h.FireEvent("idle"); h.DrainEvents(5 * time.Second) }
	idle()
	state := readEngramStore(t, data)
	if len(a.inputs) != 1 || state[dirty] != "1" || state[epoch] != nil {
		t.Fatalf("failed run consumed interval: %d %v %v", len(a.inputs), state[dirty], state[epoch])
	}
	idle()
	if len(a.inputs) != 1 {
		t.Fatal("missing failure backoff")
	}
	state["dream_failed_epoch_v1:"+wd] = "0"
	writeEngramStore(t, data, state)
	a.reply = `{"merges":[]}`
	idle()
	state = readEngramStore(t, data)
	if len(a.inputs) != 2 || state[dirty] != "0" || state[epoch] == nil {
		t.Fatal("idle failed to resume")
	}
}

func TestEngramLedgerRequiresOptInAndRelevantQuery(t *testing.T) {
	wd := t.TempDir()
	seed := "| 일시 | 사용자 | 분류 | 작업 | 시도한 접근 | 결과 | 교훈 |\n| :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n| 2026-08-01T09:00:00Z | person | check | cluster monitor | count | ✅ 성공 | cluster monitor uses metrics |\n"
	if err := os.WriteFile(filepath.Join(wd, "SESSION_SUMMARY.md"), []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}
	for _, opt := range []bool{false, true} {
		reg := &fakeContextReg{}
		cfg := HostConfig{ToolSink: builtin.NewRegistry(), ContextReg: reg, DataDir: t.TempDir(), Runtime: RuntimeInfo{Workdir: wd}}
		if opt {
			cfg.PluginConfigs = map[string]map[string]any{"engram": {"inject_ledger": true}}
		}
		h := NewHostWithConfig(cfg)
		if _, err := h.Load(context.Background(), filepath.Join("..", "..", "..", "..", "plugins", "engram")); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{"계속", "ㄱㄱ", "other task", "cluster monitor metrics"} {
			chunks, err := reg.providers[0].Provide(context.Background(), port.ContextQuery{Prompt: q})
			if err != nil || (len(chunks) != 0) != (opt && q == "cluster monitor metrics") {
				t.Fatalf("opt=%v q=%s: %v %v", opt, q, chunks, err)
			}
		}
	}
}

func TestEngramReflectionOnlySkipsItsOwnVerifiedObservation(t *testing.T) {
	for _, tc := range []struct {
		name, status, outcome string
		calls                 int
	}{
		{"isolated", "observed", "verified", 0},
		{"uncertain", "hypothesis", "verified", 1},
		{"unverified", "observed", "unverified", 1},
		{"competing", "observed", "verified", 1},
		{"changed middle", "observed", "verified", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wd, data := t.TempDir(), t.TempDir()
			a := &journalAnalyzer{reply: fmt.Sprintf(`{"lesson":{"task":"journal recovery","approach":"replay","outcome":"success","status":%q,"lesson":%q}}`, tc.status, strings.Repeat("checkpoint ", 160)+"end")}
			h := journalHost(t, wd, data, a)
			h.FireEventWith("user_message", map[string]string{"session": "once", "text": "investigate journal recovery"})
			h.FireEventWith("turn_finished", map[string]string{"session": "once", "text": "replayed the journal", "outcome": "verified"})
			h.DrainEvents(5 * time.Second)
			k := "reflection_inbox_v1:" + wd
			state := readEngramStore(t, data)
			var items []map[string]any
			if err := json.Unmarshal([]byte(fmt.Sprint(state[k])), &items); err != nil || len(items) != 1 || items[0]["object_id"] == nil {
				t.Fatalf("missing queued lesson: %v %v", err, items)
			}
			if tc.outcome != "verified" {
				items[0]["outcome"] = tc.outcome
				raw, _ := json.Marshal(items)
				state[k] = string(raw)
				writeEngramStore(t, data, state)
				h = journalHost(t, wd, data, a)
			}
			if tc.name == "competing" || tc.name == "changed middle" {
				s := expgit.New(filepath.Join(wd, "experience"))
				ctx := context.Background()
				rows, err := s.SearchManagedExperience(ctx, "journal", "memory", 0, 1)
				if err != nil || len(rows) != 1 {
					t.Fatal(rows, err)
				}
				r := rows[0]
				id, rev := "other", ""
				if tc.name == "changed middle" {
					id, rev = r.ObjectID, r.Revision
				}
				m := *r.Memory
				m.Text = m.Text[:850] + " corrected " + m.Text[850:]
				if _, err := s.ApplyExperience(ctx, port.ExperienceChange{ObjectID: id, ExpectedRevision: rev, OperationID: "another", ObservationID: "anotherobs", Owner: "plugin:engram", Kind: "memory", State: "active", HostOutcome: "verified", Memory: &m, Source: "plugin:engram"}); err != nil {
					t.Fatal(err)
				}
			}
			a.inputs = nil
			a.reply = `{"actions":[]}`
			_, err := h.DispatchCommand("/engram-reflect", nil)
			if len(a.inputs) != tc.calls || strings.Contains(fmt.Sprint(readEngramStore(t, data)[k]), "checkpoint") {
				t.Fatalf("calls=%d want %d: %v", len(a.inputs), tc.calls, err)
			}
		})
	}
}

func TestEngramCompactionSurvivesReflectionBackoff(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	writeEngramStore(t, data, map[string]any{"reflection_failures_v1:" + wd: "3", "reflection_fail_epoch_v1:" + wd: fmt.Sprint(time.Now().Unix())})
	a := &journalAnalyzer{reply: `{"actions":[]}`}
	h := journalHost(t, wd, data, a)
	for i := 0; i < 2; i++ {
		h.FireEventWith("context_compacted", map[string]string{"session": "a", "summary": "deferred summary"})
		h.DrainEvents(5 * time.Second)
	}
	k := "reflection_inbox_v1:" + wd
	if len(a.inputs) != 0 || strings.Count(fmt.Sprint(readEngramStore(t, data)[k]), "deferred summary") != 1 {
		t.Fatalf("expected one pending summary, calls=%d", len(a.inputs))
	}
	h = journalHost(t, wd, data, a)
	h.DispatchCommand("/engram-reflect", nil)
	if len(a.inputs) != 1 || !strings.Contains(a.inputs[0], "deferred summary") || strings.Contains(fmt.Sprint(readEngramStore(t, data)[k]), "deferred summary") {
		t.Fatal("summary was not replayed once after reload")
	}
}

type testDreamStore interface {
	port.ExperienceStore
	port.ManagedExperienceInspector
}

type dreamInventory struct {
	testDreamStore
	fail bool
}

func (s dreamInventory) SearchManagedExperience(_ context.Context, q, kind string, _ float64, limit int) ([]port.ManagedRecordSummary, error) {
	if s.fail {
		return nil, fmt.Errorf("inventory unavailable")
	}
	if q != "" {
		return nil, nil
	}
	var rows []port.ManagedRecordSummary
	for i := 0; i < 201 && (limit == 0 || i < limit); i++ {
		m := &port.Memory{Text: fmt.Sprintf("record %d", i)}
		if i == 200 {
			m.Status = "conflicted"
		}
		rows = append(rows, port.ManagedRecordSummary{Memory: m, ObjectID: fmt.Sprintf("id%d", i), Kind: kind, State: "active", Revision: "current"})
	}
	return rows, nil
}
func TestEngramDreamInventoryCompleteness(t *testing.T) {
	for _, fail := range []bool{false, true} {
		wd, data := t.TempDir(), t.TempDir()
		a := &journalAnalyzer{reply: `{"merges":[]}`}
		h := NewHostWithConfig(HostConfig{ToolSink: builtin.NewRegistry(), ContextReg: &fakeContextReg{}, Analyzer: a, Experience: dreamInventory{expgit.New(t.TempDir()), fail}, DataDir: data, Runtime: RuntimeInfo{Workdir: wd}})
		if _, err := h.Load(context.Background(), filepath.Join("..", "..", "..", "..", "plugins", "engram")); err != nil {
			t.Fatal(err)
		}
		_, out := h.DispatchCommand("/engram-dream", nil)
		if fail {
			if !strings.Contains(fmt.Sprint(out), "미완료") || readEngramStore(t, data)["dream_dirty_v1:"+wd] != "1" {
				t.Fatal(out)
			}
		} else if len(a.inputs) != 1 || !strings.Contains(a.inputs[0], "id200") {
			t.Fatal(out, len(a.inputs))
		}
	}
}

func TestEngramMigrationAndExportKeepOriginals(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	dir := filepath.Join(wd, ".magi", "experience")
	if err := os.MkdirAll(filepath.Join(dir, "memories"), 0700); err != nil {
		t.Fatal(err)
	}
	seed := "human paragraph\n| 2026-01-01 | me | build | cache | use | ✅ 성공 | cache hit |\n## 이전 기록 (정정·아카이브 — 회상에 주입되지 않음)\n| 2026-01-01 | me | build | obsolete | use | ✅ 성공 | obsolete |\n"
	originals := map[string]string{filepath.Join(wd, "SESSION_SUMMARY.md"): seed, filepath.Join(dir, "memories", "old.md"): "legacy pineapple\n"}
	for path, body := range originals {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := expgit.New(dir)
	h := NewHostWithConfig(HostConfig{ToolSink: builtin.NewRegistry(), ContextReg: &fakeContextReg{}, Experience: store, DataDir: data, Runtime: RuntimeInfo{Workdir: wd}})
	ctx := context.Background()
	if _, err := h.Load(ctx, filepath.Join("..", "..", "..", "..", "plugins", "engram")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		_, msg := h.DispatchCommand("/engram-migrate", nil)
		rows, err := store.SearchManagedExperience(ctx, "", "memory", 0, 0)
		if err != nil || len(rows) != 2 {
			t.Fatalf("%v %v %v", msg, rows, err)
		}
	}
	if ms, _, err := store.Retrieve(ctx, "pineapple", nil); err != nil || len(ms) != 1 {
		t.Fatal(ms, err)
	}
	_, out := h.DispatchCommand("/engram-summary", nil)
	files, _ := filepath.Glob(filepath.Join(wd, ".magi", "exports", "*.md"))
	if len(files) != 1 {
		t.Fatal(out)
	}
	b, err := os.ReadFile(files[0])
	if err != nil || strings.Contains(string(b), "obsolete") || !strings.Contains(string(b), "cache hit") {
		t.Fatal(err, string(b))
	}
	rows, _ := store.SearchManagedExperience(ctx, "pineapple", "memory", 0, 1)
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	if err := store.Forget(ctx, "managed:"+rows[0].ObjectID); err != nil {
		t.Fatal(err)
	}
	h.DispatchCommand("/engram-migrate", nil)
	if ms, _, err := store.Retrieve(ctx, "pineapple", nil); err != nil || len(ms) != 0 {
		t.Fatal(ms, err)
	}
	for path, body := range originals {
		if b, err := os.ReadFile(path); err != nil || string(b) != body {
			t.Fatal(path, err)
		}
	}
}

type longDreamRecords struct{ testDreamStore }

func (s longDreamRecords) SearchManagedExperience(_ context.Context, q, kind string, _ float64, limit int) ([]port.ManagedRecordSummary, error) {
	var rows []port.ManagedRecordSummary
	for i := 0; i < 13; i++ {
		id := fmt.Sprintf("item%02d", i)
		if q != "" && id < strings.TrimSpace(q)[:6] {
			continue
		}
		m := &port.Memory{Text: id + strings.Repeat("한", 1500), Status: "conflicted"}
		if i == 12 {
			m.Text = strings.Repeat("x", 13000)
		}
		rows = append(rows, port.ManagedRecordSummary{ObjectID: id, Revision: "first", Memory: m, Kind: "memory", State: "active"})
		if limit > 0 && len(rows) >= limit {
			break
		}
	}
	return rows, nil
}

func TestEngramDreamSplitsLongGroupsAndResumes(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	a := &journalAnalyzer{reply: `{"merges":[]}`}
	for pass := 0; pass < 2; pass++ {
		h := NewHostWithConfig(HostConfig{ToolSink: builtin.NewRegistry(), ContextReg: &fakeContextReg{}, Experience: longDreamRecords{expgit.New(t.TempDir())}, Analyzer: a, DataDir: data, Runtime: RuntimeInfo{Workdir: wd}})
		if _, err := h.Load(context.Background(), filepath.Join("..", "..", "..", "..", "plugins", "engram")); err != nil {
			t.Fatal(err)
		}
		_, out := h.DispatchCommand("/engram-dream", nil)
		if strings.Contains(fmt.Sprint(out), "미완료") != (pass == 0) || !strings.Contains(fmt.Sprint(out), "병합 제외=1") {
			t.Fatal(out)
		}
	}
	if len(a.inputs) != 6 {
		t.Fatal(len(a.inputs))
	}
	for _, input := range a.inputs {
		if len(input) > 12000 {
			t.Fatal(len(input))
		}
	}
	for i := 0; i < 12; i++ {
		if strings.Count(strings.Join(a.inputs, "\n"), fmt.Sprintf("id=item%02d ", i)) != 1 {
			t.Fatalf("missing or repeated record %d", i)
		}
	}
}

func TestEngramCorrectionKeepsConcurrentRevision(t *testing.T) {
	wd, data := t.TempDir(), t.TempDir()
	s := expgit.New(filepath.Join(wd, "experience"))
	c := port.ExperienceChange{ObjectID: "correction", OperationID: "initial", ObservationID: "obs", Owner: "plugin:engram", Source: "plugin:engram", Kind: "memory", State: "active", Memory: &port.Memory{Text: "compiler port original"}}
	ctx := context.Background()
	r, err := s.ApplyExperience(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	a := &journalAnalyzer{reply: `{"lesson":{"task":"compiler port","approach":"retry","outcome":"success","lesson":"compiler port update","replaces":1}}`}
	a.during = func() {
		c.OperationID, c.ObservationID, c.ExpectedRevision = "concurrent", "next", r.Revision
		c.Memory.Text = "compiler port concurrent change"
		if _, err := s.ApplyExperience(ctx, c); err != nil {
			t.Error(err)
		}
	}
	h := journalHost(t, wd, data, a)
	h.FireEventWith("user_message", map[string]string{"session": "s", "text": "compiler port"})
	h.FireEventWith("turn_finished", map[string]string{"session": "s", "text": "changed port", "outcome": "verified"})
	h.DrainEvents(5 * time.Second)
	rows, err := s.SearchManagedExperience(ctx, "", "memory", 0, 0)
	if err != nil || len(rows) != 1 || rows[0].Memory.Text != "compiler port concurrent change" {
		t.Fatal(rows, err)
	}
	if !strings.Contains(fmt.Sprint(readEngramStore(t, data)["engram_inbox_v1:"+wd]), "extracted") {
		t.Fatal("conflict lost checkpoint")
	}
}

func TestEngramUndoPreservesNewPackageResources(t *testing.T) {
	wd := t.TempDir()
	h := journalHost(t, wd, t.TempDir(), &journalAnalyzer{reply: `{"skill":{"name":"sample","description":"sample procedure","technique":"check workspace"}}`})
	h.FireEventWith("user_message", map[string]string{"session": "s", "text": "check workspace"})
	h.FireEventWith("turn_finished", map[string]string{"session": "s", "text": "workspace checked", "outcome": "verified"})
	h.DrainEvents(5 * time.Second)
	dir := filepath.Join(wd, ".magi", "skills", "learned", "sample")
	resource := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(resource, []byte("independent"), 0600); err != nil {
		t.Fatal(err)
	}
	h.FireEventWith("user_message", map[string]string{"session": "s", "text": "N"})
	h.DrainEvents(5 * time.Second)
	if b, err := os.ReadFile(resource); err != nil || string(b) != "independent" {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatal("generated skill still present")
	}
}
