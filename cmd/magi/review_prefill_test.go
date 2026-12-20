package main

import (
	"github.com/sayaya1090/magi/internal/config"
	"testing"
)

func TestReviewPrefillRoute(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	t.Setenv("MAGI_COUNCIL_PREFILL", "")
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")

	var cfg config.Config
	if !reviewPrefill(cfg, false) {
		t.Fatal("batched review should default on for default route")
	}
	if reviewPrefill(cfg, true) {
		t.Fatal("no-cache must disable batched review")
	}

	for _, v := range []string{"off", "0", "llama.cpp"} {
		t.Setenv("MAGI_COUNCIL_PREFILL", v)
		if reviewPrefill(cfg, false) {
			t.Fatalf("MAGI_COUNCIL_PREFILL=%s must disable batched review", v)
		}
	}
	t.Setenv("MAGI_COUNCIL_PREFILL", "auto")
	if !reviewPrefill(cfg, false) {
		t.Fatal("MAGI_COUNCIL_PREFILL=auto should keep batched review on")
	}

	for _, v := range []string{"0", "off", "false", "no", "1", "on", "true", "yes"} {
		t.Setenv("MAGI_COUNCIL_PROGRESS", v)
		if reviewPrefill(cfg, false) {
			t.Fatalf("MAGI_COUNCIL_PROGRESS=%s must disable batched review", v)
		}
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "batched")
	if !reviewPrefill(cfg, false) {
		t.Fatal("MAGI_COUNCIL_PROGRESS=batched must enable batched review")
	}

	cfg.LLM.Profiles = map[string]config.LLMProfile{
		"local":    {CouncilReviewPrefill: boolPtr(true)},
		"disabled": {CouncilReviewPrefill: boolPtr(false)},
		"implicit": {},
	}
	cfg.Council.Members = []config.CouncilMember{{Provider: "implicit"}}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")
	if !reviewPrefill(cfg, false) {
		t.Fatal("named profile without council_review_prefill should default on")
	}
	cfg.Council.Members = []config.CouncilMember{{Provider: "disabled"}}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "batched")
	if reviewPrefill(cfg, false) {
		t.Fatal("explicit council_review_prefill=false must disable batched review")
	}
	cfg.Council.Members = []config.CouncilMember{{Provider: "local"}}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")
	if !reviewPrefill(cfg, false) {
		t.Fatal("lost explicit council_review_prefill=true")
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "1")
	if reviewPrefill(cfg, false) {
		t.Fatal("MAGI_COUNCIL_PROGRESS=1 must yield to count-based review on named profile")
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "0")
	if reviewPrefill(cfg, false) {
		t.Fatal("MAGI_COUNCIL_PROGRESS=0 must disable batched review on named profile")
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")
	cfg.Council.Members = append(cfg.Council.Members, config.CouncilMember{Provider: "implicit"})
	if reviewPrefill(cfg, false) {
		t.Fatal("mixed panel must disable batched review")
	}
}
