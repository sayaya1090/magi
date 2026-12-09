package a2a

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// The A2A goldens are the delegation wire's contract (the proposal's section 5.1, and its 4.5: the
// successor of wire_invariant_test.go's additive-only rule for this wire).
//
// Compared by meaning, not bytes: field order and whitespace are free, and a field that disappears,
// is renamed or changes value fails. While A2A-Version is 1.0 a change here is a change on the wire,
// so regenerating is a decision — read the diff of testdata/ as you would a protocol change:
//
//	MAGI_GOLDEN_UPDATE=1 go test ./internal/adapter/a2a/ -run Golden
//
// Every value below comes from the functions the door and the clients will use, never written by
// hand here, so the golden pins what the code says and not what this file hopes it says.

const goldenDir = "testdata"

// exchange is one golden: a request as it goes on the wire, and what comes back — one response or
// a stream of events.
type exchange struct {
	Headers  map[string]string `json:"headers,omitempty"`
	Request  any               `json:"request,omitempty"`
	Response any               `json:"response,omitempty"`
	Events   []any             `json:"events,omitempty"`
}

var requestHeaders = map[string]string{HeaderVersion: ProtocolVersion, HeaderExtensions: ExtensionsHeader()}

func rpc(id int, method string, params any) Request {
	b, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	return Request{JSONRPC: JSONRPCVersion, ID: rawID(id), Method: method, Params: b}
}

func rawID(id int) json.RawMessage { return json.RawMessage(fmt.Sprint(id)) }

// stream writes events as the door will — SSE — and reads them back as a client will, so the
// golden holds what crossed and not what was meant to.
func stream(t *testing.T, id int, events []StreamResponse) []any {
	t.Helper()
	var buf bytes.Buffer
	for _, ev := range events {
		if err := WriteEvent(&buf, rawID(id), ev); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := ReadEvents(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != len(events) {
		t.Fatalf("%d events written, %d read back", len(events), len(raw))
	}
	out := make([]any, len(raw))
	for i, r := range raw {
		if err := json.Unmarshal(r, &out[i]); err != nil {
			t.Fatalf("event %d is not JSON: %v", i, err)
		}
	}
	return out
}

func mustNil(t *testing.T, what string, err *Error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func mustErr(t *testing.T, what string, err *Error) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", what)
	}
	return err
}

func goldens(t *testing.T) map[string]any {
	t.Helper()
	get := TaskIDRequest{ID: ref.TaskID}
	g := map[string]any{}

	// SendMessage, both modes. The receiving side reads the request it is golden for, so a request
	// shape the door would refuse cannot be pinned here.
	immediate := SendMessageOf(Hand{Label: "alice@laptop", Text: "is the build green?", Looking: true, ReturnImmediately: true}, "msg-1")
	blocking := SendMessageOf(Hand{Label: "alice@laptop", Text: "fix the flaky test in internal/x"}, "msg-2")
	for name, req := range map[string]SendMessageRequest{"immediate": immediate, "blocking": blocking} {
		b, _ := json.Marshal(req)
		if _, err := ReadSendMessage(b, Activated(requestHeaders[HeaderExtensions])); err != nil {
			t.Fatalf("the %s SendMessage golden is a request the door refuses: %v", name, err)
		}
	}
	// returnImmediately: answered at once with the work as it stands — here, waiting in the queue.
	g["send_message_return_immediately"] = exchange{
		Headers: requestHeaders, Request: rpc(1, MethodSendMessage, immediate),
		Response: Answer(rawID(1), SendMessageResponse{Task: ptr(TaskOf(ref, queued, at))}),
	}
	// Blocking (the default): answered when the work has ended.
	g["send_message_blocking"] = exchange{
		Headers: requestHeaders, Request: rpc(2, MethodSendMessage, blocking),
		Response: Answer(rawID(2), SendMessageResponse{Task: ptr(TaskOf(ref, done, at))}),
	}

	// GetTask, the five states magi produces.
	for _, c := range []struct {
		name string
		p    Progress
	}{
		{"submitted", queued}, {"working", blocked}, {"completed", done}, {"failed", over}, {"canceled", cancel},
	} {
		g["get_task_"+c.name] = exchange{
			Headers: map[string]string{HeaderVersion: ProtocolVersion}, Request: rpc(3, MethodGetTask, get),
			Response: Answer(rawID(3), TaskOf(ref, c.p, at)),
		}
	}

	// SubscribeToTask: the snapshot — the zero state a companion's Watch never sends — then the
	// updates, then the end.
	mustNil(t, "subscribing to working work", CanSubscribe(zero))
	f := NewFollow(ref)
	events := []StreamResponse{f.Open(zero, at)}
	for _, p := range []Progress{blocked, zero, done} {
		events = append(events, f.Next(p, at)...)
	}
	if !f.Ended() {
		t.Fatal("the subscribe golden's stream did not end")
	}
	g["subscribe_to_task"] = exchange{
		Headers: map[string]string{HeaderVersion: ProtocolVersion}, Request: rpc(4, MethodSubscribeToTask, TaskIDRequest{ID: ref.TaskID}),
		Events: stream(t, 4, events),
	}

	// CancelTask: queued work comes off the queue; started work is not cancelable (D8).
	mustNil(t, "canceling queued work", CanCancel(queued))
	g["cancel_task_success"] = exchange{
		Headers: map[string]string{HeaderVersion: ProtocolVersion}, Request: rpc(5, MethodCancelTask, TaskIDRequest{ID: ref.TaskID}),
		Response: Answer(rawID(5), TaskOf(ref, cancel, at)),
	}
	g["cancel_task_not_cancelable"] = exchange{
		Headers: map[string]string{HeaderVersion: ProtocolVersion}, Request: rpc(6, MethodCancelTask, TaskIDRequest{ID: ref.TaskID}),
		Response: Fail(rawID(6), mustErr(t, "canceling started work", CanCancel(blocked))),
	}

	// One of each error kind, from the function that produces it wherever one exists.
	params := func(mut func(*SendMessageRequest)) json.RawMessage {
		r := SendMessageOf(Hand{Text: "x"}, "msg-3")
		mut(&r)
		b, _ := json.Marshal(r)
		return b
	}
	read := func(p json.RawMessage, act map[string]bool) *Error { _, err := ReadSendMessage(p, act); return err }
	on := Activated(LookingExtension)
	errs := map[string]*Error{
		"JSONParseError":      NewError(ParseError, "Invalid JSON payload", nil),
		"InvalidRequestError": NewError(InvalidRequest, "Request payload validation error", nil),
		"MethodNotFoundError": UnknownMethod("tasks/search"),
		"InvalidParamsError":  read(params(func(r *SendMessageRequest) { r.Message.MessageID = "" }), on),
		"InternalError":       NewError(InternalError, "Internal error", nil),

		"TaskNotFoundError": NewError(TaskNotFound, "no handover here with that receipt — it was never made "+
			"here, or this companion has restarted since, or it has expired", map[string]string{"taskId": "r-404"}),
		"TaskNotCancelableError":            CanCancel(done),
		"PushNotificationNotSupportedError": NewError(PushNotificationNotSupported, "this companion does not send push notifications — subscribe or poll", nil),
		"UnsupportedOperationError":         CanSubscribe(done),
		"ContentTypeNotSupportedError": read(params(func(r *SendMessageRequest) {
			r.Message.Parts = []Part{{URL: "https://example.com/a.png", MediaType: "image/png"}}
		}), on),
		"InvalidAgentResponseError":           NewError(InvalidAgentResponse, "the companion answered with something that is not a task", nil),
		"ExtendedAgentCardNotConfiguredError": NewError(ExtendedAgentCardNotConfigured, "this companion has no extended agent card", nil),
		"ExtensionSupportRequiredError":       read(params(func(*SendMessageRequest) {}), nil),
		"VersionNotSupportedError":            CheckVersion(""),

		// D5: a refusal in the companion's own words (cmd/magi/hand.go, the queue-full refusal).
		"MagiCompanionRefused": Refused("this companion already has 4 pieces of work waiting and does one at a " +
			"time. Ask somebody else — a queue this long is not an answer coming later, it is an answer " +
			"that would come too late to be one"),
		// D4: an older magi's method arriving as JSON-RPC, and a new door before an old daemon.
		"MagiUpgradeRequired": UnknownMethod("hand"),
		"MagiRestartRequired": NeedsRestart("ppt"),
	}
	all := map[string]any{}
	for _, k := range Kinds() {
		e, ok := errs[k.Name()]
		if !ok || e == nil {
			t.Fatalf("no golden error for %s", k.Name())
		}
		if e.Code != k.Code() || e.Reason() != k.Reason() {
			t.Fatalf("the %s golden is a %d/%q error, not a %s", k.Name(), e.Code, e.Reason(), k.Name())
		}
		all[k.Name()] = Fail(rawID(7), e)
	}
	if len(all) != len(errs) {
		t.Fatalf("%d golden errors for %d kinds", len(errs), len(all))
	}
	// D7: the card a door gives an admitted caller, and the published operations over magi/capabilityCall.
	contract := json.RawMessage(`{"version":1,"tasks":[],"access":[],"purpose":"screens","operations":[{"id":"read-doc","description":"read a document","kind":"read_file","root":"docs","readOnly":true,"inputSchema":{"type":"object"}}]}`)
	card, cerr := CardOf("design", "screens", "https://127.0.0.1:1234/a2a/design", "v1.2.3",
		[]AgentSkill{{ID: "read-doc", Name: "read-doc", Description: "read a document", Tags: []string{"companion-operation", "read_file", "read-only"}}},
		contract)
	if cerr != nil {
		t.Fatal(cerr)
	}
	g["get_extended_agent_card"] = exchange{
		Headers: requestHeaders, Request: rpc(20, MethodGetExtendedAgentCard, map[string]any{}),
		Response: Answer(rawID(20), card),
	}
	callHeaders := map[string]string{HeaderVersion: ProtocolVersion, HeaderExtensions: CapabilityExtension}
	call := CapabilityCallRequest{ID: "read-doc", Arguments: json.RawMessage(`{"path":"README.md"}`)}
	_, rerr := ReadCapabilityCall(mustJSON(t, call))
	mustNil(t, "capability call", rerr)
	g["capability_call"] = exchange{
		Headers: callHeaders, Request: rpc(21, MethodCapabilityCall, call),
		Response: Answer(rawID(21), CapabilityCallResult{Content: json.RawMessage(`"# README"`)}),
	}
	_, missing := ReadCapabilityCall(json.RawMessage(`{"arguments":{}}`))
	g["capability_call_errors"] = map[string]any{
		"extensionRequired": Fail(rawID(22), NewError(ExtensionSupportRequired,
			MethodCapabilityCall+" is defined by "+CapabilityExtension+" \u2014 activate it in "+HeaderExtensions,
			map[string]string{"extension": CapabilityExtension})),
		"invalidParams":     Fail(rawID(23), mustErr(t, "missing id", missing)),
		"refused":           Fail(rawID(24), Refused(`operation "write-doc" is not published`)),
		"cardNotConfigured": Fail(rawID(25), NewError(ExtendedAgentCardNotConfigured, "this companion publishes no operations: no policy", nil)),
	}
	g["errors"] = all

	// The binding itself: what an Agent Card declares and what a client must send. Section 5.3 (c)
	// of the proposal is this table.
	table := []map[string]any{}
	for _, k := range Kinds() {
		row := map[string]any{"name": k.Name(), "code": k.Code()}
		if k.Reason() != "" {
			row["reason"] = k.Reason()
			row["domain"] = kinds[k].domain
		}
		table = append(table, row)
	}
	g["binding"] = map[string]any{
		"protocolBinding":   ProtocolBinding,
		"protocolVersion":   ProtocolVersion,
		"headers":           []string{HeaderVersion, HeaderExtensions},
		"streamContentType": EventStreamType,
		"methods": []string{MethodSendMessage, MethodSendStreamingMessage, MethodGetTask, MethodListTasks,
			MethodCancelTask, MethodSubscribeToTask, MethodGetExtendedAgentCard},
		"extensions": map[string]any{
			"looking":    map[string]any{"uri": LookingExtension, "required": true},
			"capability": map[string]any{"uri": CapabilityExtension, "method": MethodCapabilityCall},
		},
		"labelKey":      LabelKey,
		"errorInfoType": ErrorInfoType,
		"errors":        table,
	}
	return g
}

func ptr[T any](v T) *T { return &v }

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// normalize is v as JSON sees it: what a reader of the wire gets, with no Go types left.
func normalize(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestA2AWireGoldens(t *testing.T) {
	got := goldens(t)
	update := os.Getenv("MAGI_GOLDEN_UPDATE") != ""
	names := make([]string, 0, len(got))
	for name := range got {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(goldenDir, name+".golden.json")
		value := normalize(t, got[name])
		if update {
			b, err := json.MarshalIndent(value, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v — regenerate deliberately: MAGI_GOLDEN_UPDATE=1 go test ./internal/adapter/a2a/ -run Golden", err)
			}
			var want any
			if err := json.Unmarshal(b, &want); err != nil {
				t.Fatalf("%s is not JSON: %v", path, err)
			}
			if !reflect.DeepEqual(want, value) {
				gotB, _ := json.MarshalIndent(value, "", "  ")
				t.Errorf("%s differs from the wire — a change here is an A2A wire change while %s is %s.\n"+
					"differences:\n%s\nnow:\n%s", path, HeaderVersion, ProtocolVersion,
					strings.Join(diff("", want, value), "\n"), gotB)
			}
		})
	}
	// A golden nobody produces any more is a contract nobody checks.
	files, _ := filepath.Glob(filepath.Join(goldenDir, "*.golden.json"))
	for _, f := range files {
		if _, ok := got[strings.TrimSuffix(filepath.Base(f), ".golden.json")]; !ok {
			t.Errorf("%s is not produced by this test — remove it or produce it", f)
		}
	}
	if update {
		t.Log("goldens rewritten; review the diff of testdata/ as a wire change")
	}
}

// diff lists where two JSON values differ, by path, so a failure says which field moved.
func diff(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: want an object, got %v", orRoot(path), got)}
		}
		var out []string
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			wv, inW := w[k]
			gv, inG := g[k]
			switch {
			case !inG:
				out = append(out, fmt.Sprintf("%s.%s: removed (was %v)", path, k, wv))
			case !inW:
				out = append(out, fmt.Sprintf("%s.%s: added (%v)", path, k, gv))
			default:
				out = append(out, diff(path+"."+k, wv, gv)...)
			}
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return []string{fmt.Sprintf("%s: want %d elements, got %v", orRoot(path), len(w), got)}
		}
		var out []string
		for i := range w {
			out = append(out, diff(fmt.Sprintf("%s[%d]", path, i), w[i], g[i])...)
		}
		return out
	}
	if !reflect.DeepEqual(want, got) {
		return []string{fmt.Sprintf("%s: want %v, got %v", orRoot(path), want, got)}
	}
	return nil
}

func orRoot(p string) string {
	if p == "" {
		return "(root)"
	}
	return p
}

// The comparison is by meaning: reordered fields and different whitespace are the same golden, and
// a removed or renamed field is not. Checked on its own so a golden that passes is known to have
// been able to fail.
func TestGoldenComparisonIsSemantic(t *testing.T) {
	parse := func(s string) any {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := parse(`{"id":"r-1","status":{"state":"TASK_STATE_WORKING","timestamp":"t"}}`)
	if !reflect.DeepEqual(base, parse("{ \"status\": {\"timestamp\":\"t\", \"state\":\"TASK_STATE_WORKING\"},\n \"id\":\"r-1\" }")) {
		t.Error("reordering and whitespace changed the meaning")
	}
	for _, changed := range []string{
		`{"id":"r-1","status":{"state":"TASK_STATE_WORKING"}}`,                 // a field removed
		`{"id":"r-1","status":{"state":"TASK_STATE_WORKING","timeStamp":"t"}}`, // renamed
		`{"id":"r-1","status":{"state":"WORKING","timestamp":"t"}}`,            // a value respelled
	} {
		c := parse(changed)
		if reflect.DeepEqual(base, c) || len(diff("", base, c)) == 0 {
			t.Errorf("%s compared equal to the golden", changed)
		}
	}
}
