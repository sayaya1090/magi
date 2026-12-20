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
	cfg.LLM.Profiles = map[string]config.LLMProfile{"local": {CouncilReviewPrefill: true}, "other": {}}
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
