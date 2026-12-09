package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/identity"
	"github.com/sayaya1090/magi/internal/filelock"
)

// The A2A door (docs/proposals/a2a-companion-delegation-2026-12-08.md, stage 2).
//
// One JSON-RPC route per companion, /a2a/<companion>, on two listeners:
//
//   - the fleet door (`--fleet-listen`), for other machines — the same mTLS and fingerprint pinning
//     as /fleet (D2);
//   - a loopback door every daemon of the account competes to hold, 127.0.0.1:0, for callers on this
//     machine (D1). Whoever holds it writes its address to fleet-listen.addr; when it goes, another
//     daemon takes the lock and the door.
//
// The door decides what can be decided without the companion: who is asking, which A2A version,
// whether the looking extension is on, whether the method is one a companion answers. The rest
// crosses the companion's socket as daemon.RelayMethod and comes back as JSON-RPC lines, which are
// copied out — as the response body, or as SSE events for the two streaming methods.
//
// Always on since the cutover (stage 4): every daemon opens the relay and competes for the loopback
// door, and every fleet door carries /a2a/. The MAGI_A2A switch that kept it off through stages 2
// and 3 is gone. A non-loopback address is still opened only by `--fleet-listen` (D1).

// a2aPath is the route's prefix; the companion's name is the rest of the path.
const a2aPath = "/a2a/"

// The loopback door's two files, in the config directory beside the sockets' records.
const (
	// a2aAddrFile says where the loopback door is (the proposal's name `fleet-listen.addr`).
	a2aAddrFile = "fleet-listen.addr"
	// a2aLockFile is what decides who holds it. Never removed: a lock file unlinked while held lets
	// a second daemon lock a second inode at the same path (see internal/filelock).
	a2aLockFile = "fleet-listen.lock"
)

// a2aClaimEvery is how often a daemon that does not hold the loopback door tries for it, and
// re-reads where it is. A var so a test can shorten it.
var a2aClaimEvery = time.Second

// a2aPushMethods are the push-notification methods, refused as unsupported (capabilities say so).
var a2aPushMethods = map[string]bool{
	"CreateTaskPushNotificationConfig": true,
	"GetTaskPushNotificationConfig":    true,
	"ListTaskPushNotificationConfigs":  true,
	"DeleteTaskPushNotificationConfig": true,
}

// a2aRelayed are the methods the door hands to the companion, and whether each streams.
var a2aRelayed = map[string]bool{
	a2a.MethodSendMessage:          false,
	a2a.MethodSendStreamingMessage: true,
	a2a.MethodGetTask:              false,
	a2a.MethodListTasks:            false,
	a2a.MethodCancelTask:           false,
	a2a.MethodSubscribeToTask:      true,
	// D7: the card and the published operations, both one answer each.
	a2a.MethodGetExtendedAgentCard: false,
	a2a.MethodCapabilityCall:       false,
}

// a2aNeeds is the extension a method requires to be activated, or "" for none. The task methods
// need looking (D6); magi/capabilityCall needs the extension that defines it; the card needs none,
// since it is how a caller learns which extensions there are.
func a2aNeeds(method string) string {
	switch method {
	case a2a.MethodGetExtendedAgentCard:
		return ""
	case a2a.MethodCapabilityCall:
		return a2a.CapabilityExtension
	}
	return a2a.LookingExtension
}

// a2aDoor answers /a2a/<companion> for whoever caller admits.
type a2aDoor struct {
	configDir string
	// caller is the fingerprint of an admitted caller, or false. The two listeners differ only here:
	// the fleet door admits the list, the loopback door admits the list and this machine's own key.
	caller func(*http.Request) (string, bool)
}

func (d a2aDoor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST", http.StatusMethodNotAllowed)
		return
	}
	null := json.RawMessage("null")
	fp, ok := d.caller(r)
	if !ok {
		// Reachable only while somebody is inviting (the handshake lets a stranger through so it can
		// spend the invitation); anybody else never got past TLS.
		a2aAnswer(w, http.StatusForbidden, a2a.Fail(null, a2a.NewError(a2a.InvalidRequest, "this machine has not admitted you", nil)))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		a2aAnswer(w, http.StatusOK, a2a.Fail(null, a2a.NewError(a2a.InvalidRequest, "batch requests are not supported", nil)))
		return
	}
	var req a2a.Request
	if err := json.Unmarshal(body, &req); err != nil {
		a2aAnswer(w, http.StatusOK, a2a.Fail(null, a2a.NewError(a2a.ParseError, "the request is not JSON: "+err.Error(), nil)))
		return
	}
	id := req.ID
	if id == nil {
		id = null
	}
	if req.JSONRPC != a2a.JSONRPCVersion || req.Method == "" {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InvalidRequest, `a JSON-RPC 2.0 request has "jsonrpc": "2.0" and a method`, nil)))
		return
	}
	// D3: the header, or the same value as a query parameter (spec 3.6.1 lets a client send either).
	version := r.Header.Get(a2a.HeaderVersion)
	if version == "" {
		version = r.URL.Query().Get(a2a.HeaderVersion)
	}
	if verr := a2a.CheckVersion(version); verr != nil {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, verr))
		return
	}
	streams, relayed := a2aRelayed[req.Method]
	switch {
	case a2aPushMethods[req.Method]:
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.PushNotificationNotSupported,
			"push notifications are not supported — follow a task with SubscribeToTask, or GetTask", nil)))
		return
	case !relayed:
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.UnknownMethod(req.Method)))
		return
	}
	// D6: looking is required on every task method a companion answers — not only on SendMessage,
	// where a missing declaration would make a question run as work, but on all of them, so a client
	// finds out on its first call rather than on its first piece of work. D7: magi/capabilityCall
	// requires the extension that defines it, the same way; the card requires none (a2aNeeds).
	activated := a2a.Activated(r.Header.Values(a2a.HeaderExtensions)...)
	switch need := a2aNeeds(req.Method); {
	case need == a2a.CapabilityExtension && !activated[need]:
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.ExtensionSupportRequired,
			a2a.MethodCapabilityCall+" is defined by "+need+" — activate it in "+a2a.HeaderExtensions,
			map[string]string{"extension": need})))
		return
	case need == a2a.LookingExtension && !activated[need]:
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.ExtensionSupportRequired,
			"this companion needs to know whether it is being asked a question or handed work — "+
				"activate "+a2a.LookingExtension+" in "+a2a.HeaderExtensions,
			map[string]string{"extension": a2a.LookingExtension})))
		return
	}
	name := strings.TrimPrefix(r.URL.Path, a2aPath)
	socket, ok := a2aCompanion(d.configDir, name)
	if !ok {
		// The same sentence as /fleet, and no list: a caller who may not reach a companion may not
		// learn which ones are here by asking for names until one works.
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InvalidRequest, "no companion of this account answers there", nil)))
		return
	}
	call, err := json.Marshal(a2aRelayCall{ID: id, Method: req.Method, Params: req.Params, Caller: fp,
		Extensions: a2aSorted(activated), Companion: name, URL: "https://" + r.Host + r.URL.Path})
	if err != nil {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InternalError, err.Error(), nil)))
		return
	}
	a2aRelay(w, r, socket, name, id, call, streams)
}

// a2aRelay carries one call to the companion and its answer back.
func a2aRelay(w http.ResponseWriter, r *http.Request, socket, name string, id, call json.RawMessage, streams bool) {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InternalError, "that companion is not running", nil)))
		return
	}
	defer conn.Close()
	// The caller leaving closes the socket, which is how the companion learns to stop following —
	// the same lever fleetWatchRelay pulls.
	go func() {
		<-r.Context().Done()
		conn.Close()
	}()
	if err := json.NewEncoder(conn).Encode(daemon.Request{Method: daemon.RelayMethod, Args: call}); err != nil {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InternalError, "could not pass it on", nil)))
		return
	}
	lines := bufio.NewReader(conn)
	first, err := readRelayLine(lines)
	if err != nil && len(first) == 0 {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InternalError, "that companion stopped answering", nil)))
		return
	}
	var probe struct {
		JSONRPC string          `json:"jsonrpc"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(first, &probe) != nil || probe.JSONRPC == "" {
		// Not JSON-RPC: the daemon's own refusal, which is what one answers to a method it does not
		// know. D4 — the companion is older than this door, or running with the flag off.
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NeedsRestart(name)))
		return
	}
	w.Header().Set(a2a.HeaderExtensions, a2a.LookingExtension)
	if !streams || probe.Error != nil {
		// One answer, or a stream refused before it opened — an ordinary JSON-RPC response either way.
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write(first); werr != nil {
			log.Printf("magi: answering an A2A call: %v", werr)
		}
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		a2aAnswer(w, http.StatusOK, a2a.Fail(id, a2a.NewError(a2a.InternalError, "this door cannot stream", nil)))
		return
	}
	w.Header().Set("Content-Type", a2a.EventStreamType)
	w.Header().Set("Cache-Control", "no-cache")
	line := first
	for {
		if len(bytes.TrimSpace(line)) > 0 {
			if _, werr := w.Write(append(append([]byte("data: "), bytes.TrimSpace(line)...), '\n', '\n')); werr != nil {
				return // the caller is gone; the deferred close tells the companion
			}
			fl.Flush()
		}
		if line, err = readRelayLine(lines); err != nil && len(line) == 0 {
			return // the companion closed the stream: the task ended
		}
	}
}

func readRelayLine(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, more, err := r.ReadLine()
		out = append(out, chunk...)
		if len(out) > 4<<20 {
			return out, errors.New("answer too long")
		}
		if err != nil || !more {
			return out, err
		}
	}
}

// a2aAnswer writes one JSON-RPC response.
func a2aAnswer(w http.ResponseWriter, status int, resp a2a.Response) {
	b, err := json.Marshal(resp)
	if err != nil {
		log.Printf("magi: an A2A answer would not encode: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, werr := w.Write(append(b, '\n')); werr != nil {
		log.Printf("magi: answering an A2A call: %v", werr)
	}
}

func a2aSorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// a2aName is a companion's name in its A2A URL: its socket's file name without ".sock".
//
// Not the companion's display name: two workspaces may publish the same one, and a URL that
// resolved to whichever was found first would be work landing in the wrong workspace. The socket is
// one per workspace by construction (daemon.SocketPath).
func a2aName(socket string) string { return strings.TrimSuffix(filepath.Base(socket), ".sock") }

// a2aCompanion resolves the name in a URL to a socket this account published. The socket's own
// name is tried first; a display name answers too, but only when exactly one companion has it.
func a2aCompanion(configDir, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	list, err := daemon.List(configDir)
	if err != nil {
		return "", false
	}
	var byName []string
	for _, in := range list {
		if a2aName(in.Socket) == name || filepath.Base(in.Socket) == name {
			return in.Socket, true
		}
		if in.Name == name {
			byName = append(byName, in.Socket)
		}
	}
	if len(byName) == 1 {
		return byName[0], true
	}
	return "", false
}

// a2aRemoteCaller admits what the fleet door admits: a key on the list.
func a2aRemoteCaller(configDir string) func(*http.Request) (string, bool) {
	return func(r *http.Request) (string, bool) {
		p, ok := identity.PeerOf(configDir, peerCerts(r))
		return p.Fingerprint, ok
	}
}

// a2aLocalAdmits is the loopback door's rule (D2): this machine's own key, or one on the list.
//
// The machine's own key is what every local caller — the Go tool, an editor — presents, so on this
// door every local caller is the same party and sees the same tasks. Narrower than a receipt anyone
// could read, wider than a process; the proposal says so.
func a2aLocalAdmits(configDir, self, fp string) bool {
	if fp == "" {
		return false
	}
	if fp == self {
		return true
	}
	_, ok := identity.AdmittedPeer(configDir, fp)
	return ok
}

func a2aLocalCaller(configDir, self string) func(*http.Request) (string, bool) {
	return func(r *http.Request) (string, bool) {
		certs := peerCerts(r)
		if len(certs) == 0 {
			return "", false
		}
		fp := identity.FingerprintOf(certs[0])
		return fp, a2aLocalAdmits(configDir, self, fp)
	}
}

// a2aLocalVerify is the loopback door's handshake check: the same rule, before any route is reached.
func a2aLocalVerify(configDir, self string) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("no certificate")
		}
		leaf, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return err
		}
		if !a2aLocalAdmits(configDir, self, identity.FingerprintOf(leaf)) {
			return errors.New("this machine has not admitted that key")
		}
		return nil
	}
}

// a2aLoopback competes for the loopback door until ctx ends (D1, "in the daemon, handed over by
// flock").
//
// Every daemon of the account runs this. One holds the lock and serves 127.0.0.1:0; the rest try
// for the lock on a clock and, while they wait, copy the holder's address into their own published
// record. The lock is the kernel's, so a holder that is killed releases it with its last file
// descriptor — no stale-lock heuristics — and the next daemon to try takes over on a new port,
// rewrites fleet-listen.addr, and every record follows within a clock tick.
//
// socket is this daemon's own, for its record; empty when there is no record to keep (a test).
func a2aLoopback(ctx context.Context, configDir, host, socket string, errOut io.Writer) {
	id, err := identity.Load(configDir, host)
	if err != nil {
		fmt.Fprintln(errOut, "magi: no identity for the A2A door:", err)
		return
	}
	lockPath := filepath.Join(configDir, a2aLockFile)
	for {
		try, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		release, lerr := filelock.Acquire(try, lockPath)
		cancel()
		if lerr == nil {
			serr := a2aServeLoopback(ctx, configDir, id, socket, errOut)
			release()
			if serr != nil {
				fmt.Fprintln(errOut, "magi: the A2A loopback door:", serr)
			}
		} else {
			a2aAdvertise(configDir, socket)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a2aClaimEvery):
		}
	}
}

// a2aServeLoopback serves the loopback door while this daemon holds the lock, until ctx ends.
func a2aServeLoopback(ctx context.Context, configDir string, id *identity.Identity, socket string, errOut io.Writer) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	if err := a2aWriteAddr(configDir, addr); err != nil {
		ln.Close()
		return err
	}
	// Removed on the way out, while the lock is still held — so it never names a door nobody
	// holds for longer than a crash takes to be noticed by the next holder, who overwrites it.
	defer os.Remove(filepath.Join(configDir, a2aAddrFile))
	a2aAdvertise(configDir, socket)
	self := id.Fingerprint()
	mux := http.NewServeMux()
	mux.Handle(a2aPath, a2aDoor{configDir: configDir, caller: a2aLocalCaller(configDir, self)})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			Certificates:          []tls.Certificate{id.Cert},
			MinVersion:            tls.VersionTLS13,
			ClientAuth:            tls.RequireAnyClientCert,
			VerifyPeerCertificate: a2aLocalVerify(configDir, self),
		},
	}
	fmt.Fprintf(errOut, "magi: A2A loopback door on %s (pid %d)\n", addr, os.Getpid())
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	select {
	case <-ctx.Done():
		srv.Close()
		<-done
		return nil
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// a2aWriteAddr replaces fleet-listen.addr in one step, so a reader sees the old address or the new.
func a2aWriteAddr(configDir, addr string) error {
	path := filepath.Join(configDir, a2aAddrFile)
	tmp, err := os.CreateTemp(configDir, a2aAddrFile+".*")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(addr + "\n"); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// a2aLoopbackAddr is where the loopback door is, or "" when nobody holds it.
func a2aLoopbackAddr(configDir string) string {
	b, err := os.ReadFile(filepath.Join(configDir, a2aAddrFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// a2aAdvertise writes this companion's A2A URL into its record, from fleet-listen.addr.
func a2aAdvertise(configDir, socket string) {
	if socket == "" {
		return
	}
	url := ""
	if addr := a2aLoopbackAddr(configDir); addr != "" {
		url = "https://" + addr + a2aPath + a2aName(socket)
	}
	if err := daemon.NoteA2A(socket, url); err != nil {
		log.Printf("magi: recording the A2A address: %v", err)
	}
}
