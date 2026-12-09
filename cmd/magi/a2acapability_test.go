package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/companionpolicy"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/fleet"
	"github.com/sayaya1090/magi/internal/adapter/tool/companion"
)

// D7 (docs/proposals/a2a-companion-delegation-2026-12-08.md): the published operations of a
// companion over the same A2A door work is handed over by, against a real door and a real policy.

func withExtensions(v string) rpcOpt {
	return func(r *http.Request) { r.Header.Set(a2a.HeaderExtensions, v) }
}

// publishOperation writes the user-owned policy for the companion behind w: one read_file operation
// over a directory holding one file. It returns the policy path, so a test can revoke it.
func publishOperation(t *testing.T, w *a2aWorld) string {
	t.Helper()
	wd := w.ar.taking.workdir
	root := filepath.Join(wd, "public")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("the original result"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := companionpolicy.Path(w.ar.cfgDir, wd)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf("version=1\npurpose=%q\n[[operations]]\nid=%q\ndescription=%q\nkind=%q\nroot=%q\n",
		"screens and their docs", "source", "Read public source", "read_file", filepath.ToSlash(root))
	if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func cardOf(t *testing.T, a rpcAnswer) a2a.AgentCard {
	t.Helper()
	if a.Error != nil {
		t.Fatalf("GetExtendedAgentCard: %+v", a.Error)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(a.Result, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func TestPublishedOperationsOverBothDoors(t *testing.T) {
	for _, tr := range a2aTransports {
		t.Run(tr, func(t *testing.T) {
			w := newA2AWorld(t, tr)
			policy := publishOperation(t, w)

			// The card: one skill per operation, the declaration whole in the extension params, and the
			// route it was asked on. Any admitted key gets it: nothing in it belongs to a caller (D2).
			for who, c := range map[string]*a2aClient{"owner": w.owner, "another admitted key": w.other} {
				card := cardOf(t, c.call(t, w.url, a2a.MethodGetExtendedAgentCard, map[string]any{}))
				if len(card.Skills) != 1 || card.Skills[0].ID != "source" || card.Skills[0].Description != "Read public source" {
					t.Fatalf("%s: skills %+v", who, card.Skills)
				}
				if card.Description != "screens and their docs" || !card.Capabilities.ExtendedAgentCard {
					t.Fatalf("%s: card %+v", who, card)
				}
				if len(card.SupportedInterfaces) != 1 || card.SupportedInterfaces[0].URL != w.url {
					t.Fatalf("%s: the card names %+v, asked at %s", who, card.SupportedInterfaces, w.url)
				}
				contract, err := a2a.ContractOf(card)
				if err != nil || !strings.Contains(string(contract), "\"root\"") {
					t.Fatalf("%s: the declaration did not ride the card: %s %v", who, contract, err)
				}
			}

			// magi/capabilityCall under its own extension.
			capability := withExtensions(a2a.CapabilityExtension)
			ok := w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{ID: "source", Arguments: json.RawMessage(`{"path":"file"}`)}, capability)
			var out a2a.CapabilityCallResult
			if ok.Error != nil || json.Unmarshal(ok.Result, &out) != nil || out.IsError || !strings.Contains(string(out.Content), "the original result") {
				t.Fatalf("a published operation: %+v %s", ok.Error, ok.Result)
			}
			outside := w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{ID: "source", Arguments: json.RawMessage(`{"path":"../private"}`)}, capability)
			if outside.Error != nil || json.Unmarshal(outside.Result, &out) != nil || !out.IsError {
				t.Fatalf("a path outside the root: %+v %s", outside.Error, outside.Result)
			}
			// Not declared: refused before it reaches the companion (D6, the same way as looking).
			wantError(t, "capabilityCall without its extension", w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{ID: "source", Arguments: json.RawMessage(`{"path":"file"}`)}), -32008, "EXTENSION_SUPPORT_REQUIRED")
			wantError(t, "an operation nobody published", w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{ID: "write-doc", Arguments: json.RawMessage(`{}`)}, capability), -32004, "MAGI_COMPANION_REFUSED")
			wantError(t, "no id", w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{Arguments: json.RawMessage(`{}`)}, capability), -32602, "")

			// A key nobody admitted never reaches a route, for these methods as for the task methods.
			for _, m := range []string{a2a.MethodGetExtendedAgentCard, a2a.MethodCapabilityCall} {
				resp, err := w.nobody.send(t, w.url, m, map[string]any{}, capability)
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					t.Fatalf("%s by a key nobody admitted: %s %s", m, resp.Status, b)
				}
			}

			// Revoked: read on every call, so it is gone at once.
			if err := os.Remove(policy); err != nil {
				t.Fatal(err)
			}
			if card := cardOf(t, w.owner.call(t, w.url, a2a.MethodGetExtendedAgentCard, map[string]any{})); len(card.Skills) != 0 {
				t.Fatalf("a revoked operation is still on the card: %+v", card.Skills)
			}
			wantError(t, "a call after revoking", w.owner.call(t, w.url, a2a.MethodCapabilityCall,
				a2a.CapabilityCallRequest{ID: "source", Arguments: json.RawMessage(`{"path":"file"}`)}, capability), -32004, "MAGI_COMPANION_REFUSED")

			// A policy that cannot be read is a card that is not configured (spec 13.3), not an empty one.
			if err := os.WriteFile(policy, []byte("this is = not [toml"), 0o600); err != nil {
				t.Fatal(err)
			}
			wantError(t, "the card of an unreadable policy", w.owner.call(t, w.url, a2a.MethodGetExtendedAgentCard, map[string]any{}), -32007, "EXTENDED_AGENT_CARD_NOT_CONFIGURED")
		})
	}
}

// companion_call over A2A gives the model what the older door gave it, and does not touch that door.
func TestCompanionCallOverA2A(t *testing.T) {
	for _, tr := range a2aTransports {
		t.Run(tr, func(t *testing.T) {
			w := newA2AWorld(t, tr)
			publishOperation(t, w)
			tool := companion.Call{
				Reach: func(context.Context, string, string) (*daemon.Client, error) {
					t.Error("companion_call reached for the older door while an A2A endpoint was there")
					return nil, errors.New("not in this test")
				},
				A2A: func(context.Context, string, string) (*a2a.Client, error) {
					return &a2a.Client{URL: w.url, HTTP: w.owner.http}, nil
				},
			}
			target := fleet.Agent{Name: "design", Host: "buildbox", Socket: w.sock, Live: true}
			ctx := context.Background()
			list := tool.Across(ctx, target, "list", "", nil)
			if list.IsError || !strings.Contains(string(list.Content), "\"source\"") || strings.Contains(string(list.Content), "inputSchema") {
				t.Fatalf("list: %s", list.Content)
			}
			desc := tool.Across(ctx, target, "describe", "source", nil)
			if desc.IsError || !strings.Contains(string(desc.Content), "\"root\"") {
				t.Fatalf("describe: %s", desc.Content)
			}
			missing := tool.Across(ctx, target, "describe", "write-doc", nil)
			if !missing.IsError || !strings.Contains(string(missing.Content), "not published") {
				t.Fatalf("describe of an unpublished id: %s", missing.Content)
			}
			call := tool.Across(ctx, target, "call", "source", json.RawMessage(`{"path":"file"}`))
			if call.IsError || !strings.Contains(string(call.Content), "the original result") {
				t.Fatalf("call: %s", call.Content)
			}
		})
	}
}

// A door older than A2A (404) and a companion with no door both take the older way, and only that way.
func TestCompanionCallFallsBackOnlyWhenThereIsNoDoor(t *testing.T) {
	old := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	for name, reach := range map[string]companion.ReachA2A{
		"404": func(context.Context, string, string) (*a2a.Client, error) {
			return &a2a.Client{URL: old.URL + a2aPath + "design", HTTP: old.Client()}, nil
		},
		"no door": func(context.Context, string, string) (*a2a.Client, error) { return nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			older := 0
			tool := companion.Call{
				A2A: reach,
				Reach: func(context.Context, string, string) (*daemon.Client, error) {
					older++
					return nil, errors.New("the older door")
				},
			}
			res := tool.Across(context.Background(), fleet.Agent{Name: "design", Host: "buildbox", Socket: "/x/d.sock", Live: true},
				"call", "source", json.RawMessage(`{"path":"file"}`))
			if older != 1 || !strings.Contains(string(res.Content), "the older door") {
				t.Fatalf("older door reached %d times: %s", older, res.Content)
			}
		})
	}
}
