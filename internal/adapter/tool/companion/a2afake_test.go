package companion_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/tool/companion"
)

// fakeDoor is an A2A door for these tests: the a2a package converters in front of the fake engines
// the team starts, over real TLS, on one endpoint per companion socket.
//
// Since the cutover (stage 4 of docs/proposals/a2a-companion-delegation-2026-12-08.md) A2A is the
// only way hand_off reaches anybody, beside or across a machine, so the tests that used to dial the
// daemon socket now go through this. It answers the three calls hand_off makes the way the real
// relay does (cmd/magi/a2arelay.go): SendStreamingMessage takes the work and follows it,
// SubscribeToTask refuses an ended task and an unknown one, GetTask says how it stands. The door
// itself is tested against the real relay in cmd/magi (a2ahand_test.go); what is tested here is
// what hand_off does with what a door says.
type fakeDoor struct {
	t    *testing.T
	srv  *httptest.Server
	cert tls.Certificate
	fp   string

	mu     sync.Mutex
	behind map[string]daemon.Engine // socket to engine
	gone   map[string]bool          // sockets whose companion is no longer behind the door
	hosts  []string
	socks  []string
	broken error         // every reach fails, as a machine that cannot be reached
	down   chan struct{} // closed while the door drops every connection
	cuts   int           // streams still to be closed with nothing said
	noDoor bool          // reach finds no endpoint advertised
	stop   chan struct{} // closed at cleanup: open streams end, or Close would wait on them
}

func newFakeDoor(t *testing.T) *fakeDoor {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDoor{t: t, behind: map[string]daemon.Engine{}, gone: map[string]bool{}, stop: make(chan struct{}),
		cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}
	d.fp = fingerprintOf(leaf)
	d.srv = httptest.NewUnstartedServer(http.HandlerFunc(d.serve))
	d.srv.TLS = &tls.Config{Certificates: []tls.Certificate{d.cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert}
	d.srv.StartTLS()
	// A stream for work that never ends is held open until the wait lets go of it, and a test that
	// never lets go would leave Close waiting on the handler for ever.
	t.Cleanup(func() { close(d.stop); d.srv.CloseClientConnections(); d.srv.Close() })
	return d
}

func fingerprintOf(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return "SHA256:" + hex.EncodeToString(sum[:])
}

// put stands eng behind the door under socket.
func (d *fakeDoor) put(socket string, eng daemon.Engine) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.behind[socket] = eng
}

// empties takes the companion away from behind the door: the door still answers, and says nobody
// there can take work. A restarted companion still on an older build is what makes a real door say it.
func (d *fakeDoor) empties(socket string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gone[socket] = true
}

// breaks makes every later reach fail and drops every open stream, as a link that went down.
func (d *fakeDoor) breaks(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.broken = err
	if d.down == nil {
		d.down = make(chan struct{})
		close(d.down)
	}
}

// cutsNext closes the next n streams after their first event, with nothing more said.
func (d *fakeDoor) cutsNext(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cuts = n
}

func (d *fakeDoor) asked() (hosts, socks []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.hosts...), append([]string(nil), d.socks...)
}

// reach is the ReachA2A production passes hand_off, aimed at this door.
func (d *fakeDoor) reach() companion.ReachA2A {
	return func(_ context.Context, host, socket string) (*a2a.Client, error) {
		d.mu.Lock()
		d.hosts, d.socks = append(d.hosts, host), append(d.socks, socket)
		broken, none := d.broken, d.noDoor
		d.mu.Unlock()
		if broken != nil {
			return nil, broken
		}
		if none {
			return nil, nil
		}
		return a2a.NewClient(d.srv.URL+"/a2a/c?sock="+url.QueryEscape(socket), d.cert, d.fp, fingerprintOf), nil
	}
}

// taker is the part of an engine a door hands work to.
type taker interface {
	Hand(ctx context.Context, label, request string, looking bool) (string, error)
	Handed(ctx context.Context, receipt string) (daemon.Handover, error)
}

func (d *fakeDoor) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	down := d.down
	sock := r.URL.Query().Get("sock")
	eng, gone := d.behind[sock], d.gone[sock]
	d.mu.Unlock()
	if down != nil {
		panic(http.ErrAbortHandler)
	}
	var call a2a.Request
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h, ok := eng.(taker)
	if !ok || gone {
		d.answer(w, a2a.Fail(call.ID, a2a.NeedsRestart(sock)))
		return
	}
	ctx := r.Context()
	switch call.Method {
	case a2a.MethodSendStreamingMessage:
		hand, aerr := a2a.ReadSendMessage(call.Params, a2a.Activated(r.Header.Values(a2a.HeaderExtensions)...))
		if aerr != nil {
			d.answer(w, a2a.Fail(call.ID, aerr))
			return
		}
		receipt, err := h.Hand(ctx, hand.Label, hand.Text, hand.Looking)
		if err != nil {
			d.answer(w, a2a.Fail(call.ID, a2a.Refused(err.Error())))
			return
		}
		d.follow(w, r, call.ID, h, receipt)
	case a2a.MethodSubscribeToTask, a2a.MethodGetTask:
		var p a2a.TaskIDRequest
		_ = json.Unmarshal(call.Params, &p)
		hv, err := h.Handed(ctx, p.ID)
		if err != nil {
			d.answer(w, a2a.Fail(call.ID, a2a.NewError(a2a.TaskNotFound, "no task "+p.ID+" here", nil)))
			return
		}
		prog := a2a.Progress{Handover: hv}
		if call.Method == a2a.MethodGetTask {
			d.answer(w, a2a.Answer(call.ID, a2a.TaskOf(ref(p.ID), prog, time.Now())))
			return
		}
		if serr := a2a.CanSubscribe(prog); serr != nil {
			d.answer(w, a2a.Fail(call.ID, serr))
			return
		}
		d.follow(w, r, call.ID, h, p.ID)
	default:
		d.answer(w, a2a.Fail(call.ID, a2a.UnknownMethod(call.Method)))
	}
}

func ref(receipt string) a2a.Ref { return a2a.Ref{TaskID: receipt, ContextID: receipt} }

func (d *fakeDoor) answer(w http.ResponseWriter, resp a2a.Response) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// follow streams the work as the real relay does: the task first, then each change, ending on a
// terminal state. A receipt the engine no longer knows ends the stream with nothing said, which is
// what a companion that restarted leaves behind; the resubscribe after it is told TaskNotFound.
func (d *fakeDoor) follow(w http.ResponseWriter, r *http.Request, id json.RawMessage, h taker, receipt string) {
	w.Header().Set("Content-Type", a2a.EventStreamType)
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	f := a2a.NewFollow(ref(receipt))
	for said := 0; ; {
		hv, err := h.Handed(r.Context(), receipt)
		if err != nil {
			return
		}
		for _, ev := range f.Next(a2a.Progress{Handover: hv}, time.Now()) {
			if a2a.WriteEvent(w, id, ev) != nil {
				return
			}
			said++
		}
		if fl != nil {
			fl.Flush()
		}
		if f.Ended() {
			return
		}
		d.mu.Lock()
		// A companion taken from behind the door ends its stream with nothing said; so does a cut.
		gone := d.gone[r.URL.Query().Get("sock")]
		cut := !gone && said > 0 && d.cuts > 0
		if cut {
			d.cuts--
		}
		down := d.down
		d.mu.Unlock()
		if gone || cut {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-d.stop:
			return
		case <-down:
			panic(http.ErrAbortHandler)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
