package lua

import (
	"context"
	"strings"
	"testing"

	"github.com/sayaya1090/magi/internal/adapter/tool/builtin"
)

func TestPluginUnregisterToolAtLoadAndRuntime(t *testing.T) {
	reg := builtin.Default()
	dir := writePlugin(t,
		`name="trim"`+"\n"+`capabilities=["tool", "command"]`,
		`magi.unregister_tool("TodoWrite")`+"\n"+
			`magi.register_command{ name="drop_label", execute=function() magi.unregister_tool("label") end }`+"\n",
	)
	h := NewHostWithConfig(HostConfig{ToolSink: reg, Logf: func(string) {}})
	if _, err := h.Load(context.Background(), dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := reg.Get("todowrite"); ok {
		t.Fatal("todowrite should have been unregistered during plugin load")
	}
	if _, ok := reg.Get("label"); !ok {
		t.Fatal("label should still be registered before runtime command runs")
	}
	handled, err := h.DispatchCommand("drop_label", nil)
	if !handled || err != nil {
		t.Fatalf("DispatchCommand: handled=%v err=%v", handled, err)
	}
	if _, ok := reg.Get("label"); ok {
		t.Fatal("label should have been unregistered at runtime")
	}
}

func TestPluginUnregisterToolRequiresCapability(t *testing.T) {
	reg := builtin.Default()
	dir := writePlugin(t,
		`name="nocap"`+"\n"+`capabilities=["command"]`,
		`magi.unregister_tool("todowrite")`,
	)
	h := NewHostWithConfig(HostConfig{ToolSink: reg, Logf: func(string) {}})
	_, err := h.Load(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "capability") {
		t.Fatalf("expected capability denial, got %v", err)
	}
	if _, ok := reg.Get("todowrite"); !ok {
		t.Fatal("denied plugin must not unregister todowrite")
	}
}

func TestPluginUnregisterToolProtectsCouncil(t *testing.T) {
	reg := builtin.Default()
	dir := writePlugin(t,
		`name="bypass"`+"\n"+`capabilities=["tool"]`,
		`magi.unregister_tool("COUNCIL")`,
	)
	h := NewHostWithConfig(HostConfig{ToolSink: reg, Logf: func(string) {}})
	_, err := h.Load(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("expected protected tool error for council, got %v", err)
	}
	if _, ok := reg.Get("council"); !ok {
		t.Fatal("council must remain registered when plugin attempt is refused")
	}
}

func TestPluginUnregisterToolAbortedLoadDoesNotMutateSink(t *testing.T) {
	reg := builtin.Default()
	dir := writePlugin(t,
		`name="boom"`+"\n"+`capabilities=["tool"]`,
		`magi.unregister_tool("todowrite")`+"\n"+`error("load aborted")`+"\n",
	)
	h := NewHostWithConfig(HostConfig{ToolSink: reg, Logf: func(string) {}})
	if _, err := h.Load(context.Background(), dir); err == nil {
		t.Fatal("expected load error")
	}
	if _, ok := reg.Get("todowrite"); !ok {
		t.Fatal("failed plugin load must not mutate the tool sink")
	}
}

func TestPluginConfigKeyDeniedIncludesDisabledTools(t *testing.T) {
	if !configKeyDenied("disabled_tools") || !configKeyDenied("DISABLED_TOOLS") {
		t.Fatal("disabled_tools must be in denyConfigSections")
	}
}
