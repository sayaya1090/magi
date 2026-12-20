package llm

import (
	"context"
	"github.com/sayaya1090/magi/internal/core/council"
	"github.com/sayaya1090/magi/internal/port"
	"strings"
	"testing"
)

func TestProgressReviewReusesPrefixWithoutPollution(t *testing.T) {
	p := &preparingProvider{}
	p.reply = func(int) string { return `{"status":"ok"}` }
	c := New(func(string) port.LLMProvider { return p }, "m")
	r := port.DeliberationRequest{Members: council.DefaultMembers(), Task: "goal", EvidencePrefix: "history A"}
	ctx := context.Background()
	if err := c.Prepare(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.Declared = true
	r.Report = "FINAL_REPORT_ONLY"
	r.Plan = "FINAL_PLAN_ONLY"
	if _, err := c.ReviewProgress(ctx, r); err != nil {
		t.Fatal(err)
	}
	if len(p.reqs) != 1 {
		t.Fatal(len(p.reqs))
	}
	q := p.reqs[0]
	if q.MaxOutputTokens != 128 || q.System != p.prepared[0].System || q.CachePrefix != r.EvidencePrefix || !strings.HasPrefix(q.Messages[0].Parts[0].Text, r.EvidencePrefix) {
		t.Fatal(q)
	}
	prompt := q.Messages[0].Parts[0].Text
	if strings.Contains(prompt, "FINAL_") || strings.Contains(prompt, "DECLARED") || !strings.Contains(prompt, "Melchior / direction:") || !strings.Contains(prompt, "Balthasar / alternative:") || !strings.Contains(prompt, "Casper / blindspot:") || !strings.Contains(prompt, "Never grade completeness") {
		t.Fatal(prompt)
	}
	r.EvidencePrefix += " B"
	if err := c.Prepare(ctx, r); err != nil {
		t.Fatal(err)
	}
	if p.prepared[1].Messages[0].Parts[0].Text != "history A B" {
		t.Fatal("review leaked")
	}
}

func TestRecentReviewStablePrefixAcrossDisjointEvidence(t *testing.T) {
	p := &preparingProvider{}
	p.reply = func(int) string { return `{"status":"ok"}` }
	c := New(func(string) port.LLMProvider { return p }, "m")
	r := port.DeliberationRequest{Members: council.DefaultMembers(), RecentOnly: true, Task: "current goal"}
	for _, body := range []string{"first observation", "second observation", "third observation"} {
		if len(p.reqs) == 2 {
			r.Task = "redirected goal"
		}
		r.EvidencePrefix = body
		if _, err := c.ReviewProgress(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		q := p.reqs[len(p.reqs)-1]
		text := q.Messages[0].Parts[0].Text
		if !strings.HasPrefix(text, q.CachePrefix) || !strings.Contains(q.CachePrefix, r.Task) || !strings.Contains(q.System, "Melchior") || strings.Contains(q.System, r.Task) || strings.Contains(q.System, body) || q.System != p.reqs[0].System || strings.Contains(q.CachePrefix, body) || strings.Count(text, body) != 1 {
			t.Fatal(q)
		}
	}
	if p.reqs[0].CachePrefix != p.reqs[1].CachePrefix || p.reqs[0].CachePrefix == p.reqs[2].CachePrefix || strings.Contains(p.reqs[1].Messages[0].Parts[0].Text, "first observation") {
		t.Fatal("unstable prefix or prior observation leaked")
	}
}
