package app

import (
	"context"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/port"
)

// Compare provider observations at the same boundary. A child already bills
// the global usage ledger, so never add that ledger to its RunMetrics.
func TestReaderCostBaseline(t *testing.T) {
	ctx := context.Background()
	llm := &usageLLM{text: "finding", in: 100, out: 10}
	a, s, _ := spawnApp(t, llm)
	prompt := "Inspect the same source"
	if err := a.appendPromptText(ctx, s.ID, event.Actor{Kind: event.ActorUser}, prompt); err != nil {
		t.Fatal(err)
	}
	m := &trialMetrics{started: time.Now()}
	tools := []string{"read", "glob", "grep", "list"}
	_, err := a.runLoop(context.WithValue(ctx, trialMetricsKey{}, m), s, AgentSpec{Name: "reader", Tools: tools}, 0, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	direct := m.snapshot()
	res, err := a.spawnChild(ctx, s, event.Actor{Kind: event.ActorAgent}, port.SpawnSpec{Prompt: prompt, Tools: tools, MaxSteps: 4}, nil)
	if err != nil || res.Err != "" {
		t.Fatal(err, res.Err)
	}
	for _, cost := range []port.RunMetrics{direct, res.Metrics} {
		if cost.Calls != 1 || !cost.TokensKnown || cost.Input != 100 || cost.Output != 10 || cost.CacheReported {
			t.Fatal(cost)
		}
	}
	if total := a.UsageTotal(); total.In != 200 || total.Out != 20 {
		t.Fatal(total)
	}
	m.start()
	m.finish(event.Usage{CacheReported: true, Cached: 4}, true)
	if m.snapshot().CacheReported {
		t.Fatal("mixed cache reporting counted as complete")
	}
	m.start()
	m.finish(event.Usage{}, false)
	if m.snapshot().TokensKnown {
		t.Fatal("missing request usage counted as zero")
	}
}
