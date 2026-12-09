package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/daemon"
	"github.com/sayaya1090/magi/internal/adapter/fleet"
	"github.com/sayaya1090/magi/internal/adapter/identity"
	"github.com/sayaya1090/magi/internal/adapter/tool/companion"
	"github.com/sayaya1090/magi/internal/core/session"
	"github.com/sayaya1090/magi/internal/port"
)

// Stage 3 of docs/proposals/a2a-companion-delegation-2026-12-08.md: hand_off speaking A2A, against
// the real door of stage 2 and a real companion behind it — the arrival fixture's queue, prompts and
// answers — over both listeners. What the asker's model reads is the thing under test: the receipt,
// the answer the wait is given, a refusal in the companion's own words, and the sentences that say
// which side is too old.

// a2aAsker is the asking side: a hand_off tool whose A2A reach is reachA2A's own lookup, over a
// transport whose connections the test can cut.
type a2aAsker struct {
	tool   companion.Hand
	target fleet.Agent
	net    *cuttable
}

// cuttable dials for real and can drop every connection it made, or refuse to make new ones — a
// link going down mid-stream, the one thing a real door cannot be asked to do.
type cuttable struct {
	mu    sync.Mutex
	conns []net.Conn
	down  bool
	dials int
}

func (c *cuttable) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c.mu.Lock()
	down := c.down
	c.dials++
	c.mu.Unlock()
	if down {
		return nil, errors.New("the link is down")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err == nil {
		c.mu.Lock()
		c.conns = append(c.conns, conn)
		c.mu.Unlock()
	}
	return conn, err
}

// cut drops every open connection, and keeps new ones from being made while down is set.
func (c *cuttable) cut(down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.down = down
	for _, conn := range c.conns {
		conn.Close()
	}
	c.conns = nil
}

func (c *cuttable) up() {
	c.mu.Lock()
	c.down = false
	c.mu.Unlock()
}

func (c *cuttable) dialled() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials
}

// newA2AAsker is hand_off on a machine that can reach w's companion through w's door.
//
// Loopback: the asker is on the companion's own machine and finds the door the way reachA2A does —
// the record's a2a URL, pinned to this machine's key. Remote: the asker is another machine that has
// admitted the server with its address, as `magi fleet admit` writes it, and been admitted back.
func newA2AAsker(t *testing.T, w *a2aWorld, transport string) *a2aAsker {
	t.Helper()
	as := &a2aAsker{net: &cuttable{}}
	var cfg, self, host string
	switch transport {
	case "loopback":
		until(t, "the record to advertise the door", func() bool {
			in, err := daemon.Published(w.sock)
			return err == nil && in.A2A != ""
		})
		in, _ := daemon.Published(w.sock)
		cfg, self, host = w.ar.cfgDir, a2aServerHost, in.Host
	case "remote":
		u, err := url.Parse(w.url)
		if err != nil {
			t.Fatal(err)
		}
		serverID, err := identity.Load(w.ar.cfgDir, a2aServerHost)
		if err != nil {
			t.Fatal(err)
		}
		cfg, self, host = t.TempDir(), "laptop", "buildbox"
		mine, err := identity.Load(cfg, self)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := identity.Admit(w.ar.cfgDir, identity.Peer{Fingerprint: mine.Fingerprint(), Label: self}); err != nil {
			t.Fatal(err)
		}
		if _, err := identity.Admit(cfg, identity.Peer{Fingerprint: serverID.Fingerprint(), Label: host, Addr: u.Host}); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("no transport %q", transport)
	}
	as.target = fleet.Agent{Name: "design", Host: host, Socket: w.sock, Live: true}
	as.tool = companion.Hand{
		Called:  "master",
		Machine: "laptop",
		A2A: func(_ context.Context, host, socket string) (*a2a.Client, error) {
			cl, err := a2aEndpoint(cfg, self, host, socket)
			if cl != nil {
				cl.HTTP.Transport.(*http.Transport).DialContext = as.net.dial
			}
			return cl, err
		},
	}
	return as
}

// hand runs hand_off's crossing and returns what the model reads, and the wait it registered.
func (as *a2aAsker) hand(t *testing.T, request string) (string, bool, *port.Elsewhere) {
	t.Helper()
	var got *port.Elsewhere
	res := as.tool.Across(context.Background(), as.target, request, "I can finish", "- what you found:", false,
		port.ToolEnv{SessionID: session.SessionID("s_master"), Expect: func(e port.Elsewhere) error {
			got = &e
			return nil
		}})
	var said string
	if err := json.Unmarshal(res.Content, &said); err != nil {
		t.Fatalf("the tool result is not text: %s", res.Content)
	}
	if got != nil {
		t.Cleanup(got.Done)
	}
	return said, res.IsError, got
}

// answered waits for the wait to be given an answer, the way the engine reads it: on a nudge.
func answered(t *testing.T, e *port.Elsewhere) string {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		if a, ok := e.Answer(); ok {
			return a
		}
		if _, over := e.Probe(); over {
			news, _ := e.Probe()
			t.Fatalf("the wait ended without an answer: %s", news)
		}
		select {
		case <-e.Ready:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatal("no answer reached the wait")
		}
	}
}

func TestHandOffOverA2A(t *testing.T) {
	for _, tr := range a2aTransports {
		t.Run(tr, func(t *testing.T) {
			t.Run("taken-and-followed-to-the-answer", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				as := newA2AAsker(t, w, tr)
				said, isErr, e := as.hand(t, "name the tokens")
				if isErr || e == nil {
					t.Fatalf("not handed over: %s", said)
				}
				if !strings.Contains(said, "Its receipt is "+e.Session) || e.Session == "" {
					t.Fatalf("the receipt the model reads is not the task's: %q vs %q", said, e.Session)
				}
				w.started(t, 1)
				if p := w.ar.prompts()[0]; !strings.Contains(p, "name the tokens") || !strings.Contains(p, "master") {
					t.Fatalf("the request did not arrive intact and labelled: %q", p)
				}
				w.ar.finishes(w.ar.side("s_design"), "the tokens are named")
				if a := answered(t, e); a != "the tokens are named" {
					t.Fatalf("the wait was given %q", a)
				}
			})

			t.Run("a-dropped-stream-is-picked-back-up", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				as := newA2AAsker(t, w, tr)
				said, isErr, e := as.hand(t, "run the build")
				if isErr {
					t.Fatalf("not handed over: %s", said)
				}
				w.started(t, 1)
				before := as.net.dialled()
				as.net.cut(false) // the link drops mid-work; the door and the companion are still there
				until(t, "SubscribeToTask to reconnect", func() bool { return as.net.dialled() > before })
				if _, over := e.Probe(); over {
					t.Fatal("a dropped link ended the wait")
				}
				w.ar.finishes(w.ar.side("s_design"), "the build is green")
				if a := answered(t, e); a != "the build is green" {
					t.Fatalf("after resubscribing the wait was given %q", a)
				}
			})

			t.Run("work-that-ended-while-the-link-was-down-is-read-with-GetTask", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				as := newA2AAsker(t, w, tr)
				said, isErr, e := as.hand(t, "draw the chart")
				if isErr {
					t.Fatalf("not handed over: %s", said)
				}
				w.started(t, 1)
				as.net.cut(true) // down, and staying down while the work finishes
				w.ar.finishes(w.ar.side("s_design"), "chart drawn")
				time.Sleep(300 * time.Millisecond)
				if _, ok := e.Answer(); ok {
					t.Fatal("an answer arrived over a link that was down")
				}
				as.net.up()
				// The door refuses to subscribe to ended work (spec 3.1.6), so the only way this answer
				// can arrive is GetTask.
				if a := answered(t, e); a != "chart drawn" {
					t.Fatalf("work that ended while the link was down came back as %q", a)
				}
			})

			t.Run("a-refusal-comes-back-in-the-companions-words", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				as := newA2AAsker(t, w, tr)
				w.ar.work.setBusy("the-person-is-working")
				for i := 0; i < maxWaiting; i++ {
					sentTask(t, w.owner.call(t, w.url, a2a.MethodSendMessage, handFor(fmt.Sprint("asker", i), "fill", true)))
				}
				full := w.owner.call(t, w.url, a2a.MethodSendMessage, handFor("late", "one too many", true))
				wantError(t, "a full companion", full, -32004, "MAGI_COMPANION_REFUSED")
				said, isErr, e := as.hand(t, "and one more")
				if !isErr || e != nil {
					t.Fatalf("a full companion took the work: %s", said)
				}
				if said != full.Error.Message {
					t.Fatalf("the refusal was reworded:\n got %q\nwant %q", said, full.Error.Message)
				}
			})

			t.Run("a-companion-that-has-not-restarted-is-named", func(t *testing.T) {
				w := newA2AWorld(t, tr)
				as := newA2AAsker(t, w, tr)
				daemon.OpenRelay(false) // what a companion still running an older magi answers
				dials := 0
				said, isErr, e := as.hand(t, "anything")
				dials = as.net.dialled()
				if !isErr || e != nil || !strings.Contains(said, "Restart design") || !strings.Contains(said, "not retried") {
					t.Fatalf("a companion behind a newer door was not named for a restart: %s", said)
				}
				time.Sleep(200 * time.Millisecond)
				if as.net.dialled() != dials {
					t.Fatal("it was retried")
				}
			})
		})
	}
}

// §5.2, new against old: a door with no /a2a answers 404, and the asker says which side is behind
// instead of falling back or trying again. The "old" door here is a TLS server with the fleet
// door's mTLS and no routes at all, which is the 404 a magi from before A2A gives.
func TestHandOffToADoorWithoutA2ASaysUpgradeAndDoesNotRetry(t *testing.T) {
	ar := newArrival(t)
	ar.publish("design", "s_design")
	serverID, err := identity.Load(ar.cfgDir, a2aServerHost)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The door of a magi from before A2A: the same mTLS, and no /a2a route, so every path under it
	// is the 404 such a door gives.
	older := &http.Server{Handler: http.NotFoundHandler(), TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{serverID.Cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert}}
	go func() { _ = older.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { older.Close() })

	cfg := t.TempDir()
	mine, err := identity.Load(cfg, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identity.Admit(ar.cfgDir, identity.Peer{Fingerprint: mine.Fingerprint(), Label: "laptop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := identity.Admit(cfg, identity.Peer{Fingerprint: serverID.Fingerprint(), Label: "buildbox", Addr: ln.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	sock := ar.cfgDir + "/" + a2aCompanionN + ".sock"
	netw := &cuttable{}
	tool := companion.Hand{
		Called: "master", Machine: "laptop",
		A2A: func(_ context.Context, host, socket string) (*a2a.Client, error) {
			cl, err := a2aEndpoint(cfg, "laptop", host, socket)
			if cl != nil {
				cl.HTTP.Transport.(*http.Transport).DialContext = netw.dial
			}
			return cl, err
		},
	}
	res := tool.Across(context.Background(), fleet.Agent{Name: "design", Host: "buildbox", Socket: sock, Live: true},
		"anything", "so", "- what:", false, port.ToolEnv{Expect: func(port.Elsewhere) error {
			t.Error("a wait was registered for work nobody took")
			return nil
		}})
	var said string
	_ = json.Unmarshal(res.Content, &said)
	if !res.IsError || !strings.Contains(said, "no /a2a path") || !strings.Contains(said, "Upgrade magi on buildbox") {
		t.Fatalf("a door with no /a2a: %s", said)
	}
	if n := len(ar.prompts()); n != 0 {
		t.Fatalf("the work ran anyway (%d prompts)", n)
	}
	dials := netw.dialled()
	time.Sleep(200 * time.Millisecond)
	if netw.dialled() != dials {
		t.Fatal("it was retried")
	}
}

// Nothing advertises a door and no admitted machine has an address: no endpoint, and since the
// cutover no older way to take instead, so hand_off says which side has to change and sends nothing
// (§5.2): a companion here is told to upgrade and restart, one elsewhere to open --fleet-listen.
func TestWithNoAdvertisedDoorHandOffSaysWhatIsMissingAndSendsNothing(t *testing.T) {
	ar := newArrival(t)
	ar.publish("design", "s_design")
	sock := ar.cfgDir + "/" + a2aCompanionN + ".sock"
	in, err := daemon.Published(sock)
	if err != nil {
		t.Fatal(err)
	}
	if cl, err := a2aEndpoint(ar.cfgDir, a2aServerHost, in.Host, sock); cl != nil || err != nil {
		t.Fatalf("with no door anywhere: %v, %v", cl, err)
	}
	if cl, err := a2aEndpoint(ar.cfgDir, a2aServerHost, "far-away", "/x/daemon-y.sock"); cl != nil || err != nil {
		t.Fatalf("a machine admitted with no address: %v, %v", cl, err)
	}
	tool := companion.Hand{Called: "master", Machine: in.Host,
		A2A: func(_ context.Context, host, socket string) (*a2a.Client, error) {
			return a2aEndpoint(ar.cfgDir, a2aServerHost, host, socket)
		}}
	for _, c := range []struct {
		target fleet.Agent
		want   string
	}{
		{fleet.Agent{Name: "design", Host: in.Host, Socket: sock, Live: true}, "has no A2A door"},
		{fleet.Agent{Name: "design", Host: "far-away", Socket: "/x/daemon-y.sock", Live: true}, "magi --fleet-listen"},
	} {
		res := tool.Across(context.Background(), c.target, "anything", "so", "- what:", false,
			port.ToolEnv{Expect: func(port.Elsewhere) error {
				t.Error("a wait was registered for work nobody took")
				return nil
			}})
		var said string
		_ = json.Unmarshal(res.Content, &said)
		if !res.IsError || !strings.Contains(said, c.want) || !strings.Contains(said, "Nothing was sent") {
			t.Errorf("%s on %s: %s", c.target.Name, c.target.Host, said)
		}
	}
	if n := len(ar.prompts()); n != 0 {
		t.Fatalf("the work ran anyway (%d prompts)", n)
	}
}
