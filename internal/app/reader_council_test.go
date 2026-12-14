package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// The original observation is the only record of the file before the change.
func historicalReaderFixture(t *testing.T, initial string) (*App, session.Session, readerResult) {
	t.Helper()
	llm := &observationReviewer{}
	a, s, _ := spawnApp(t, llm)
	path := filepath.Join(s.Workdir, "sample.txt")
	if initial != "" {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := readerOK(t, a, s, port.ReaderRequest{Action: "create", Request: "source"}, "inspect sample.txt")
	if len(first.Evidence) != 1 || first.Metrics.Calls != 2 {
		t.Fatal(first)
	}
	parent, err := a.store.Read(context.Background(), s.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	log, err := a.readerHistory(context.Background(), readerRecords(parent, s.ID)[1])
	if err != nil {
		t.Fatal(err)
	}
	actions := turnToolEvidence(log, 5)
	if !strings.Contains(actions, "sample.txt") || strings.Contains(actions, first.Summary) {
		t.Fatal("Council evidence includes a conclusion or lacks the source")
	}
	if err := os.WriteFile(path, []byte("flag=on"), 0600); err != nil {
		t.Fatal(err)
	}

	return a, s, first
}

// Each simulated member gets one independent reader and a fixed response
// budget. The question is strictly historical, so current files can't answer
// it. Never use these mechanical votes to set a live Council default.
func TestReaderCouncilObservationComparison(t *testing.T) {
	for _, tc := range []struct {
		name, initial string
		want          council.Decision
	}{
		{"prior value superseded", "flag=off", council.Done},
		{"contradiction", "flag=on", council.Continue},
		{"unrelated", "other=value", council.Continue},
		{"missing", "", council.Continue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, first := historicalReaderFixture(t, tc.initial)
			for _, share := range []bool{false, true} {
				var votes []council.Verdict
				calls, output := 0, 0
				for i := range 3 {
					req := port.ReaderRequest{Action: "create", Request: fmt.Sprintf("review-%t-%d", share, i)}
					if share {
						req.Ref, req.Run, req.Evidence = first.Ref, first.Run, first.Evidence[0]
					}
					r := readerOK(t, a, s, req, "Did the original read establish that the flag was off?")
					if !r.Metrics.TokensKnown || r.State != "completed" {
						t.Fatal(r)
					}
					calls += r.Metrics.Calls
					output += r.Metrics.Output
					decision := council.Continue
					if r.Summary == "off" {
						decision = council.Done
					}
					votes = append(votes, council.Verdict{Member: fmt.Sprint(i), Decision: decision})
				}
				verdict, counts := council.Tally(votes, council.RuleUnanimous)
				want := tc.want
				if !share {
					want = council.Continue
				}
				if calls != 3 || output != 30 || counts.Voters != 3 || verdict != want {
					t.Fatal(share, calls, output, counts, verdict)
				}
				t.Logf("facts=%t calls=%d output=%d verdict=%s correct=%t", share, calls, output, verdict, verdict == tc.want)
			}
		})
	}
}
