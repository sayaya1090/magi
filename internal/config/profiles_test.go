package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLLMProfilesParse(t *testing.T) {
	dir := t.TempDir()
	toml := `
[llm.profiles.fast]
base_url = "https://fast.gw/v1"
api_key  = "${FAST_KEY}"
model    = "gpt-oss:20b"
[llm.profiles.fast.headers]
X-CLIENT-API-KEY = "abc"

`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := c.LLM.Profiles["fast"]
	if !ok {
		t.Fatal("expected [llm.profiles.fast]")
	}
	if p.BaseURL != "https://fast.gw/v1" || p.Model != "gpt-oss:20b" {
		t.Errorf("profile = %+v", p)
	}
	if p.APIKey != "${FAST_KEY}" {
		t.Errorf("api_key should be raw (expanded later), got %q", p.APIKey)
	}
	if p.Headers["X-CLIENT-API-KEY"] != "abc" {
		t.Errorf("profile headers = %v", p.Headers)
	}
	if p.CouncilReviewPrefill != nil {
		t.Errorf("omitted council_review_prefill should be nil, got %v", *p.CouncilReviewPrefill)
	}
}

func TestLLMProfileCouncilReviewPrefillParse(t *testing.T) {
	dir := t.TempDir()
	toml := `
[llm.profiles.disabled]
base_url = "https://disabled.gw/v1"
council_review_prefill = false

[llm.profiles.enabled]
base_url = "https://enabled.gw/v1"
council_review_prefill = true
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := c.LLM.Profiles["disabled"]; p.CouncilReviewPrefill == nil || *p.CouncilReviewPrefill {
		t.Fatalf("disabled profile = %+v", p)
	}
	if p := c.LLM.Profiles["enabled"]; p.CouncilReviewPrefill == nil || !*p.CouncilReviewPrefill {
		t.Fatalf("enabled profile = %+v", p)
	}
}
