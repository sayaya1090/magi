package jsonl

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
)

func readerFixture(t testing.TB, n int) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(event.SessionCreatedData{Workdir: t.TempDir()})
	ev := []event.Event{{Type: event.TypeSessionCreated, Data: data}}
	body, _ := json.Marshal(strings.Repeat("x", 4096))
	for range n {
		ev = append(ev, event.Event{Type: event.TypePartAppended, Data: body})
	}
	if _, err := s.Append(context.Background(), "s_review", ev...); err != nil {
		t.Fatal(err)
	}
	return s, root
}

func TestReaderLockRefreshesTailAndReplacement(t *testing.T) {
	ctx := context.Background()
	a, root := readerFixture(t, 2)
	b, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	check := func(s *Store, user, value string) {
		t.Helper()
		unlock, err := s.LockReader(ctx, "s_review")
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		who, records, err := s.ReaderFacts("s_review")
		if err != nil || who != user || len(records) != 1 || string(records[0].Data) != value || records[0].Seq != 5 {
			t.Fatal(who, records, err)
		}
	}
	write := func(user, value string) {
		t.Helper()
		unlock, err := b.LockReader(ctx, "s_review")
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		_, err = b.Append(ctx, "s_review", event.Event{Type: event.TypePromptSubmitted, Actor: event.Actor{Kind: event.ActorUser, ID: user}}, event.Event{Type: event.TypeReaderRun, Data: json.RawMessage(value)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := a.ReaderFacts("s_review"); err != nil {
		t.Fatal(err)
	}
	write("a", "1")
	check(a, "a", "1")
	if err := b.Truncate(ctx, "s_review", 3); err != nil {
		t.Fatal(err)
	}
	write("b", "2")
	check(a, "b", "2")
	seq, err := a.Append(ctx, "s_review", event.Event{Type: event.TypeTurnFinished})
	if err != nil || seq[0] != 6 {
		t.Fatal(seq, err)
	}
	if _, _, err := b.ReaderFacts("s_review"); err != nil {
		t.Fatal(err)
	}
	unlock, err := b.LockReader(ctx, "s_review")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	seq, err = b.Append(ctx, "s_review", event.Event{Type: event.TypeTurnFinished})
	if err != nil || seq[0] != 7 {
		t.Fatal(seq, err)
	}
}

func BenchmarkReaderReview(b *testing.B) {
	ctx := context.Background()
	s, _ := readerFixture(b, 2500)
	for _, name := range []string{"warm", "readerLock", "readerFacts"} {
		b.Run(name, func(b *testing.B) {
			if _, _, err := s.ReaderFacts("s_review"); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				var release func()
				if name != "warm" {
					var err error
					release, err = s.LockReader(ctx, "s_review")
					if err != nil {
						b.Fatal(err)
					}
				}
				if name == "readerFacts" {
					if _, _, err := s.ReaderFacts("s_review"); err != nil {
						b.Fatal(err)
					}
				} else if rows, err := s.Read(ctx, "s_review", 0); err != nil || len(rows) != 2501 {
					b.Fatal(err)
				}
				if release != nil {
					release()
				}
			}
		})
	}
}
