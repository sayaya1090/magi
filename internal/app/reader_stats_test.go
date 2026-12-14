package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/model"
	"github.com/sayaya1090/magi/internal/port"
)

func TestReaderStatsProjection(t *testing.T) {
	a, s, _ := spawnApp(t, &readerEvidenceLLM{})
	s.Model.Model = "fixture"
	a.cfg.Models.Register(model.Info{ID: "fixture", InputCost: 1, OutputCost: 10})
	a.cfg.StoreDir = t.TempDir()
	a.cfg.ExportReaderStats = true
	if err := os.WriteFile(filepath.Join(s.Workdir, "sample.txt"), []byte("private-data"), 0600); err != nil {
		t.Fatal(err)
	}
	q := port.ReaderRequest{Action: "create", Request: "initial"}
	first := readerOK(t, a, s, q, "private-action")
	readerOK(t, a, s, q, "private-action")
	readerOK(t, a, s, port.ReaderRequest{Action: "resume", Request: "again", Ref: first.Ref}, "next action")
	readerOK(t, a, s, port.ReaderRequest{Action: "fork", Request: "split", Ref: first.Ref, Seq: first.Seq}, "different goal")
	readerOK(t, a, s, port.ReaderRequest{Action: "archive", Request: "end", Ref: first.Ref}, "")
	dir := filepath.Join(a.cfg.StoreDir, "reader-stats-v1")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 3 {
		t.Fatal(files, err)
	}
	var total, reused, evidence int
	var cost float64
	keys := map[string]int{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{first.Ref, first.Run, string(s.ID), "private-action", "private-data", "sample.txt", "unverified hypothesis", s.Workdir} {
			if strings.Contains(string(b), secret) {
				t.Fatal("raw data in observation", secret)
			}
		}
		var r readerStat
		if err := json.Unmarshal(b, &r); err != nil || r.Version != 1 || r.Tokens == nil || f.Name() != r.Run+".json" || r.At.IsZero() {
			t.Fatal(string(b), err)
		}
		if len(r.Evidence) > 0 && (len(r.Areas) != 1 || len(r.Areas[0]) != 24) {
			t.Fatal("missing area")
		}
		if r.EstimatedUSD == nil {
			t.Fatal("missing known estimate")
		}
		cost += *r.EstimatedUSD
		total += *r.Tokens
		keys[r.Key]++
		if r.Reused {
			reused++
			if r.Key != statKey(string(s.ID), first.Ref) {
				t.Fatal("fork counted as reuse")
			}
		}
		evidence += len(r.Evidence)
	}
	if cost < 0.00079999 || cost > 0.00080001 {
		t.Fatal(cost)
	}
	if total != 440 || reused != 1 || evidence != 1 || len(keys) != 2 {
		t.Fatal(total, reused, evidence, keys)
	}
}

func TestReaderStatsOptIn(t *testing.T) {
	a, _, _ := spawnApp(t, &readerEvidenceLLM{})
	a.cfg.StoreDir = t.TempDir()
	r := readerRecord{readerResult: readerResult{State: readerCompleted, Run: "one"}}
	a.publishReaderStat(r)
	a.cfg.ExportReaderStats = true
	r.State = readerRunning
	a.publishReaderStat(r)
	if files, err := os.ReadDir(a.cfg.StoreDir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	r.State = readerWaiting
	a.publishReaderStat(r)
	b, err := os.ReadFile(filepath.Join(a.cfg.StoreDir, "reader-stats-v1", statKey(r.Owner, r.Run)+".json"))
	if err != nil || strings.Contains(string(b), "tokens") || strings.Contains(string(b), "estimated_usd") {
		t.Fatal(string(b), err)
	}
}

func TestReaderStatsInterruptedAndAreas(t *testing.T) {
	a, _, _ := spawnApp(t, &readerEvidenceLLM{})
	a.cfg.StoreDir = t.TempDir()
	a.cfg.ExportReaderStats = true
	dir := t.TempDir()
	one := readerArea(dir, "read", json.RawMessage(`{"path":"src/a.go"}`))
	two := readerArea(dir, "list", json.RawMessage(`{"path":"docs"}`))
	if one == "" || two == "" || one == two || one != readerArea(dir, "grep", json.RawMessage(`{"pattern":"x in secret","path":"./src"}`)) || two != readerArea(dir, "glob", json.RawMessage(`{"path":"docs","pattern":"*.md"}`)) || readerArea(dir, "read", json.RawMessage(`{"path":"../secret"}`)) != "" {
		t.Fatal("unstable area")
	}
	for _, owner := range []string{"p1", "p2"} {
		cost := 0.002
		r := readerRecord{Owner: owner, Areas: []string{one, two}, EstimatedUSD: &cost, readerResult: readerResult{State: readerInterrupted, Run: "run"}}
		r.Metrics.TokensKnown = true
		r.Metrics.Input = 123
		a.publishReaderStat(r)
		b, err := os.ReadFile(filepath.Join(a.cfg.StoreDir, "reader-stats-v1", statKey(owner, r.Run)+".json"))
		var got readerStat
		if err != nil || json.Unmarshal(b, &got) != nil || !got.Interrupted || got.Tokens == nil || *got.Tokens != 123 || got.EstimatedUSD == nil || *got.EstimatedUSD != cost || len(got.Areas) != 2 || got.Areas[0] != one || got.Areas[1] != two {
			t.Fatal(err, string(b))
		}
	}
}
