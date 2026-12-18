package lua

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	lua "github.com/yuin/gopher-lua"

	"github.com/sayaya1090/magi/internal/port"
	"strconv"
	"strings"
	"time"
)

// plugin is a single loaded plugin: a sandboxed Lua state plus the tools it
// registered. The LState is not concurrency-safe, so all access is guarded by mu.
type plugin struct {
	name     string
	dir      string
	manifest Manifest
	perms    perms
	caps     map[string]bool // declared capabilities (gate the register_* bridge calls)
	host     *Host           // back-reference to host for MCP registration

	mu           sync.Mutex
	L            *lua.LState
	loaded       bool
	tools        []port.Tool
	unregistered []string
	gates        []*lua.LFunction // declaration gates (magi.register_declaration_gate)
	commands     []*luaCommand    // slash commands registered via magi.register_command
	// capture collects magi.log lines while a command runs for RunCommand. Set and cleared under mu,
	// which the command holds for its whole run, so no line from another caller lands in it.
	capture *strings.Builder
	// commandSession is the conversation a command runs for (RunCommand), set and cleared under mu
	// for that run only: empty outside it, so a TUI command keeps its own fallback.
	commandSession string
	probes         []*luaDoctorProbe // -doctor checks registered via magi.register_doctor_probes
	slots          []*luaSlot        // UI slots registered via magi.register_slot
	env            port.ToolEnv      // set per tool Execute so bridge calls see the workdir
	// callCtx is the ctx of the tool call in flight, swapped in beside env. Without it a bridge
	// call had nothing to pass down and used context.Background(), which severed the child from
	// the parent turn — Ctrl-C then did nothing until the child's own deadline expired.
	cancelAnalysis context.CancelFunc
	callCtx        context.Context
	hooks          map[string][]*lua.LFunction // lifecycle handlers registered via magi.on(event, fn)
	servers        []io.Closer                 // loopback HTTP servers opened via magi.serve; closed on unload
	children       []*child                    // live subprocesses opened via magi.pipe; killed on unload
	baseSet        bool                        // this plugin overrode the LLM base URL (magi.set_base_url)
	baseTok        uint64                      // ownership token of that override; released (only if still current) on unload
	execTO         time.Duration               // manifest exec_timeout, clamped; 0 = the bridge default
	logf           func(string)
	storeInfo      os.FileInfo
	storeData      map[string]any
	inStoreUpdate  bool
	// progSent and progAt are the last picture magi.progress sent for the current call and when;
	// reset when a tool call begins.
	progSent string
	progAt   time.Time
}

// loadPlugin reads the manifest, builds a sandboxed state, installs the bridge,
// and runs the entry script (which registers capabilities).
func loadPlugin(dir string, logf func(string), host *Host) (*plugin, error) {
	m, err := loadManifest(dir)
	if err != nil {
		return nil, err
	}
	caps := make(map[string]bool, len(m.Capabilities))
	for _, c := range m.Capabilities {
		caps[c] = true
	}
	p := &plugin{
		name:     m.Name,
		dir:      dir,
		manifest: m,
		perms:    parsePerms(m.Permissions),
		caps:     caps,
		host:     host,
		logf:     logf,
		execTO:   manifestExecTimeout(m.ExecTimeout, logf, m.Name),
	}
	// Seed the bridge workdir from the host runtime so read_file/write_file work
	// OUTSIDE tool execution too (lifecycle/observation handlers, context
	// providers). Tool Execute still overwrites env per call, which keeps the
	// stricter per-call workdir when one is provided.
	if host != nil && host.runtime.Workdir != "" {
		p.env.Workdir = host.runtime.Workdir
	}
	p.L = newSandbox()
	installBridge(p)

	// Hold the plugin lock while the entry script runs: it may call magi.serve, which
	// starts an HTTP handler goroutine that calls back into this (non-thread-safe) LState.
	// Locking here makes any such request block until setup completes.
	p.mu.Lock()
	err = p.L.DoFile(filepath.Join(dir, m.Entry))
	p.mu.Unlock()
	if err != nil {
		p.close()
		return nil, fmt.Errorf("plugin %q: run %s: %w", m.Name, m.Entry, err)
	}
	return p, nil
}

func (p *plugin) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancelAnalysis != nil {
		p.cancelAnalysis()
	}
	// Close loopback servers first so no handler goroutine calls back into the
	// Lua state while/after we tear it down.
	for _, s := range p.servers {
		_ = s.Close()
	}
	p.servers = nil
	// Then the children. This order, not the other one: a handler goroutine still in flight may
	// be mid-conversation with a child, and killing the child under it turns an orderly unload
	// into an error the user reads as a crash. No server means no new handler; then nothing is
	// talking to a child when it goes.
	for _, c := range p.children {
		c.Close()
	}
	p.children = nil
	// Restore the configured LLM backend if this plugin had redirected it: otherwise
	// dynBase keeps pointing at the now-dead loopback proxy and every LLM call fails.
	// Release by token so a reload (whose new instance installed a fresh override — a new
	// token — before this old instance is closed) or another redirecting plugin isn't
	// clobbered; a stale token makes ClearBaseURL a no-op.
	if p.baseSet && p.host != nil && p.host.baseReg != nil {
		p.host.baseReg.ClearBaseURL(p.baseTok)
		p.baseSet = false
	}
	if p.L != nil {
		p.L.Close()
		p.L = nil
	}
}

// fire runs this plugin's handlers for a lifecycle event, synchronously (a
// handler may block — e.g. a startup auth flow). Errors are logged, not fatal.
// Note: close()/reload and the synchronous shutdown fire take the same p.mu, so
// they can wait behind an in-flight observation handler (bounded by the
// analyze bridge's own timeout).
func (p *plugin) fire(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.L == nil {
		return
	}
	for _, fn := range p.hooks[event] {
		if err := p.L.CallByParam(lua.P{Fn: fn, NRet: 0, Protect: true}); err != nil {
			p.logf(fmt.Sprintf("[%s] on(%s): %v", p.name, event, err))
		}
	}
}

// hasHook reports whether this plugin registered a handler for event. A plugin
// busy in a handler (mutex held — possibly for a minutes-long magi.analyze) is
// assumed to HAVE handlers rather than blocking the asker: the only long holder
// is an observation handler, which by definition registered one.
func (p *plugin) hasHook(event string) bool {
	if !p.mu.TryLock() {
		return true
	}
	defer p.mu.Unlock()
	return len(p.hooks[event]) > 0
}

// fireWith runs this plugin's handlers for a payload-carrying event, passing the
// payload as a Lua table argument. Called from the host's single event worker
// (never the turn path), so a slow handler only delays later observations.
func (p *plugin) fireWith(event string, payload map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.L == nil {
		return
	}
	for _, fn := range p.hooks[event] {
		t := p.L.NewTable()
		for k, v := range payload {
			p.L.SetField(t, k, lua.LString(v))
		}
		if err := p.L.CallByParam(lua.P{Fn: fn, NRet: 0, Protect: true}, t); err != nil {
			p.logf(fmt.Sprintf("[%s] on(%s): %v", p.name, event, err))
		}
	}
}

// newSandbox creates a Lua state with only safe standard libraries and with
// code-loading / process / io escape hatches removed.
func newSandbox() *lua.LState {
	L := lua.NewState(lua.Options{SkipOpenLibs: true})
	// Open only safe libraries (no package/require, io, os, debug).
	for _, lib := range []struct {
		name string
		fn   lua.LGFunction
	}{
		{lua.BaseLibName, lua.OpenBase},
		{lua.TabLibName, lua.OpenTable},
		{lua.StringLibName, lua.OpenString},
		{lua.MathLibName, lua.OpenMath},
	} {
		L.Push(L.NewFunction(lib.fn))
		L.Push(lua.LString(lib.name))
		L.Call(1, 0)
	}
	// Remove dangerous globals that OpenBase installs.
	for _, g := range []string{"dofile", "loadfile", "load", "loadstring", "collectgarbage"} {
		L.SetGlobal(g, lua.LNil)
	}
	return L
}

// manifestExecTimeout resolves the manifest's exec_timeout to a duration, clamped to [1s, 10m].
// An unreadable value falls back to the default and SAYS so — a silently ignored declaration is
// how a plugin ships believing it has five minutes and dies at sixty seconds in production.
func manifestExecTimeout(raw string, logf func(string), name string) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return 0 // bridgeExec reads 0 as "the default"
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		logf("[" + name + "] exec_timeout " + strconv.Quote(raw) + " is not a duration; using the default")
		return 0
	}
	if d < time.Second {
		d = time.Second
	}
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

// heldKey marks, in a call's context, the plugins whose lock this call chain already holds: a tool
// runs holding its plugin's lock, and a call that comes back into the same plugin further down the
// chain — directly, or through another plugin's tool — would wait on that lock forever.
type heldKey struct{}

type heldChain struct {
	p    *plugin
	next *heldChain
}

// holding is ctx with p added to the plugins this chain holds.
func holding(ctx context.Context, p *plugin) context.Context {
	prev, _ := ctx.Value(heldKey{}).(*heldChain)
	return context.WithValue(ctx, heldKey{}, &heldChain{p: p, next: prev})
}

// heldBy reports whether this call chain already holds p's lock.
func heldBy(ctx context.Context, p *plugin) bool {
	for c, _ := ctx.Value(heldKey{}).(*heldChain); c != nil; c = c.next {
		if c.p == p {
			return true
		}
	}
	return false
}
