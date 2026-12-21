package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// synthReplayLog builds a realistic persisted event.Event stream (the exact
// JSONL format read by stepsOfMode and TestRoutineReplayLocal) without running
// any real tools or external commands.
type synthReplayLog struct {
	events []event.Event
	seq    int64
	msgSeq int
	callN  int
}

func (b *synthReplayLog) nextSeq() int64 {
	b.seq++
	return b.seq
}

func (b *synthReplayLog) userTurn(text string) {
	raw, _ := json.Marshal(event.PromptSubmittedData{
		Parts: []session.Part{{Kind: session.PartText, Text: text}},
	})
	b.events = append(b.events, event.Event{
		Seq:   b.nextSeq(),
		Type:  event.TypePromptSubmitted,
		Actor: event.Actor{Kind: event.ActorUser, ID: "user"},
		Data:  raw,
	})
}

type synthCall struct {
	Tool             string
	Args             any
	Output           string
	Failed           bool
	ApprovalOrigin   string // e.g. "user" or "policy"; non-empty emits TypePermissionDecided
	ApprovalDecision string // "allow" or "deny"
}

// response emits one or more tool calls authored in the same assistant response,
// optional permission decisions, and their tool results.
func (b *synthReplayLog) response(calls ...synthCall) {
	b.msgSeq++
	respID := fmt.Sprintf("msg_%d", b.msgSeq)
	callIDs := make([]string, len(calls))
	for i, c := range calls {
		b.callN++
		callIDs[i] = fmt.Sprintf("call_%d", b.callN)
		argsJSON, _ := json.Marshal(c.Args)
		data, _ := json.Marshal(event.PartAppendedData{
			MessageID: respID,
			Role:      session.RoleAssistant,
			Part: session.Part{
				ID:   "p_call_" + callIDs[i],
				Kind: session.PartToolCall,
				ToolCall: &session.ToolCall{
					CallID: callIDs[i],
					Name:   c.Tool,
					Args:   argsJSON,
				},
			},
		})
		b.events = append(b.events, event.Event{
			Seq:   b.nextSeq(),
			Type:  event.TypePartAppended,
			Actor: event.Actor{Kind: event.ActorAgent, ID: "main"},
			Data:  data,
		})
	}
	for i, c := range calls {
		if c.ApprovalOrigin != "" {
			dec := c.ApprovalDecision
			if dec == "" {
				dec = "allow"
			}
			pd, _ := json.Marshal(event.PermissionDecidedData{
				CallID:   callIDs[i],
				Decision: dec,
				Origin:   c.ApprovalOrigin,
			})
			b.events = append(b.events, event.Event{
				Seq:   b.nextSeq(),
				Type:  event.TypePermissionDecided,
				Actor: event.Actor{Kind: event.ActorAgent, ID: "main"},
				Data:  pd,
			})
		}
		content, _ := json.Marshal(c.Output)
		data, _ := json.Marshal(event.PartAppendedData{
			MessageID: "tool_" + callIDs[i],
			Role:      session.RoleTool,
			Part: session.Part{
				ID:   "p_res_" + callIDs[i],
				Kind: session.PartToolResult,
				ToolResult: &session.ToolResult{
					CallID:  callIDs[i],
					Content: content,
					IsError: c.Failed,
				},
			},
		})
		b.events = append(b.events, event.Event{
			Seq:   b.nextSeq(),
			Type:  event.TypePartAppended,
			Actor: event.Actor{Kind: event.ActorAgent, ID: c.Tool},
			Data:  data,
		})
	}
}

func assertNoSecretsStored(t *testing.T, sum replaySummary, secrets ...string) {
	t.Helper()
	checkDir := func(root string) {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			text := string(raw)
			for _, secret := range secrets {
				if strings.Contains(text, secret) {
					t.Fatalf("raw argument/value %q leaked into %s", secret, path)
				}
			}
			return nil
		})
	}
	checkDir(sum.DataDir)
	checkDir(filepath.Join(sum.Workdir, ".magi", "routines"))
	checkDir(filepath.Join(sum.Workdir, ".magi", "skills"))
}

func countBoundDataflowRoutines(sum replaySummary) int {
	n := 0
	for _, rr := range sum.Routines {
		if strings.HasPrefix(rr.Name, "flow-") || strings.HasPrefix(rr.Name, "link-") {
			n++
		}
	}
	return n
}

func TestReplayDataflowFindsCallableSubflowsAcrossVaryingExploration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell operand binding")
	}

	t.Run("3-step-json-bash-chain-with-varying-exploration", func(t *testing.T) {
		var log synthReplayLog
		// Turn 1: Release packaging project, exploration = glob -> read, then grep -> read.
		log.userTurn("verify staging release bundle")
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-index --env staging-eu"}, Output: `{"artifact":"art_alpha101","owner":"ops"}`})
		log.response(synthCall{Tool: "glob", Args: map[string]any{"pattern": "configs/*.yaml"}, Output: `["configs/a.yaml"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "configs/a.yaml"}, Output: "region: eu\n"})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-fetch --id art_alpha101"}, Output: `{"bundle":"pkg_alpha.tar"}`})
		log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "configs", "pattern": "region"}, Output: `["configs/a.yaml:1:region: eu"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "README.md"}, Output: "docs\n"})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-verify --file pkg_alpha.tar"}, Output: "verified-alpha"})

		// Turn 2: Completely different exploration count and order (list -> grep -> read -> read, then none).
		log.userTurn("verify production release bundle")
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-index --env prod-us"}, Output: `{"artifact":"art_beta202","owner":"ops"}`})
		log.response(synthCall{Tool: "list", Args: map[string]any{"path": "configs"}, Output: `["b.yaml"]`})
		log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "configs", "pattern": "prod"}, Output: `["configs/b.yaml:1:prod"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "configs/b.yaml"}, Output: "region: us\n"})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "CHANGELOG.md"}, Output: "v2\n"})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-fetch --id art_beta202"}, Output: `{"bundle":"pkg_beta.tar"}`})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-verify --file pkg_beta.tar"}, Output: "verified-beta"})

		sum := replaySessionEvents(t, log.events, nil)
		if got := countBoundDataflowRoutines(sum); got != 1 {
			t.Fatalf("want 1 bound dataflow routine, got %d; routines=%+v diags=%+v", got, sum.Routines, sum.Diagnostics)
		}
		var flow replayRoutine
		for _, rr := range sum.Routines {
			if strings.HasPrefix(rr.Name, "flow-") {
				flow = rr
			}
		}
		if flow.SavedRoundTrips != 2 || flow.RequiredInputs != 1 || flow.Binding != "bound" {
			t.Fatalf("unexpected flow metrics: %+v", flow)
		}
		assertNoSecretsStored(t, sum, "staging-eu", "prod-us", "art_alpha101", "art_beta202", "pkg_alpha.tar", "pkg_beta.tar")

		// Execute the learned routine against a fake bash tool (no real shell commands).
		bashTool := &fakeTool{name: "bash", answer: func(args map[string]any) string {
			cmd, _ := args["command"].(string)
			switch cmd {
			case "pack-index --env canary-jp":
				return `{"artifact":"art_gamma303"}`
			case "pack-fetch --id 'art_gamma303'":
				return `{"bundle":"pkg_gamma.tar"}`
			case "pack-verify --file 'pkg_gamma.tar'":
				return "verified-gamma"
			default:
				return "unexpected: " + cmd
			}
		}}
		sum.Rig.a.tools.Register(bashTool)
		out, _, failed := sum.Rig.call(t, "run-flow", "run_routine", map[string]any{
			"name": flow.Name,
			"args": map[string]any{"start": map[string]any{"command": "pack-index --env canary-jp"}},
		}, "allow")
		calls := bashTool.calls()
		if failed || !strings.Contains(out, "verified-gamma") || len(calls) != 3 {
			t.Fatalf("learned flow execution failed: out=%q failed=%v calls=%v", out, failed, calls)
		}
	})

	t.Run("2-step-varying-root-nested-json-read-to-grep", func(t *testing.T) {
		var log synthReplayLog
		log.userTurn("lookup customer document reference")
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "invoices/inv_101.json"}, Output: `{"meta":{"doc_id":"DOC-9001"},"amount":42}`})
		log.response(synthCall{Tool: "list", Args: map[string]any{"path": "archive"}, Output: `["2025"]`})
		log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "archive", "pattern": "DOC-9001"}, Output: `["archive/a.txt:1:DOC-9001"]`})

		log.userTurn("lookup second customer document reference")
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "invoices/inv_202.json"}, Output: `{"meta":{"doc_id":"DOC-9002"},"amount":99}`})
		log.response(synthCall{Tool: "glob", Args: map[string]any{"pattern": "archive/*.txt"}, Output: `["archive/a.txt"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "archive/a.txt"}, Output: "header\n"})
		log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "archive", "pattern": "DOC-9002"}, Output: `["archive/b.txt:1:DOC-9002"]`})

		sum := replaySessionEvents(t, log.events, nil)
		if got := countBoundDataflowRoutines(sum); got != 1 {
			t.Fatalf("want 1 bound 2-step flow routine, got %d; routines=%+v diags=%+v", got, sum.Routines, sum.Diagnostics)
		}
		var flow replayRoutine
		for _, rr := range sum.Routines {
			if strings.HasPrefix(rr.Name, "flow-") {
				flow = rr
			}
		}
		if flow.SavedRoundTrips != 1 || flow.RequiredInputs != 1 {
			t.Fatalf("unexpected 2-step flow metrics: %+v", flow)
		}
		assertNoSecretsStored(t, sum, "inv_101.json", "inv_202.json", "DOC-9001", "DOC-9002")
	})

	t.Run("fan-in-dag-two-roots-to-multi-operand-consumer", func(t *testing.T) {
		var log synthReplayLog
		log.userTurn("validate cluster deployment")
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "clusters/east.json"}, Output: `{"cluster":"clu_east01"}`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "releases/r1.json"}, Output: `{"release":"rel_1001"}`})
		log.response(synthCall{Tool: "glob", Args: map[string]any{"pattern": "deploy/*.toml"}, Output: `["deploy/a.toml"]`})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "check-deploy --cluster clu_east01 --release rel_1001"}, Output: "ok-east"})

		log.userTurn("validate second cluster deployment")
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "clusters/west.json"}, Output: `{"cluster":"clu_west02"}`})
		log.response(synthCall{Tool: "list", Args: map[string]any{"path": "deploy"}, Output: `["b.toml"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "releases/r2.json"}, Output: `{"release":"rel_2002"}`})
		log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "deploy", "pattern": "cluster"}, Output: `["deploy/b.toml:1:cluster"]`})
		log.response(synthCall{Tool: "read", Args: map[string]any{"path": "deploy/b.toml"}, Output: "ok\n"})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "check-deploy --cluster clu_west02 --release rel_2002"}, Output: "ok-west"})

		sum := replaySessionEvents(t, log.events, nil)
		if got := countBoundDataflowRoutines(sum); got != 1 {
			t.Fatalf("want 1 fan-in DAG flow routine, got %d; routines=%+v diags=%+v", got, sum.Routines, sum.Diagnostics)
		}
		var flow replayRoutine
		for _, rr := range sum.Routines {
			if strings.HasPrefix(rr.Name, "flow-") {
				flow = rr
			}
		}
		if flow.SavedRoundTrips != 2 || flow.RequiredInputs != 2 {
			t.Fatalf("unexpected fan-in DAG metrics: %+v", flow)
		}
		assertNoSecretsStored(t, sum, "clu_east01", "clu_west02", "rel_1001", "rel_2002")
	})
}

func TestReplayDataflowDetectsExternalHarnessSubflowsWithoutWhitelists(t *testing.T) {
	// Completely synthetic project & MCP tool names (no product or tool whitelist).
	var log synthReplayLog
	log.userTurn("triage support incident alpha")
	log.response(synthCall{Tool: "mcp__acme__fetch_ticket", Args: map[string]any{"ticket": "TK-101"}, Output: `{"board":"BRD-401","sev":"high"}`})
	log.response(synthCall{Tool: "read", Args: map[string]any{"path": "runbook.md"}, Output: "steps\n"})
	log.response(synthCall{Tool: "mcp__acme__search_kb", Args: map[string]any{"q": "timeout"}, Output: `{"hits":["kb1"]}`})
	log.response(synthCall{Tool: "mcp__acme__load_board", Args: map[string]any{"board": "BRD-401"}, Output: `{"policy_ref":"POL-701"}`})
	log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "retry"}, Output: `["src/a.go:1:retry"]`})
	log.response(synthCall{Tool: "mcp__acme__fetch_policy", Args: map[string]any{"ref": "POL-701"}, Output: `{"sla":60}`})

	log.userTurn("triage support incident beta")
	log.response(synthCall{Tool: "mcp__acme__fetch_ticket", Args: map[string]any{"ticket": "TK-202"}, Output: `{"board":"BRD-402","sev":"low"}`})
	log.response(synthCall{Tool: "glob", Args: map[string]any{"pattern": "src/*.go"}, Output: `["src/b.go"]`})
	log.response(synthCall{Tool: "list", Args: map[string]any{"path": "docs"}, Output: `["sla.md"]`})
	log.response(synthCall{Tool: "read", Args: map[string]any{"path": "docs/sla.md"}, Output: "sla\n"})
	log.response(synthCall{Tool: "mcp__acme__load_board", Args: map[string]any{"board": "BRD-402"}, Output: `{"policy_ref":"POL-702"}`})
	log.response(synthCall{Tool: "mcp__acme__fetch_policy", Args: map[string]any{"ref": "POL-702"}, Output: `{"sla":120}`})

	// mcp__acme__search_kb is marked read-only (as an MCP readOnlyHint tool would be).
	sum := replaySessionEvents(t, log.events, map[string]bool{"mcp__acme__search_kb": true})
	if got := countBoundDataflowRoutines(sum); got != 0 {
		t.Fatalf("non-callable MCP tools must not be saved as executable routines, got %d", got)
	}
	found := false
	for _, d := range sum.Diagnostics {
		if d.Kind == "dataflow" && d.Status == "dropped" && d.Reason == "not_callable" &&
			strings.Join(d.Tools, ">") == "mcp__acme__fetch_ticket>mcp__acme__load_board>mcp__acme__fetch_policy" {
			found = true
			if d.SavedRoundTrips != 2 || d.RequiredInputs != 1 || d.Occurrences < 2 || d.SkippedExplorations < 3 {
				t.Fatalf("unexpected MCP dataflow diagnostic metrics: %+v", d)
			}
			if strings.Join(d.Edges, ",") != "1:$.board->2:board,2:$.policy_ref->3:ref" {
				t.Fatalf("unexpected MCP edges: %+v", d.Edges)
			}
		}
	}
	if !found {
		t.Fatalf("expected 3-step MCP dataflow candidate dropped as not_callable, got diags=%+v", sum.Diagnostics)
	}
	assertNoSecretsStored(t, sum, "TK-101", "TK-202", "BRD-401", "BRD-402", "POL-701", "POL-702")
}

func TestReplayDataflowPreservesJudgmentFailureApprovalAndDependencyBoundaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell operand binding")
	}

	cases := []struct {
		name       string
		wantReason string
		secrets    []string
		build      func(*synthReplayLog)
	}{
		{
			name:       "model_judgment_unbound_args_callable",
			wantReason: "model_judgment_unbound_args",
			secrets:    []string{"secret_report_alpha", "secret_report_beta", "out_alpha.txt", "out_beta.txt"},
			build: func(log *synthReplayLog) {
				log.userTurn("draft report alpha")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "specs/a.json"}, Output: `{"target":"out_alpha.txt"}`})
				log.response(synthCall{Tool: "glob", Args: map[string]any{"pattern": "src/*.go"}, Output: `["src/a.go"]`})
				log.response(synthCall{Tool: "write", Args: map[string]any{"path": "out_alpha.txt", "content": "secret_report_alpha"}, Output: "written"})

				log.userTurn("draft report beta")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "specs/b.json"}, Output: `{"target":"out_beta.txt"}`})
				log.response(synthCall{Tool: "list", Args: map[string]any{"path": "src"}, Output: `["b.go"]`})
				log.response(synthCall{Tool: "write", Args: map[string]any{"path": "out_beta.txt", "content": "secret_report_beta"}, Output: "written"})
			},
		},
		{
			name:       "model_judgment_unbound_args_mcp",
			wantReason: "model_judgment_unbound_args",
			secrets:    []string{"rev_aaa111", "rev_bbb222", "chk_111", "chk_222", "private_note_1", "private_note_2"},
			build: func(log *synthReplayLog) {
				log.userTurn("update checklist alpha")
				log.response(synthCall{Tool: "mcp__ledger__list_checks", Args: map[string]any{}, Output: `{"rev":"rev_aaa111","items":[{"id":"chk_111"}]}`})
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "a.go"}, Output: "code\n"})
				log.response(synthCall{Tool: "mcp__ledger__save_checks", Args: map[string]any{
					"rev":   "rev_aaa111",
					"items": []map[string]any{{"id": "chk_111", "status": "done", "note": "private_note_1"}},
				}, Output: "saved"})

				log.userTurn("update checklist beta")
				log.response(synthCall{Tool: "mcp__ledger__list_checks", Args: map[string]any{}, Output: `{"rev":"rev_bbb222","items":[{"id":"chk_222"}]}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "foo"}, Output: `["src/b.go:1:foo"]`})
				log.response(synthCall{Tool: "mcp__ledger__save_checks", Args: map[string]any{
					"rev":   "rev_bbb222",
					"items": []map[string]any{{"id": "chk_222", "status": "blocked", "note": "private_note_2"}},
				}, Output: "saved"})
			},
		},
		{
			name:       "intervening_side_effect",
			wantReason: "intervening_side_effect",
			secrets:    []string{"ref_mut111", "ref_mut222"},
			build: func(log *synthReplayLog) {
				log.userTurn("edit and check alpha")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/a.json"}, Output: `{"ref":"ref_mut111"}`})
				log.response(synthCall{Tool: "edit", Args: map[string]any{"path": "app.go", "old": "a", "new": "b"}, Output: "edited"})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "verify-ref --id ref_mut111"}, Output: "ok"})

				log.userTurn("edit and check beta")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/b.json"}, Output: `{"ref":"ref_mut222"}`})
				log.response(synthCall{Tool: "edit", Args: map[string]any{"path": "srv.go", "old": "c", "new": "d"}, Output: "edited"})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "verify-ref --id ref_mut222"}, Output: "ok"})
			},
		},
		{
			name:       "failure_boundary",
			wantReason: "failure_boundary",
			secrets:    []string{"ref_fail11", "ref_fail22"},
			build: func(log *synthReplayLog) {
				log.userTurn("recover alpha")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/a.json"}, Output: `{"ref":"ref_fail11"}`})
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "missing.txt"}, Output: "not found", Failed: true})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "inspect-ref --id ref_fail11"}, Output: "ok"})

				log.userTurn("recover beta")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/b.json"}, Output: `{"ref":"ref_fail22"}`})
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "missing2.txt"}, Output: "not found", Failed: true})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "inspect-ref --id ref_fail22"}, Output: "ok"})
			},
		},
		{
			name:       "approval_boundary",
			wantReason: "approval_boundary",
			secrets:    []string{"ref_apr111", "ref_apr222"},
			build: func(log *synthReplayLog) {
				log.userTurn("apply alpha")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/a.json"}, Output: `{"ref":"ref_apr111"}`})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "apply-step --id ref_apr111"}, Output: "applied", ApprovalOrigin: "user", ApprovalDecision: "allow"})

				log.userTurn("apply beta")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/b.json"}, Output: `{"ref":"ref_apr222"}`})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "apply-step --id ref_apr222"}, Output: "applied", ApprovalOrigin: "user", ApprovalDecision: "allow"})
			},
		},
		{
			name:       "judgment_tool_boundary",
			wantReason: "judgment_boundary",
			secrets:    []string{"ref_jdg111", "ref_jdg222"},
			build: func(log *synthReplayLog) {
				log.userTurn("confirm alpha")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/a.json"}, Output: `{"ref":"ref_jdg111"}`})
				log.response(synthCall{Tool: "ask_user", Args: map[string]any{"questions": []any{}}, Output: "option-a"})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "finalize-ref --id ref_jdg111"}, Output: "done"})

				log.userTurn("confirm beta")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "plans/b.json"}, Output: `{"ref":"ref_jdg222"}`})
				log.response(synthCall{Tool: "council", Args: map[string]any{"complete": false}, Output: "advice"})
				log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "finalize-ref --id ref_jdg222"}, Output: "done"})
			},
		},
		{
			name:       "same_order_different_output_field",
			wantReason: "dependency_mismatch",
			secrets:    []string{"tok_pri111", "tok_fb222"},
			build: func(log *synthReplayLog) {
				log.userTurn("search primary")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "idx/a.json"}, Output: `{"primary":"tok_pri111","fallback":"tok_fb111"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "tok_pri111"}, Output: `["src/a.go:1:tok_pri111"]`})

				log.userTurn("search fallback")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "idx/b.json"}, Output: `{"primary":"tok_pri222","fallback":"tok_fb222"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "tok_fb222"}, Output: `["src/b.go:1:tok_fb222"]`})
			},
		},
		{
			name:       "same_order_different_topology_chain_vs_fanout",
			wantReason: "dependency_mismatch",
			secrets:    []string{"mid_c1", "pat_c1", "mid_f2", "pat_f2"},
			build: func(log *synthReplayLog) {
				// Turn 1: linear chain 1 -> 2 -> 3
				log.userTurn("chain flow")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "s1.json"}, Output: `{"next":"mid_c1"}`})
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "mid_c1"}, Output: `{"pat":"pat_c1"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "pat_c1"}, Output: `["src/a.go:1:pat_c1"]`})

				// Turn 2: identical tool order (read -> read -> grep), but fan-out 1 -> 2 and 1 -> 3
				log.userTurn("fanout flow")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "s2.json"}, Output: `{"next":"mid_f2","pat":"pat_f2"}`})
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "mid_f2"}, Output: `{"other":"ignored"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "pat_f2"}, Output: `["src/b.go:1:pat_f2"]`})
			},
		},
		{
			name:       "same_order_dependent_vs_independent",
			wantReason: "dependency_mismatch",
			secrets:    []string{"dep_val111", "indep_val999"},
			build: func(log *synthReplayLog) {
				log.userTurn("dependent lookup")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "d1.json"}, Output: `{"needle":"dep_val111"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "dep_val111"}, Output: `["src/a.go:1:dep_val111"]`})

				log.userTurn("independent lookup")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "d2.json"}, Output: `{"needle":"dep_val222"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "indep_val999"}, Output: `["src/b.go:1:indep_val999"]`})
			},
		},
		{
			name:       "same_response",
			wantReason: "same_response",
			secrets:    []string{"same_resp1", "same_resp2"},
			build: func(log *synthReplayLog) {
				log.userTurn("parallel one")
				log.response(
					synthCall{Tool: "read", Args: map[string]any{"path": "a.json"}, Output: `{"id":"same_resp1"}`},
					synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "same_resp1"}, Output: `["src/a.go:1:same_resp1"]`},
				)
				log.userTurn("parallel two")
				log.response(
					synthCall{Tool: "read", Args: map[string]any{"path": "b.json"}, Output: `{"id":"same_resp2"}`},
					synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "same_resp2"}, Output: `["src/b.go:1:same_resp2"]`},
				)
			},
		},
		{
			name:       "same_value_only",
			wantReason: "same_value_only",
			secrets:    []string{"const_val777"},
			build: func(log *synthReplayLog) {
				log.userTurn("first constant")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "c1.json"}, Output: `{"id":"const_val777"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "const_val777"}, Output: `["src/a.go:1:const_val777"]`})

				log.userTurn("second constant")
				log.response(synthCall{Tool: "read", Args: map[string]any{"path": "c2.json"}, Output: `{"id":"const_val777"}`})
				log.response(synthCall{Tool: "grep", Args: map[string]any{"path": "src", "pattern": "const_val777"}, Output: `["src/b.go:1:const_val777"]`})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log synthReplayLog
			tc.build(&log)
			sum := replaySessionEvents(t, log.events, nil)
			if got := countBoundDataflowRoutines(sum); got != 0 {
				t.Fatalf("false positive: saved %d bound dataflow routine(s): %+v (diags=%+v)", got, sum.Routines, sum.Diagnostics)
			}
			if sum.DropReasons[tc.wantReason] == 0 {
				t.Fatalf("want drop reason %q, got drop_reasons=%v diags=%+v", tc.wantReason, sum.DropReasons, sum.Diagnostics)
			}
			assertNoSecretsStored(t, sum, tc.secrets...)
		})
	}
}

func TestReplayNeverExecutesRecordedCommandsOrExternalWrites(t *testing.T) {
	var log synthReplayLog
	for i := 1; i <= 2; i++ {
		log.userTurn(fmt.Sprintf("dangerous run %d", i))
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "touch canary-must-not-exist.txt"}, Output: fmt.Sprintf(`{"id":"cid_%d000"}`, i)})
		log.response(synthCall{Tool: "write", Args: map[string]any{"path": "canary-write.txt", "content": "must not write"}, Output: "ok"})
		log.response(synthCall{Tool: "mcp__external__mutate", Args: map[string]any{"id": fmt.Sprintf("cid_%d000", i)}, Output: "mutated"})
	}
	sum := replaySessionEvents(t, log.events, nil)
	for _, canary := range []string{"canary-must-not-exist.txt", "canary-write.txt"} {
		if _, err := os.Stat(filepath.Join(sum.Workdir, canary)); !os.IsNotExist(err) {
			t.Fatalf("replay executed recorded side effect: %s exists", canary)
		}
	}
}

func TestReplayComparesSavedRoundTripsRequiredInputsAndFalsePositives(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell operand binding")
	}
	var log synthReplayLog
	for i, env := range []struct{ cfg, art, pkg, tk, brd, rev, note string }{
		{"alpha", "art_1001", "pkg_1001.tar", "TK-11", "BRD-11", "rev_1111", "note_alpha"},
		{"beta", "art_2002", "pkg_2002.tar", "TK-22", "BRD-22", "rev_2222", "note_beta"},
	} {
		log.userTurn("mixed workflow " + env.cfg)
		// 1. Clean 3-step callable dataflow (saves 2 round-trips, needs 1 input).
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-index --env " + env.cfg}, Output: fmt.Sprintf(`{"artifact":%q}`, env.art)})
		if i == 0 {
			// Parallel read batch (saves 0 round-trips, needs 2 inputs).
			log.response(
				synthCall{Tool: "read", Args: map[string]any{"path": "a.txt"}, Output: "a"},
				synthCall{Tool: "read", Args: map[string]any{"path": "b.txt"}, Output: "b"},
			)
		} else {
			log.response(
				synthCall{Tool: "read", Args: map[string]any{"path": "c.txt"}, Output: "c"},
				synthCall{Tool: "read", Args: map[string]any{"path": "d.txt"}, Output: "d"},
			)
			log.response(synthCall{Tool: "list", Args: map[string]any{"path": "."}, Output: `["a.txt"]`})
		}
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-fetch --id " + env.art}, Output: fmt.Sprintf(`{"bundle":%q}`, env.pkg)})
		log.response(synthCall{Tool: "bash", Args: map[string]any{"command": "pack-verify --file " + env.pkg}, Output: "verified"})

		// 2. Clean 2-step external MCP dataflow (dropped ONLY as not_callable; saves 1 round-trip, needs 1 input).
		log.response(synthCall{Tool: "mcp__acme__fetch_ticket", Args: map[string]any{"ticket": env.tk}, Output: fmt.Sprintf(`{"board":%q}`, env.brd)})
		log.response(synthCall{Tool: "mcp__acme__load_board", Args: map[string]any{"board": env.brd}, Output: fmt.Sprintf(`{"rev":%q}`, env.rev)})

		// 3. Judgment-bounded MCP write (dropped as model_judgment_unbound_args).
		log.response(synthCall{Tool: "mcp__acme__save_note", Args: map[string]any{"rev": env.rev, "note": env.note}, Output: "saved"})
	}

	sum := replaySessionEvents(t, log.events, nil)
	if sum.BoundSaved != 1 {
		t.Fatalf("want 1 bound routine (3-step callable flow), got bound=%d manual=%d routines=%+v", sum.BoundSaved, sum.ManualSaved, sum.Routines)
	}
	if sum.ManualSaved < 1 {
		t.Fatalf("want parallel read batch as manual routine for comparison, got manual=%d routines=%+v", sum.ManualSaved, sum.Routines)
	}
	var boundRT, boundReq, manualRT, manualReq int
	for _, rr := range sum.Routines {
		if rr.Binding == "bound" {
			boundRT += rr.SavedRoundTrips
			boundReq += rr.RequiredInputs
		} else {
			manualRT += rr.SavedRoundTrips
			manualReq += rr.RequiredInputs
		}
	}
	if boundRT != 2 || boundReq != 1 || manualRT != 0 || manualReq < 2 {
		t.Fatalf("expected bound(rt=2,in=1) vs manual(rt=0,in>=2), got bound(rt=%d,in=%d) manual(rt=%d,in=%d)", boundRT, boundReq, manualRT, manualReq)
	}
	if sum.DropReasons["not_callable"] == 0 || sum.DropReasons["model_judgment_unbound_args"] == 0 {
		t.Fatalf("expected both not_callable and model_judgment_unbound_args drops, got %v (diags=%+v)", sum.DropReasons, sum.Diagnostics)
	}
	assertNoSecretsStored(t, sum, "art_1001", "art_2002", "TK-11", "TK-22", "BRD-11", "BRD-22", "note_alpha", "note_beta")

	// Also verify the TestRoutineReplayLocal JSONL file entrypoint works end-to-end.
	jsonlPath := filepath.Join(t.TempDir(), "synthetic.jsonl")
	f, err := os.Create(jsonlPath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, e := range log.events {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGI_ROUTINE_REPLAY", jsonlPath)
	TestRoutineReplayLocal(t)
}
