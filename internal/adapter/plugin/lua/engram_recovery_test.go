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
	path := filepath.Join(wd, "SESSION_SUMMARY.md")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	a := &journalAnalyzer{reply: `{"lesson":{"task":"disk retry","approach":"recover","outcome":"success","lesson":"preserve the initial extraction"}}`}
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
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "initial extraction") || len(a.inputs) != 1 {
		t.Fatalf("calls %d err %v: %s", len(a.inputs), err, b)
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
