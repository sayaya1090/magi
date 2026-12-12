package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/port"
)

func TestSkillSearchAndDirectLoad(t *testing.T) {
	skills := []port.Skill{
		{Name: "alpha", Description: "first skill", Body: "alpha body"},
		{Name: "hidden_perf", Description: "latency audit", Body: "full perf guide"},
	}
	env := port.ToolEnv{
		LoadSkill: func(name string) (string, bool) {
			for _, s := range skills {
				if s.Name == name {
					return s.Body, true
				}
			}
			return "", false
		},
		SearchSkills: func(q string) []port.Skill {
			var out []port.Skill
			for _, s := range skills {
				if q == "*" || strings.Contains(s.Name+" "+s.Description, q) {
					out = append(out, s)
				}
			}
			return out
		},
	}

	// Search finds omitted skill
	res, err := Skill{}.Execute(context.Background(), json.RawMessage(`{"query":"latency"}`), env)
	if err != nil || res.IsError {
		t.Fatalf("search failed: %+v %v", res, err)
	}
	var out string
	_ = json.Unmarshal(res.Content, &out)
	if !strings.Contains(out, "hidden_perf") {
		t.Fatalf("expected hidden_perf in search results, got %q", out)
	}

	// Direct load reaches omitted skill
	res, err = Skill{}.Execute(context.Background(), json.RawMessage(`{"name":"hidden_perf"}`), env)
	if err != nil || res.IsError {
		t.Fatalf("load failed: %+v %v", res, err)
	}
	_ = json.Unmarshal(res.Content, &out)
	if out != "full perf guide" {
		t.Fatalf("got %q", out)
	}

	// Unknown skill gives closest hint
	res, err = Skill{}.Execute(context.Background(), json.RawMessage(`{"name":"latency"}`), env)
	if err != nil || !res.IsError {
		t.Fatalf("expected error on unknown skill: %+v %v", res, err)
	}
	_ = json.Unmarshal(res.Content, &out)
	if !strings.Contains(out, "closest: hidden_perf") {
		t.Fatalf("expected closest hint, got %q", out)
	}
}

func TestLoadToolDelegatesToEnv(t *testing.T) {
	var gotNames []string
	var gotQuery string
	env := port.ToolEnv{
		LoadTools: func(names []string, query string) (string, error) {
			gotNames, gotQuery = names, query
			return "loaded ok", nil
		},
	}
	res, err := LoadTool{}.Execute(context.Background(), json.RawMessage(`{"names":["schedule","remember"]}`), env)
	if err != nil || res.IsError {
		t.Fatalf("unexpected failure: %+v %v", res, err)
	}
	if len(gotNames) != 2 || gotNames[0] != "schedule" || gotNames[1] != "remember" || gotQuery != "" {
		t.Fatalf("unexpected args: %v %q", gotNames, gotQuery)
	}
}
