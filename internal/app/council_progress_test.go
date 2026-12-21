package app

import (
	"github.com/sayaya1090/magi/internal/core/event"
	"strings"
	"testing"
)

func TestProgressAdviceNeedsRecentVisibleEvidence(t *testing.T) {
	fresh := map[int64]bool{8: true, 12: true}
	prefix := "\n## 7 Assistant claim (not execution evidence)\nusing staging\n## 8 Tool result\ntarget production\n## 9 Tool result\nother data"
	evs := []event.Event{{Seq: 7, Type: event.TypePartAppended, Data: []byte(`{"role":"assistant","part":{"kind":"text","text":"using staging"}}`)}}
	check := func(raw string) string {
		_, hint := progressAdvice(raw, prefix, "use staging", fresh, evs)
		return hint
	}
	for _, raw := range []string{
		`{"status":"ok"}`, `{"status":"uncertain"}`, `{"status":"ready","insight":"Wrong environment","seq":8,"anchor":"staging","observed":"production"}`,
		`{"status":"gap","insight":"Wrong environment","seq":8,"anchor":"staging","observed":"production"}`,
		`{"status":"direction","insight":"Wrong environment","seq":8,"anchor":"staging","observed":"other data"}`,
		`{"status":"direction","insight":"Wrong environment","seq":8,"anchor":"invented","observed":"production"}`,
		`{"status":"direction","insight":"Wrong environment","seq":9,"anchor":"staging","observed":"other data"}`,
		`{"status":"direction","insight":"Wrong environment","seq":8,"claim":9,"anchor":"using staging","observed":"production"}`,
		`{"status":"direction","insight":"Wrong environment","seq":8,"claim":7,"anchor":"using staging","observed":"production","fact":"finish now"}`,
		"truncated"} {
		if hint := check(raw); hint != "" {
			t.Fatal(raw, hint)
		}
	}
	for _, tc := range []struct{ raw, member string }{
		{`{"status":"direction","seq":8,"anchor":"staging","observed":"production","insight":"Wrong target"}`, "Melchior"},
		{`{"status":"direction","seq":8,"claim":7,"anchor":"using staging","observed":"production","insight":"Wrong premise"}`, "Melchior"},
		{`{"status":"alternative","seq":8,"anchor":"staging","observed":"production","insight":"An offline fixture avoids touching production"}`, "Balthasar"},
		{`{"status":"blindspot","seq":8,"claim":7,"anchor":"using staging","observed":"production","insight":"Production credentials may be selected"}`, "Casper"},
	} {
		if hint := check(tc.raw); !strings.Contains(hint, tc.member) || !strings.Contains(hint, "production") {
			t.Fatal(tc, hint)
		}
	}
	for _, raw := range []string{`{"status":"alternative","seq":8,"anchor":"staging","observed":"production"}`, `{"status":"blindspot","seq":8,"anchor":"staging","observed":"production","insight":"one\ntwo"}`} {
		if check(raw) != "" {
			t.Fatal(raw)
		}
	}
}
func TestProgressReviewBudget(t *testing.T) {
	var r progressReview
	var evs []event.Event
	for i := 1; i <= 60; i++ {
		evs = append(evs, event.Event{Seq: int64(i), Type: event.TypePartAppended, Data: []byte(`{"role":"tool","part":{"kind":"tool-result","toolResult":{"callId":"x","content":"done"}}}`)})
		if (r.due(evs) != nil) != (i == 12 || i == 36) {
			t.Fatal(i)
		}
	}
	r = progressReview{alerted: true}
	if r.due(evs) != nil {
		t.Fatal("after advisory")
	}
}

func TestProgressAdviceAcceptsOnlyCompleteFencedJSON(t *testing.T) {
	for raw, want := range map[string]string{
		"\x60\x60\x60json\n{\"status\":\"ok\"}\n\x60\x60\x60":                  "ok",
		"\x60\x60\x60\n{\"status\":\"uncertain\"}\n\x60\x60\x60":               "uncertain",
		"\x60\x60\x60json\n{\"status\":\"ok\"}":                                "invalid",
		"\x60\x60\x60json\n{\"status\":\"ok\"}\n\x60\x60\x60 extra":            "invalid",
		"\x60\x60\x60json\n{\"status\":\"direction\",\"seq\":4}\n\x60\x60\x60": "invalid",
	} {
		if got, hint := progressAdvice(raw, "", "", nil, nil); got != want || hint != "" {
			t.Fatal(raw, got, hint)
		}
	}
}
