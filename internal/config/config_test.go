package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandEnv(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		env      map[string]string
		expected string
	}{
		{
			name:     "no variables",
			input:    "plain text",
			env:      nil,
			expected: "plain text",
		},
		{
			name:     "single variable",
			input:    "Bearer ${TOKEN}",
			env:      map[string]string{"TOKEN": "abc123"},
			expected: "Bearer abc123",
		},
		{
			name:     "multiple variables",
			input:    "${SCHEME}://${HOST}:${PORT}/mcp",
			env:      map[string]string{"SCHEME": "http", "HOST": "localhost", "PORT": "3000"},
			expected: "http://localhost:3000/mcp",
		},
		{
			name:     "undefined variable",
			input:    "Bearer ${UNDEFINED_VAR}",
			env:      nil,
			expected: "Bearer ${UNDEFINED_VAR}",
		},
		{
			name:     "mixed defined and undefined",
			input:    "${DEFINED} and ${UNDEFINED}",
			env:      map[string]string{"DEFINED": "value"},
			expected: "value and ${UNDEFINED}",
		},
		{
			name:     "empty value",
			input:    "Bearer ${EMPTY}",
			env:      map[string]string{"EMPTY": ""},
			expected: "Bearer ${EMPTY}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				os.Setenv(k, v)
				defer os.Unsetenv(k)
			}

			result := ExpandEnv(tt.input)
			if result != tt.expected {
				t.Errorf("ExpandEnv(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// Top-level keys (model/base_url/permission/experience_dir) parse from config.toml.
func TestLoadTopLevelKeys(t *testing.T) {
	dir := t.TempDir()
	toml := `model = "qwen3-coder:30b"
base_url = "http://localhost:11434/v1"
permission = "auto"
experience_dir = "/team/brain"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "qwen3-coder:30b" || c.BaseURL != "http://localhost:11434/v1" ||
		c.Permission != "auto" || c.ExperienceDir != "/team/brain" {
		t.Errorf("parsed config = %+v", c)
	}
	// A missing config dir is not an error (zero Config).
	if _, err := Load(t.TempDir()); err != nil {
		t.Errorf("missing config.toml should not error: %v", err)
	}
}

// TestLoadWithUnknownKeys guards O10: a mistyped key must be surfaced, not
// silently dropped. "profil" is the dangerous case — a typo of the guardrail
// posture leaves Profile empty (the unconfined fallback) with no signal.
func TestLoadWithUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	toml := `model = "real-model"
profil = "safe"
modle = "typo"

[theme.dark]
primary = "#fff"

[plugins.acme]
anything = "goes"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, unknown, err := LoadWithUnknown(dir)
	if err != nil {
		t.Fatalf("unknown keys must not be a hard error: %v", err)
	}
	if c.Model != "real-model" {
		t.Errorf("valid keys should still load: Model=%q", c.Model)
	}
	// The two typos must be reported...
	got := map[string]bool{}
	for _, k := range unknown {
		got[k] = true
	}
	for _, want := range []string{"profil", "modle"} {
		if !got[want] {
			t.Errorf("typo %q should be reported unknown; got %v", want, unknown)
		}
	}
	// ...but free-form map sections (theme colors, plugin settings) must NOT be
	// flagged — their arbitrary keys are legitimately consumed into maps.
	for _, k := range unknown {
		if strings.HasPrefix(k, "theme.") || strings.HasPrefix(k, "plugins.") {
			t.Errorf("free-form section key %q should not be flagged unknown", k)
		}
	}
	// A missing file reports no unknown keys and no error.
	if _, u, err := LoadWithUnknown(t.TempDir()); err != nil || u != nil {
		t.Errorf("missing config: unknown=%v err=%v", u, err)
	}
}

// A malformed config (duplicate top-level key → whole-file TOML parse failure)
// must be returned as an ERROR, not silently swallowed into an empty Config. The
// CLI relies on this to refuse startup rather than drop every setting silently.
func TestLoadWithUnknownParseErrorSurfaces(t *testing.T) {
	dir := t.TempDir()
	bad := "model = \"a\"\nmodel = \"b\"\n" // duplicate top-level key
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadWithUnknown(dir); err == nil {
		t.Fatal("expected a parse error for a duplicate top-level key, got nil")
	}
}

func TestLoadDisabledTools(t *testing.T) {
	dir := t.TempDir()
	content := `disabled_tools = ["todowrite", "WebSearch"]` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, unknown, err := LoadWithUnknown(dir)
	if err != nil {
		t.Fatalf("LoadWithUnknown: %v", err)
	}
	if len(unknown) != 0 {
		t.Errorf("disabled_tools reported as unknown: %v", unknown)
	}
	want := []string{"todowrite", "WebSearch"}
	if len(cfg.DisabledTools) != len(want) || cfg.DisabledTools[0] != want[0] || cfg.DisabledTools[1] != want[1] {
		t.Fatalf("DisabledTools = %v, want %v", cfg.DisabledTools, want)
	}
}
