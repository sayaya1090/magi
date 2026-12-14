package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/platform"
	"github.com/sayaya1090/magi/internal/core/event"
	"github.com/sayaya1090/magi/internal/core/session"
)

// Exercise the actual tool registry and dispatch observations without a model.
// Feed only the same binding fields the daemon forwards to tool_finished.
func TestRoutineLearnsFromLiveJobObservations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	obs := &dispatchObserver{completed: make(chan ToolObservation, 8)}
	r := newRoutineRigWith(t, t.TempDir(), routineFile, Config{Permission: "allow", Observer: obs})
	r.a.plat = platform.OS{}
	call := func(tool string, args map[string]any) (string, ToolObservation) {
		raw, _ := json.Marshal(args)
		tc := &session.ToolCall{CallID: newID(), Name: tool, Args: raw}
		ctx := context.WithValue(context.Background(), toolDispatchKey{}, toolDispatch{call: tc, responseID: newID()})
		var live session.ToolResult
		r.a.executeToolLive(ctx, r.s, AgentSpec{Name: "coder"}, 0, event.Actor{Kind: event.ActorAgent, ID: "coder"}, tc, newRunGuard(nil), "", &live)
		select {
		case d := <-obs.completed:
			if d.JobRef == "" || !d.OrderKnown {
				t.Fatalf("missing binding: %+v", d)
			}
			r.fire("tool_finished", "tool", tool, "args", string(raw), "ok", "true", "order_known", "true", "background", strconv.FormatBool(d.Background), "response_id", d.ResponseID, "routine_role", string(d.RoutineRole), "job_outcome", d.JobOutcome, "job_ref", d.JobRef)
			return live.BackgroundJobID, d
		case <-time.After(2 * time.Second):
			t.Fatalf("no %s observation", tool)
		}
		return "", ToolObservation{}
	}
	for range 2 {
		id, start := call("bash", map[string]any{"background": true, "command": "printf result"})
		_, done := call("wait_for", map[string]any{"job": id, "timeout": 3, "interval": 1})
		if id == "" || start.JobRef == id || done.JobRef != start.JobRef || done.JobOutcome != "succeeded" {
			t.Fatalf("job %s: %+v -> %+v", id, start, done)
		}
	}
	if _, err := os.Stat(filepath.Join(r.s.Workdir, ".magi", "routines", "flow-background-job", "routine.md")); err != nil {
		t.Fatal(err, r.logs.text())
	}
}

func TestRoutineBindsBackgroundJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.a.plat = platform.OS{}
	path := filepath.Join(r.s.Workdir, ".magi", "routines", "flow-background-job", "routine.md")
	launch := func(ref, cmd string) {
		r.fire("tool_finished", "tool", "bash", "args", `{"command":"`+cmd+`","background":true}`, "ok", "true", "order_known", "true", "response_id", "start"+ref, "routine_role", "job_launch", "background", "true", "job_ref", ref)
	}
	wait := func(ref, state string) {
		r.fire("tool_finished", "tool", "wait_for", "ok", "true", "order_known", "true", "response_id", "wait"+ref, "routine_role", "job_wait", "job_ref", ref, "job_outcome", state)
	}
	for _, state := range []string{"pending", "failed", "succeeded"} {
		launch(state, "printf private")
		wait(state, state)
	}
	wait("succeeded", "succeeded")
	wait("unrelated", "succeeded")
	r.fire("tool_finished", "tool", "bash", "args", `{"command":"printf private","background":true,"pty":true}`,
		"ok", "true", "order_known", "true", "response_id", "start-pty", "routine_role", "job_launch", "background", "true", "job_ref", "pty")
	wait("pty", "succeeded")
	launch("same", "printf private")
	r.fire("tool_finished", "tool", "wait_for", "ok", "true", "order_known", "true", "response_id", "startsame",
		"routine_role", "job_wait", "job_ref", "same", "job_outcome", "succeeded")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("false positive", err)
	}
	// Different executables and argument layouts share the same job binding.
	launch("second", "uname -a")
	r.fire("user_message", "text", "check the result")
	wait("second", "succeeded")
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "uname") || strings.Contains(string(data), "dry_job_1") {
		t.Fatalf("routine: %v %s %s", err, data, r.logs.text())
	}
	r.fire("user_message", "text", "run another background command")
	skill, err := os.ReadFile(filepath.Join(r.s.Workdir, ".magi", "skills", "flow-background-job.routine.md"))
	if err != nil || !strings.Contains(string(skill), "wait_seconds") || !strings.Contains(string(skill), "saves 1 model call") || strings.Contains(string(skill), "private") {
		t.Fatalf("skill: %v %s", err, skill)
	}
	run := func(id, cmd, decision string) (string, []Ask, bool) {
		return r.call(t, id, "run_routine", map[string]any{"name": "flow-background-job", "args": map[string]any{"command": cmd, "wait_seconds": 1}}, decision)
	}
	if _, asks, failed := run("deny", "printf first", "deny"); !failed || len(asks) != 1 {
		t.Fatalf("approval: %v %v", failed, asks)
	}
	out, asks, failed := run("job1", "printf current", "allow")
	if failed || !strings.Contains(out, "succeeded") || !strings.Contains(out, "current") || !strings.Contains(out, "bg_") || len(asks) == 0 {
		t.Fatalf("run: %q failed=%v asks=%v", out, failed, asks)
	}
	if _, asks, failed := run("deny-inner", "printf rejected", "deny"); !failed || len(asks) == 0 {
		t.Fatalf("inner approval: %v %v", failed, asks)
	}
	out, _, failed = run("job2", "exit 7", "allow")
	if !failed || !strings.Contains(out, "failed") {
		t.Fatalf("exit: %q %v", out, failed)
	}
	out, _, failed = run("job3", "sleep 2", "allow")
	if !failed || !strings.Contains(out, "pending") || !strings.Contains(out, "bg_") {
		t.Fatalf("pending: %q %v", out, failed)
	}
}

func TestRoutineJobWaitWakesForParentMessage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.a.plat = platform.OS{}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				r.a.wakePromptWaiters(r.sid)
			}
		}
	}()
	code := `local _,err,j=call_tool("bash",{command="printf marker; sleep 2",background=true},true)
 assert(j,err)
 local text,problem,result=call_tool("wait_for",{job=j.id,timeout=4},true)
 assert(text,problem)
 print(result.outcome,text)
 print(call_tool("bash_output",{id=j.id}))`
	out, _, failed := r.call(t, "wake", "dummy_plug", map[string]any{"script": code}, "allow")
	if failed || !strings.Contains(out, "pending") || !strings.Contains(out, "message from the person") || !strings.Contains(out, "marker") {
		t.Fatalf("interrupted: %q %v", out, failed)
	}
	r.a.mu.Lock()
	active := r.a.stateLocked(r.sid).loadedTools["wait_for"]
	r.a.mu.Unlock()
	if !active {
		t.Fatal("parent cannot resume job")
	}
}

func TestRoutineJobLookupsRequireLocalLaunch(t *testing.T) {
	r := newRoutineRig(t, t.TempDir(), routineFile)
	for id, code := range map[string]string{
		"external": `print(call_tool("wait_for",{job="bg_1"}))`,
		"output":   `print(call_tool("bash_output",{id="bg_1"}))`,
		"probe":    `print(call_tool("wait_for",{condition="true"}))`,
	} {
		out, asks, _ := r.call(t, id, "dummy_plug", map[string]any{"script": code}, "allow")
		if len(asks) > 0 || !(strings.Contains(out, "not issued") || strings.Contains(out, "only job lookups")) {
			t.Errorf("%s: %q %v", id, out, asks)
		}
	}
}

func TestRoutineJobWithForegroundCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.a.plat = platform.OS{}
	observe := func(id, tool, resp, ok string) {
		r.fire("tool_finished", "tool", "bash", "args", `{"command":"printf earlier","background":true}`, "background", "true", "order_known", "true", "ok", "true", "response_id", id, "job_ref", id, "routine_role", "job_launch")
		args := `{"command":"printf earlier-check"}`
		if tool == "read" {
			args = `{"path":"notes.txt"}`
		}
		r.fire("tool_finished", "tool", tool, "args", args, "ok", ok, "order_known", "true", "response_id", resp)
		r.fire("tool_finished", "tool", "wait_for", "response_id", id+"-wait", "order_known", "true", "ok", "true", "routine_role", "job_wait", "job_ref", id, "job_outcome", "succeeded")
	}
	observe("one", "bash", "one", "true")
	observe("two", "bash", "other-response", "true")
	observe("three", "bash", "three", "false")
	observe("four", "read", "four", "true")
	name := "flow-background-job-with-bash"
	path := filepath.Join(r.s.Workdir, ".magi", "routines", name, "routine.md")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("learned across failure, response or tool boundary", err)
	}
	observe("five", "bash", "five", "true")
	observe("six", "read", "six", "true")
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "earlier") {
		t.Fatal(err, string(data), r.logs.text())
	}
	run := func(id, tool string, during any) (string, bool) {
		out, _, bad := r.call(t, id, "run_routine", map[string]any{"name": "flow-background-job-with-" + tool, "args": map[string]any{"command": "printf job-result", "during": during, "wait_seconds": 2}}, "allow")
		return out, bad
	}
	for tool, during := range map[string]any{"bash": "printf hello", "read": map[string]any{"path": "notes.txt"}} {
		out, bad := run("run-"+tool, tool, during)
		if bad || !strings.Contains(out, "hello") || !strings.Contains(out, "job-result") || strings.Index(out, "during") > strings.Index(out, "succeeded") {
			t.Fatalf("%s: %s", tool, out)
		}
	}
	if out, bad := run("invalid", "bash", " "); !bad || strings.Contains(out, "bg_") {
		t.Fatalf("invalid input launched job: %s", out)
	}
	if out, bad := run("failed", "bash", "exit 7"); !bad || !strings.Contains(out, "bg_") || strings.Contains(out, "succeeded") {
		t.Fatalf("lost handle after failure: %s", out)
	}
}

func TestRoutineJobWithOrderedChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX commands")
	}
	r := newRoutineRig(t, t.TempDir(), routineFile)
	r.a.plat = platform.OS{}
	observe := func(id, cmd, resp, ordered, ok string, reverse bool) {
		r.fire("tool_finished", "tool", "bash", "args", `{"command":"`+cmd+`","background":true}`, "background", "true", "order_known", "true", "ok", "true", "response_id", id, "job_ref", id, "routine_role", "job_launch")
		shell := func() {
			r.fire("tool_finished", "tool", "bash", "args", `{"command":"`+cmd+` check"}`, "response_id", id, "ok", "true", "order_known", "true")
		}
		if !reverse {
			shell()
		}
		r.fire("tool_finished", "tool", "read", "args", `{"path":"`+id+`.txt"}`, "response_id", resp, "ok", ok, "order_known", ordered)
		if reverse {
			shell()
		}
		r.fire("tool_finished", "tool", "wait_for", "response_id", id+"-end", "order_known", "true", "ok", "true", "routine_role", "job_wait", "job_ref", id, "job_outcome", "succeeded")
	}
	name := "flow-background-job-with-bash-read"
	path := filepath.Join(r.s.Workdir, ".magi", "routines", name, "routine.md")
	observe("first", "echo old", "first", "true", "true", false)
	observe("second", "echo old", "other", "true", "true", false)
	observe("third", "echo old", "third", "false", "true", false)
	observe("fourth", "echo old", "fourth", "true", "false", false)
	observe("fifth", "echo old", "fifth", "true", "true", true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("merged incompatible observations", err)
	}
	observe("sixth", "printf new", "sixth", "true", "true", false)
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "echo old") || strings.Contains(string(data), "sixth.txt") {
		t.Fatal(err, string(data), r.logs.text())
	}
	args := map[string]any{"command": "printf job-result", "during1": "printf check", "wait_seconds": 2}
	run := func(id string) (string, bool) {
		out, _, bad := r.call(t, id, "run_routine", map[string]any{"name": name, "args": args}, "allow")
		return out, bad
	}
	if out, bad := run("missing"); !bad || strings.Contains(out, "bg_") {
		t.Fatalf("missing check launched job: %s", out)
	}
	args["during2"] = map[string]any{"path": "notes.txt"}
	out, bad := run("valid")
	if bad || !strings.Contains(out, "hello") || !strings.Contains(out, "job-result") || !strings.Contains(out, "check") || strings.Index(out, "during1") >= strings.Index(out, "during2") || strings.Index(out, "during2") >= strings.Index(out, "succeeded") {
		t.Fatal(out)
	}
}
