package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/identity"
)

// Stage 3, the editors: their A2A clients against the real loopback door of stage 2, in front of a
// real companion. Each editor's own client code runs as a probe — VS Code's under node and under the
// Electron VS Code ships (BoringSSL, proposal §5.3 (a)), JetBrains' on the JVM — and this test is
// the door, the companion and the referee.
//
// A probe that has not been built is skipped, not failed: the Go tree does not build the editors.
// The editors' own test commands build them; see clients/*/docs/TESTING.ko.md for the run that
// exercises these.

// editorProbe is one way of running an editor's client.
type editorProbe struct {
	name string
	cmd  func(env []string) *exec.Cmd
	// electron: the runtime line must say Electron, or the run proves nothing about BoringSSL.
	electron bool
}

func editorProbes(t *testing.T) []editorProbe {
	t.Helper()
	var out []editorProbe
	js, _ := filepath.Abs(filepath.Join("..", "..", "clients", "vscode", "out", "live", "a2a_probe.js"))
	if _, err := os.Stat(js); err == nil {
		if node, err := exec.LookPath("node"); err == nil {
			out = append(out, editorProbe{name: "vscode-node", cmd: func(env []string) *exec.Cmd {
				c := exec.Command(node, js)
				c.Env = env
				return c
			}})
		}
		electron := os.Getenv("MAGI_TEST_ELECTRON")
		if electron == "" && runtime.GOOS == "darwin" {
			electron = "/Applications/Visual Studio Code.app/Contents/MacOS/Code"
		}
		if _, err := os.Stat(electron); electron != "" && err == nil {
			out = append(out, editorProbe{name: "vscode-electron", electron: true, cmd: func(env []string) *exec.Cmd {
				c := exec.Command(electron, js)
				c.Env = append(env, "ELECTRON_RUN_AS_NODE=1")
				return c
			}})
		}
	} else {
		t.Logf("no VS Code probe at %s (build it with `npm run build` in clients/vscode)", js)
	}
	out = append(out, jetbrainsProbes(t)...)
	return out
}

// probeRun is one probe process and the lines it says.
type probeRun struct {
	cmd   *exec.Cmd
	lines chan string
	all   []string
}

func startProbe(t *testing.T, p editorProbe, env []string) *probeRun {
	t.Helper()
	c := p.cmd(append(os.Environ(), env...))
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.Stderr = c.Stdout
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	r := &probeRun{cmd: c, lines: make(chan string, 64)}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	go func() {
		defer close(r.lines)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			r.lines <- sc.Text()
		}
	}()
	return r
}

// next is the next line starting with one of prefixes, skipping anything else the runtime prints.
func (r *probeRun) next(t *testing.T, prefixes ...string) string {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-r.lines:
			if !ok {
				t.Fatalf("the probe ended without saying %v; it said:\n%s", prefixes, strings.Join(r.all, "\n"))
			}
			r.all = append(r.all, l)
			for _, p := range prefixes {
				if strings.HasPrefix(l, p) {
					return l
				}
			}
		case <-deadline:
			t.Fatalf("the probe said nothing like %v in time; it said:\n%s", prefixes, strings.Join(r.all, "\n"))
		}
	}
}

func (r *probeRun) exit(t *testing.T) int {
	t.Helper()
	for l := range r.lines {
		r.all = append(r.all, l)
	}
	_ = r.cmd.Wait()
	return r.cmd.ProcessState.ExitCode()
}

func TestEditorClientsOverTheLoopbackDoor(t *testing.T) {
	probes := editorProbes(t)
	if len(probes) == 0 {
		t.Skip("no editor probe is built here")
	}
	for _, p := range probes {
		t.Run(p.name, func(t *testing.T) {
			t.Run("this-machines-key-hands-work-over-and-hears-the-answer", func(t *testing.T) {
				w := newA2AWorld(t, "loopback")
				r := startProbe(t, p, []string{"A2A_URL=" + w.url, "A2A_CFG=" + w.ar.cfgDir,
					"A2A_ACTION=hand", "A2A_TEXT=name the tokens"})
				rt := r.next(t, "runtime ")
				t.Log(rt)
				if p.electron && strings.Contains(rt, "electron=none") {
					t.Fatalf("meant to run on Electron, ran on %s", rt)
				}
				if l := r.next(t, "taken ", "error "); !strings.HasPrefix(l, "taken ") {
					t.Fatalf("the work was not taken: %s", l)
				}
				w.started(t, 1)
				if p := w.ar.prompts()[0]; !strings.Contains(p, "name the tokens") {
					t.Fatalf("the request did not arrive intact: %q", p)
				}
				w.ar.finishes(w.ar.side("s_design"), "the tokens are named")
				if l := r.next(t, "answer ", "stopped ", "error "); l != "answer the tokens are named" {
					t.Fatalf("the editor heard %q", l)
				}
				if code := r.exit(t); code != 0 {
					t.Fatalf("the probe exited %d:\n%s", code, strings.Join(r.all, "\n"))
				}
			})

			t.Run("a-key-nobody-admitted-is-turned-away", func(t *testing.T) {
				w := newA2AWorld(t, "loopback")
				serverID, err := identity.Load(w.ar.cfgDir, a2aServerHost)
				if err != nil {
					t.Fatal(err)
				}
				stranger := t.TempDir()
				if _, err := identity.Load(stranger, "stranger"); err != nil {
					t.Fatal(err)
				}
				// Pinned to the right door, so the only thing that can stop it is the door.
				r := startProbe(t, p, []string{"A2A_URL=" + w.url, "A2A_CFG=" + stranger,
					"A2A_PIN=" + serverID.Fingerprint(), "A2A_ACTION=list"})
				if l := r.next(t, "ok", "error "); !strings.HasPrefix(l, "error ") {
					t.Fatalf("a key nobody admitted got through: %s", l)
				}
				if code := r.exit(t); code != 2 {
					t.Fatalf("the probe exited %d:\n%s", code, strings.Join(r.all, "\n"))
				}
				if n := len(w.ar.prompts()); n != 0 {
					t.Fatalf("work ran anyway (%d prompts)", n)
				}
			})
		})
	}
}

// jetbrainsProbes runs the plugin's own A2AClient (core module) through A2AProbe on a JVM: the
// in-memory PKCS12 keystore with the Ed25519 machine key and the fingerprint-only trust manager are
// exactly what PlanToolWindow uses. MAGI_TEST_JETBRAINS_CP is the classpath — the core module's
// compiled classes plus kotlin-stdlib and kotlinx-serialization (core, json); unset, the probe is
// skipped like an unbuilt VS Code probe.
func jetbrainsProbes(*testing.T) []editorProbe {
	cp := os.Getenv("MAGI_TEST_JETBRAINS_CP")
	if cp == "" {
		return nil
	}
	java := ""
	if home := os.Getenv("JAVA_HOME"); home != "" {
		if _, err := os.Stat(filepath.Join(home, "bin", "java")); err == nil {
			java = filepath.Join(home, "bin", "java")
		}
	}
	if java == "" {
		var err error
		if java, err = exec.LookPath("java"); err != nil {
			return nil
		}
	}
	return []editorProbe{{name: "jetbrains-jvm", cmd: func(env []string) *exec.Cmd {
		c := exec.Command(java, "-cp", cp, "dev.sayaya.magi.ide.transport.A2AProbe")
		c.Env = env
		return c
	}}}
}
