package a2a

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
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/sayaya1090/magi/internal/adapter/daemon"
)

// Client is the asking side of the binding: one companion's endpoint, reached over mTLS with the
// other side pinned by fingerprint (D2).
//
// It speaks the three operations an asker needs (stage 3 of the proposal): SendStreamingMessage to
// hand work over and follow it in one call, SubscribeToTask to pick a dropped stream back up (its
// first event is the task as it stands, so nothing said in the gap is lost), and GetTask for the
// one case a subscription cannot serve — work that has already ended.
type Client struct {
	// URL is the companion's endpoint: https://<addr>/a2a/<companion>.
	URL  string
	HTTP *http.Client
}

// NewClient is a client presenting cert and accepting only a server whose key has fingerprint
// serverFP (identity's "SHA256:…" form). fingerprintOf computes that form from a certificate; it is
// passed in rather than imported so that this package does not learn where identities live.
func NewClient(url string, cert tls.Certificate, serverFP string, fingerprintOf func(*x509.Certificate) string) *Client {
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		// A self-signed certificate has no name worth checking: Go's verification is replaced by the
		// fingerprint comparison below, not dropped.
		InsecureSkipVerify: true, //nolint:gosec // pinned by fingerprint below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the companion's door presented no certificate")
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			if got := fingerprintOf(leaf); got != serverFP {
				return fmt.Errorf("the door at %s is %s, not the %s this machine admitted", url, got, serverFP)
			}
			return nil
		},
	}
	// No client-level Timeout: it would bound a stream, which lasts as long as the work does. The
	// caller's context is the bound.
	return &Client{URL: url, HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}}
}

// Close lets go of idle connections.
func (c *Client) Close() {
	if t, ok := c.HTTP.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
}

// ErrOldDoor is a door that has no /a2a path: an HTTP 404 from a magi older than A2A (§5.2).
var ErrOldDoor = errors.New("the door has no A2A path")

var callIDs atomic.Int64

// post sends one call and returns the open response, or the JSON-RPC error a door answered with
// instead of a stream.
func (c *Client) post(ctx context.Context, method string, params any) (*http.Response, error) {
	return c.postWith(ctx, method, params, ExtensionsHeader())
}

// postWith is post with the A2A-Extensions value given: magi/capabilityCall activates the capability
// extension that defines it, where the task methods activate looking.
func (c *Client) postWith(ctx context.Context, method string, params any, extensions string) (*http.Response, error) {
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := json.RawMessage(fmt.Sprint(callIDs.Add(1)))
	body, err := json.Marshal(Request{JSONRPC: JSONRPCVersion, ID: id, Method: method, Params: p})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", EventStreamType+", application/json")
	req.Header.Set(HeaderVersion, ProtocolVersion)
	// Every call, not only SendMessage: the door checks the looking extension on all six methods a
	// companion answers (stage 2 memo), so a call without it is refused before it is read.
	req.Header.Set(HeaderExtensions, extensions)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrOldDoor
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), EventStreamType) {
		return resp, nil
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	var r rawResponse
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s answered %s with something that is not JSON-RPC: %.200s", method, resp.Status, b)
	}
	if r.Error != nil {
		return nil, r.Error
	}
	// A one-shot answer to a call that could have streamed. Carried in a body of one event so that
	// both shapes read the same.
	resp.Body = io.NopCloser(bytes.NewReader(append(append([]byte("data: "), b...), '\n', '\n')))
	return resp, nil
}

// rawResponse is a JSON-RPC response as a client reads it: the result left for the caller.
type rawResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

// Send hands h over with SendStreamingMessage: taken and followed in one call.
func (c *Client) Send(ctx context.Context, h Hand, messageID string) (*Stream, error) {
	h.ReturnImmediately = false
	resp, err := c.post(ctx, MethodSendStreamingMessage, SendMessageOf(h, messageID))
	if err != nil {
		return nil, err
	}
	return newStream(resp), nil
}

// Subscribe picks up the stream of a task already handed over. Its first event is the task as it
// stands (spec 3.1.6).
func (c *Client) Subscribe(ctx context.Context, taskID string) (*Stream, error) {
	resp, err := c.post(ctx, MethodSubscribeToTask, TaskIDRequest{ID: taskID})
	if err != nil {
		return nil, err
	}
	return newStream(resp), nil
}

// Get is the task as it stands.
func (c *Client) Get(ctx context.Context, taskID string) (Task, error) {
	resp, err := c.post(ctx, MethodGetTask, TaskIDRequest{ID: taskID})
	if err != nil {
		return Task{}, err
	}
	s := newStream(resp)
	defer s.Close()
	r, err := s.next()
	if err != nil {
		return Task{}, err
	}
	var t Task
	if err := json.Unmarshal(r.Result, &t); err != nil || t.ID == "" {
		return Task{}, fmt.Errorf("GetTask answered no task: %.200s", r.Result)
	}
	return t, nil
}

// Stream is an SSE response read one event at a time, as the door flushes them.
//
// ReadEvents reads a whole body; a stream lasts as long as the work, so it is read here line by line.
type Stream struct {
	body io.ReadCloser
	sc   *bufio.Scanner
}

func newStream(resp *http.Response) *Stream {
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	return &Stream{body: resp.Body, sc: sc}
}

// Close ends the stream from this side.
func (s *Stream) Close() error { return s.body.Close() }

func (s *Stream) next() (rawResponse, error) {
	var data []string
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case line == "":
			if len(data) == 0 {
				continue
			}
			var r rawResponse
			if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &r); err != nil {
				return rawResponse{}, fmt.Errorf("a stream event that is not JSON-RPC: %w", err)
			}
			if r.Error != nil {
				return rawResponse{}, r.Error
			}
			return r, nil
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := s.sc.Err(); err != nil {
		return rawResponse{}, err
	}
	return rawResponse{}, io.EOF
}

// Next is the stream's next event. io.EOF is a stream the door closed — which, before a terminal
// state, is a link that dropped and not work that finished.
func (s *Stream) Next() (StreamResponse, error) {
	r, err := s.next()
	if err != nil {
		return StreamResponse{}, err
	}
	var ev StreamResponse
	if err := json.Unmarshal(r.Result, &ev); err != nil {
		return StreamResponse{}, fmt.Errorf("a stream event that is not a StreamResponse: %w", err)
	}
	return ev, nil
}

// Seen is what an asker has heard about one task, folded from the events of its streams back into
// the shape the wait already reads (daemon.Handover). It is the inverse of TaskOf and Follow.
type Seen struct {
	TaskID string
	State  TaskState
	News   string
	Answer string
	has    bool // an answer artifact arrived
}

// Task takes in a whole task: a stream's first event, or GetTask.
func (s *Seen) Task(t Task) {
	s.TaskID = t.ID
	s.status(t.Status)
	for _, a := range t.Artifacts {
		s.artifact(a)
	}
}

// Event takes in one stream event.
func (s *Seen) Event(ev StreamResponse) {
	switch {
	case ev.Task != nil:
		s.Task(*ev.Task)
	case ev.ArtifactUpdate != nil:
		s.artifact(ev.ArtifactUpdate.Artifact)
	case ev.StatusUpdate != nil:
		s.status(ev.StatusUpdate.Status)
	}
}

func (s *Seen) status(st TaskStatus) {
	s.State = st.State
	s.News = ""
	if st.Message != nil {
		s.News = textOf(st.Message.Parts)
	}
}

func (s *Seen) artifact(a Artifact) {
	if a.Name == AnswerArtifactName {
		s.Answer, s.has = textOf(a.Parts), true
	}
}

func textOf(parts []Part) string {
	var out []string
	for _, p := range parts {
		if p.Text != nil {
			out = append(out, *p.Text)
		}
	}
	return strings.Join(out, "\n")
}

// Ended says the task reached a terminal state.
func (s *Seen) Ended() bool { return Terminal(s.State) }

// Handover is what has been heard, as the wait reads it.
func (s *Seen) Handover() daemon.Handover {
	switch s.State {
	case StateCompleted:
		return daemon.Handover{Done: true, Answer: s.Answer}
	case StateFailed, StateRejected:
		return daemon.Handover{Over: true, News: s.News}
	case StateCanceled:
		news := s.News
		if news == "" {
			news = "the work was taken off their queue before it started. Nothing will come back."
		}
		return daemon.Handover{Over: true, News: news}
	}
	return daemon.Handover{News: s.News}
}

// Is reports whether err is the A2A error of kind k: same code and same ErrorInfo reason, the pair
// that tells kinds apart (TestErrorKindsAreDistinct).
func Is(err error, k Kind) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == k.Code() && e.Reason() == k.Reason()
}

// Explain is the sentence an asker shows for an error from a companion's door, or "" when the error
// is not one the binding gives words for (a dropped link, a refused handshake).
//
// D4 and D5, from the new side of §5.2: a refusal is the companion's own sentence, untouched; a door
// too old to have /a2a, a door that sees an old method, and a door in front of a companion that has
// not restarted each say which side is behind and what to do. None of them is worth retrying.
func Explain(err error, who, host string) string {
	var e *Error
	switch {
	case errors.Is(err, ErrOldDoor):
		return fmt.Sprintf("%s answered, but its door has no /a2a path: its magi is older than A2A, "+
			"so work cannot be handed to %s. Upgrade magi on %s — this was not retried", host, who, host)
	case !errors.As(err, &e):
		return ""
	case Is(err, CompanionRefused):
		return e.Message
	case Is(err, UpgradeRequired):
		return fmt.Sprintf("%s and this machine run magi versions that do not hand work to each other "+
			"(%s). Upgrade magi so both are the same version — this was not retried", host, e.Message)
	case Is(err, RestartRequired):
		return fmt.Sprintf("%s is running a magi older than the door in front of it on %s, and cannot take "+
			"work this way until it is restarted. Restart %s — this was not retried (%s)", who, host, who, e.Message)
	}
	return ""
}
