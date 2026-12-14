package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/port"
)

func TestReaderSearchBeforePaging(t *testing.T) {
	latest := map[string]readerRecord{}
	add := func(ref, topic, summary string, state readerState) {
		latest[ref] = readerRecord{readerResult: readerResult{Ref: ref, Topic: topic, Summary: summary, Updated: time.Now(), State: state}}
	}
	add("older", "retry queue", strings.Repeat(" ", 300)+"storage/cache.go", "completed")
	for range 7 {
		add(newID(), "queue", "unrelated", "completed")
	}
	add("hidden", "cache.go queue", "", "archived")
	res, err := readerList(latest, port.ReaderRequest{Query: "CACHE.go queue"})
	var rows []readerResult
	if err != nil || json.Unmarshal([]byte(res.Text), &rows) != nil || len(rows) != 1 || rows[0].Ref != "older" {
		t.Fatal(err, res.Text)
	}
}

func TestReaderUncommittedChange(t *testing.T) {
	llm := &readerEvidenceLLM{}
	a, s, _ := spawnApp(t, llm)
	s.Workdir = gitRepo(t)
	path := filepath.Join(s.Workdir, "sample.txt")
	if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	gitDo(t, s.Workdir, "add", "sample.txt")
	gitDo(t, s.Workdir, "commit", "-m", "baseline")
	r := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "initial"}, "inspect")
	if len(r.Evidence) != 1 {
		t.Fatal(r)
	}
	check := func(file, env string) {
		t.Helper()
		res, err := readerCall(a, s, port.ReaderRequest{Action: "evidence", Ref: r.Ref, Run: r.Run, Evidence: r.Evidence[0]}, "")
		var v struct {
			File        string `json:"file_metadata"`
			Env         string `json:"runtime_environment"`
			Same        bool   `json:"same_revision"`
			Observation string
		}
		if err != nil || json.Unmarshal([]byte(res.Text), &v) != nil || !v.Same || v.File != file || v.Env != env || !strings.Contains(v.Observation, "before") {
			t.Fatal(err, res.Text)
		}
	}
	check("match", "match")
	if err := os.WriteFile(path, []byte("after"), 0600); err != nil {
		t.Fatal(err)
	}
	check("changed", "match")
	for _, action := range []string{"fork", "resume"} {
		readerOK(t, a, s, port.ReaderRequest{Action: action, Ref: r.Ref, Seq: r.Seq, Request: action}, "verify again")
		body, _ := json.Marshal(llm.requests[len(llm.requests)-1].Messages)
		if !strings.Contains(string(body), "1 prior file observations changed") {
			t.Fatal("missing drift warning", action)
		}
	}
	t.Setenv("LANG", "alternate-locale")
	check("changed", "changed")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("changed", "changed")
}
