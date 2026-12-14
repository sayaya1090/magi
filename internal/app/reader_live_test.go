package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	luaplugin "github.com/sayaya1090/magi/internal/adapter/plugin/lua"
)

func TestReaderBundledExploreRoundTrip(t *testing.T) {
	llm := &usageLLM{text: "child finding", in: 100, out: 10}
	a, s, _ := spawnApp(t, llm)
	host := luaplugin.NewHostWithConfig(luaplugin.HostConfig{ToolSink: a.tools.(luaplugin.ToolSink), Runtime: luaplugin.RuntimeInfo{Workdir: s.Workdir}})
	if _, err := host.Load(context.Background(), filepath.Join("..", "..", "plugins", "explore")); err != nil {
		t.Fatal(err)
	}
	rig := routineRig{a: a, s: s, sid: s.ID, host: host}
	var prev readerResult
	for _, action := range []string{"create", "resume", "result"} {
		opts := map[string]any{"action": action}
		args := map[string]any{"reader": opts}
		if action != "create" {
			opts["ref"] = prev.Ref
		}
		if action == "result" {
			opts["run"] = prev.Run
		} else {
			args["question"] = action + " task"
			opts["request"] = action
		}
		text, _, bad := rig.call(t, newID(), "explore", args, "allow")
		var got readerResult
		raw, ok := strings.CutPrefix(text, subagentReportHeader+"\n")
		if bad || !ok || json.Unmarshal([]byte(raw), &got) != nil || got.Summary != llm.text || got.State != "completed" || got.Ref == "" {
			t.Fatal(action, text)
		}
		if prev.Ref != "" && (prev.Ref != got.Ref || (action == "result") != (prev.Run == got.Run)) {
			t.Fatal(action, prev, got)
		}
		prev = got
	}
	if llm.calls != 2 {
		t.Fatal(llm.calls)
	}
}
