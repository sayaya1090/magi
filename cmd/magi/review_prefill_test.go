package main

import (
	"github.com/sayaya1090/magi/internal/config"
	"testing"
)

func TestReviewPrefillRoute(t *testing.T) {
	t.Setenv("MAGI_COUNCIL_PREFILL", "auto")
	t.Setenv("MAGI_COUNCIL_PROGRESS", "batched")
	var cfg config.Config
	if !reviewPrefill(cfg, false) || reviewPrefill(cfg, true) {
		t.Fatal("default route or no-cache")
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "hybrid")
	if !reviewPrefill(cfg, false) || reviewPrefill(cfg, true) {
		t.Fatal("hybrid default or no-cache")
	}
	for _, mode := range []string{"off", "0", "1", "unknown"} {
		t.Setenv("MAGI_COUNCIL_PROGRESS", mode)
		if reviewPrefill(cfg, false) {
			t.Fatalf("unexpected background review with mode %q", mode)
		}
	}
	t.Setenv("MAGI_COUNCIL_PROGRESS", "")
	if !reviewPrefill(cfg, false) {
		t.Fatal("hybrid should be the default")
	}
	t.Setenv("MAGI_COUNCIL_PREFILL", "off")
	if reviewPrefill(cfg, false) {
		t.Fatal("ignored prefill opt-out")
	}
	t.Setenv("MAGI_COUNCIL_PREFILL", "auto")
	disabled := false
	cfg.LLM.Profiles = map[string]config.LLMProfile{"local": {}, "other": {CouncilReviewPrefill: &disabled}}
	cfg.Council.Members = []config.CouncilMember{{Provider: "other"}}
	if reviewPrefill(cfg, false) {
		t.Fatal("leaked default")
	}
	cfg.Council.Members[0].Provider = "local"
	if !reviewPrefill(cfg, false) {
		t.Fatal("lost profile setting")
	}
	cfg.Council.Members = append(cfg.Council.Members, config.CouncilMember{Provider: "other"})
	if reviewPrefill(cfg, false) {
		t.Fatal("mixed panel")
	}
}
