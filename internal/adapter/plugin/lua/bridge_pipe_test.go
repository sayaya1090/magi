package lua

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

// loadPiped is loadOut plus a handle on the host, so a test can unload the plugin afterwards and
// assert what happened to the child it left running.
func loadPiped(t *testing.T, manifest, initLua string) (*Host, string, error) {
	t.Helper()
	var logged strings.Builder
	h := NewHostWithConfig(HostConfig{
		Runtime: RuntimeInfo{Workdir: t.TempDir()},
		Logf:    func(s string) { logged.WriteString(s + "\n") },
	})
	dir := writePlugin(t, manifest, initLua)
	_, err := h.Load(context.Background(), dir)
	return h, logged.String(), err
}

// A live child is gated on the SAME exec:<cmd> permission a one-shot run is: the reach (which
// binary, which arguments) is identical, so a second permission name for it would be two words
// for one capability.
func TestPipeDeniedWithoutExecGrant(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`capabilities=["tool"]`,
		`local ch, e = magi.pipe("cat")
magi.log("denied=" .. tostring(ch == nil) .. " err=" .. tostring(e))`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "denied=true") || !strings.Contains(out, "permission denied: exec:cat") {
		t.Errorf("pipe should be denied without exec:cat, got: %q", out)
	}
}

// The point of the whole bridge: the child is still there on the second exchange. Two writes and
// two reads on one handle, and the answers come back in order from one process.
func TestPipeKeepsOneChildAcrossExchanges(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:cat"]`,
		`local ch = magi.pipe("cat")
ch:write("first")
ch:write("second")
local a = ch:read({timeout="10s"})
local b = ch:read({timeout="10s"})
magi.log("a=" .. tostring(a) .. " b=" .. tostring(b) .. " alive=" .. tostring(ch:alive()))
ch:close()`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "a=first b=second") {
		t.Errorf("both lines should come back in order from one child, got: %q", out)
	}
	if !strings.Contains(out, "alive=true") {
		t.Errorf("the child should still be alive between exchanges, got: %q", out)
	}
}

// A missing trailing newline is added rather than left to hang. On a line protocol a write with
// no newline arrives nowhere and the matching read waits out its whole deadline — a silent stall
// with nothing in any log to explain it.
func TestPipeAddsTheMissingNewline(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:cat"]`,
		`local ch = magi.pipe("cat")
ch:write("no-newline-here")
magi.log("got=" .. tostring(ch:read({timeout="10s"})))
ch:close()`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "got=no-newline-here") {
		t.Errorf("a write without a newline should still deliver a line, got: %q", out)
	}
}

// A deadline with nothing to read is nil AND no error — "nothing yet", which the caller can tell
// apart from a dead child and decide to wait again on. Returning an error here would make every
// quiet moment look like a failure.
func TestPipeReadTimeoutIsNotAnError(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:cat"]`,
		`local ch = magi.pipe("cat")
local line, e = ch:read({timeout="150ms"})
magi.log("line=" .. tostring(line) .. " err=" .. tostring(e) .. " alive=" .. tostring(ch:alive()))
ch:close()`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "line=nil err=nil") {
		t.Errorf("a timeout should be nil with no error, got: %q", out)
	}
	if !strings.Contains(out, "alive=true") {
		t.Errorf("a quiet child is not a dead one, got: %q", out)
	}
}

// Reading a child that has been closed reports the death instead of waiting out the deadline.
func TestPipeReadAfterCloseReportsDeath(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:cat"]`,
		`local ch = magi.pipe("cat")
ch:close()
local line, e = ch:read({timeout="5s"})
magi.log("line=" .. tostring(line) .. " err=" .. tostring(e) .. " alive=" .. tostring(ch:alive()))`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "line=nil") || !strings.Contains(out, "child exited") {
		t.Errorf("reading a closed child should report the exit, got: %q", out)
	}
	if !strings.Contains(out, "alive=false") {
		t.Errorf("a closed child is not alive, got: %q", out)
	}
}

// A plugin that forgets to close cannot fork-bomb the machine: past the cap, pipe refuses and
// says so, rather than starting a fifth process nobody is tracking.
func TestPipeCapsLiveChildren(t *testing.T) {
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:cat"]`,
		`local kept = {}
local lastErr = ""
for i = 1, `+itoa(pipeMaxPerPlugin+1)+` do
  local ch, e = magi.pipe("cat")
  if ch then kept[#kept+1] = ch else lastErr = tostring(e) end
end
magi.log("opened=" .. tostring(#kept) .. " err=" .. lastErr)
for _, ch in ipairs(kept) do ch:close() end`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "opened="+itoa(pipeMaxPerPlugin)) {
		t.Errorf("the cap should stop at %d children, got: %q", pipeMaxPerPlugin, out)
	}
	if !strings.Contains(out, "already alive") {
		t.Errorf("the refusal should say why, got: %q", out)
	}
}

// A child that dies on its own reports its stderr, so "the backend is gone" comes with the reason
// the process printed on its way out instead of a bare failure.
func TestPipeReportsWhyTheChildDied(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:sh"]`,
		`local ch = magi.pipe("sh", {"-c", "echo boom-on-stderr 1>&2; exit 3"})
local line, e = ch:read({timeout="5s"})
magi.log("line=" .. tostring(line) .. " err=" .. tostring(e))`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "boom-on-stderr") {
		t.Errorf("the error should carry the child's stderr, got: %q", out)
	}
}

func TestPipeCustomEnvOption(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	out, err := loadOut(t,
		`name="x"`+"\n"+`permissions=["exec:sh"]`,
		`local ch = magi.pipe("sh", {"-c", "echo val=$MAGI_TEST_CUSTOM_ENV"}, { env = { MAGI_TEST_CUSTOM_ENV = "hello_1h" } })
local line, e = ch:read({timeout="5s"})
magi.log("line=" .. tostring(line))`,
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "line=val=hello_1h") {
		t.Errorf("expected custom env in child process output, got: %q", out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// A child that exits with auth stderr while Lua writes to stdin must surface its exit status and
// reason through both write() and exit_info(), while redacting credentials from stderr.
func TestPipeWriteFailureReportsExitAndRedactsSecrets(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	secrets := []string{
		"sk-pipetestsecret123456",
		"ya29.a0FakePipeOAuthTokenValue",
		"refresh_secret_pipe_999",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwaXBlIn0.pipeSigSecret",
	}
	shCmd := fmt.Sprintf("echo %q 1>&2; exit 41",
		"keychain lookup timed out; authentication failed; token="+secrets[0]+" Bearer "+secrets[1]+" refresh_token=\""+secrets[2]+"\" jwt='"+secrets[3]+"' password='"+secrets[0]+"'")
	luaSrc := fmt.Sprintf("local ch = magi.pipe(\"sh\", {\"-c\", %q})\n"+
		"magi.sleep(0.05)\n"+
		"local ok, werr = ch:write(\"hello\")\n"+
		"local info = ch:exit_info()\n"+
		"magi.log(\"ok=\" .. tostring(ok) .. \" werr=\" .. tostring(werr) .. \" code=\" .. tostring(info.exit_code) .. \" exited=\" .. tostring(info.exited) .. \" stderr=\" .. tostring(info.stderr))",
		shCmd)
	out, err := loadOut(t, "name=\"x\"\npermissions=[\"exec:sh\"]", luaSrc)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "ok=nil") {
		t.Fatalf("expected write failure on dead child, got: %q", out)
	}
	if !strings.Contains(out, "exit status 41") || !strings.Contains(out, "code=41") || !strings.Contains(out, "exited=true") {
		t.Errorf("expected exit status 41 in write error and exit_info, got: %q", out)
	}
	if !strings.Contains(out, "authentication failed") {
		t.Errorf("expected auth failure clue in stderr/write error, got: %q", out)
	}
	for _, sec := range secrets {
		if strings.Contains(out, sec) {
			t.Fatalf("secret %q leaked into pipe error/exit_info: %q", sec, out)
		}
	}
}

// A child that accepts stdin and exits before sending any response (EOF) reports its exit code
// and redacted stderr on read() and exit_info(), without misclassifying unknown exits as auth.
func TestPipeReadEOFBeforeResponseReportsExitAndRedactsSecrets(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	secret := "sk-eofsecretvalue987654"
	t.Run("auth_eof_redacted", func(t *testing.T) {
		shCmd := fmt.Sprintf("IFS= read -r _; echo %q 1>&2; exit 2", "not signed in api_key="+secret)
		luaSrc := fmt.Sprintf("local ch = magi.pipe(\"sh\", {\"-c\", %q})\n"+
			"local ok, werr = ch:write(\"turn1\")\n"+
			"local line, rerr = ch:read({timeout=\"5s\"})\n"+
			"local info = ch:exit_info()\n"+
			"magi.log(\"ok=\" .. tostring(ok) .. \" werr=\" .. tostring(werr) .. \" line=\" .. tostring(line) .. \" rerr=\" .. tostring(rerr) .. \" code=\" .. tostring(info.exit_code))",
			shCmd)
		out, err := loadOut(t, "name=\"x\"\npermissions=[\"exec:sh\"]", luaSrc)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !strings.Contains(out, "line=nil") || !strings.Contains(out, "exit status 2") || !strings.Contains(out, "code=2") {
			t.Errorf("expected EOF with exit status 2, got: %q", out)
		}
		if !strings.Contains(out, "not signed in") {
			t.Errorf("expected auth reason on EOF, got: %q", out)
		}
		if strings.Contains(out, secret) {
			t.Fatalf("secret leaked in EOF stderr: %q", out)
		}
	})
	t.Run("unknown_exit_not_labeled_auth", func(t *testing.T) {
		shCmd := "IFS= read -r _; echo connection reset by peer 1>&2; exit 7"
		luaSrc := fmt.Sprintf("local ch = magi.pipe(\"sh\", {\"-c\", %q})\n"+
			"local ok = ch:write(\"turn1\")\n"+
			"local line, rerr = ch:read({timeout=\"5s\"})\n"+
			"local info = ch:exit_info()\n"+
			"magi.log(\"ok=\" .. tostring(ok) .. \" line=\" .. tostring(line) .. \" rerr=\" .. tostring(rerr) .. \" code=\" .. tostring(info.exit_code))",
			shCmd)
		out, err := loadOut(t, "name=\"x\"\npermissions=[\"exec:sh\"]", luaSrc)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !strings.Contains(out, "exit status 7") || !strings.Contains(out, "code=7") {
			t.Errorf("expected exit status 7, got: %q", out)
		}
		if strings.Contains(strings.ToLower(out), "auth") {
			t.Errorf("unknown exit should not be labeled as auth: %q", out)
		}
	})
}

// After a transient child exit before answering, spawning a replacement child succeeds cleanly.
func TestPipeTransientFailureRecoversOnNextChild(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	luaSrc := "local c1 = magi.pipe(\"sh\", {\"-c\", \"IFS= read -r _; exit 9\"})\n" +
		"c1:write(\"req1\")\n" +
		"local l1, e1 = c1:read({timeout=\"5s\"})\n" +
		"local i1 = c1:exit_info()\n" +
		"c1:close()\n" +
		"local c2 = magi.pipe(\"sh\", {\"-c\", \"IFS= read -r line; echo ok:$line\"})\n" +
		"local ok2 = c2:write(\"req2\")\n" +
		"local l2, e2 = c2:read({timeout=\"5s\"})\n" +
		"c2:close()\n" +
		"magi.log(\"l1=\" .. tostring(l1) .. \" code1=\" .. tostring(i1.exit_code) .. \" ok2=\" .. tostring(ok2) .. \" l2=\" .. tostring(l2) .. \" e2=\" .. tostring(e2))"
	out, err := loadOut(t, "name=\"x\"\npermissions=[\"exec:sh\"]", luaSrc)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "l1=nil code1=9 ok2=true l2=ok:req2") {
		t.Fatalf("expected transient failure followed by clean recovery, got: %q", out)
	}
}

// A child that exits while Lua is writing a large payload (EPIPE) must enrich the write error
// with the child exit status and redacted stderr instead of returning a bare broken pipe.
func TestPipeMidWriteBrokenPipeEnrichesExitReason(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	secret := "ya29.a0MidWriteSecretTokenValue"
	shCmd := fmt.Sprintf("exec 0<&-; echo %q 1>&2; exit 42", "oauth login required token="+secret)
	luaSrc := fmt.Sprintf("local ch = magi.pipe(\"sh\", {\"-c\", %q})\n"+
		"local big = string.rep(\"x\", 262144)\n"+
		"local ok, werr = ch:write(big)\n"+
		"local info = ch:exit_info()\n"+
		"magi.log(\"ok=\" .. tostring(ok) .. \" werr=\" .. tostring(werr) .. \" code=\" .. tostring(info.exit_code))",
		shCmd)
	out, err := loadOut(t, "name=\"x\"\npermissions=[\"exec:sh\"]", luaSrc)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(out, "ok=nil") {
		t.Fatalf("expected broken pipe write failure, got: %q", out)
	}
	if !strings.Contains(out, "exit status 42") || !strings.Contains(out, "code=42") {
		t.Errorf("expected exit status 42 in mid-write error and exit_info, got: %q", out)
	}
	if !strings.Contains(out, "oauth login required") {
		t.Errorf("expected stderr reason in mid-write error, got: %q", out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("secret leaked in mid-write error: %q", out)
	}
}
