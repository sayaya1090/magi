// Package a2a is the A2A v1.0 JSON-RPC wire for handing work to a companion, and the pure
// translation between it and what a companion already says about handed-over work
// (daemon.Handover).
//
// Stage 1 of docs/proposals/a2a-companion-delegation-2026-12-08.md: nothing here listens, dials or
// is wired into the daemon. It is the vocabulary the door (stage 2) and the clients (stage 3) will
// speak, fixed first and pinned by goldens (testdata/*.golden.json) so that the two sides are
// written against the same bytes.
//
// Field names and enum spellings follow the A2A v1.0.0 specification
// (https://a2a-protocol.org/latest/specification/): camelCase fields, ProtoJSON enum strings. Section
// numbers in comments below are that specification's, written "spec N.N".
package a2a

import "encoding/json"

// The binding this package speaks, as an Agent Card declares it (spec 4.4.6, 3.6).
const (
	ProtocolBinding = "JSONRPC"
	ProtocolVersion = "1.0"
)

// Service parameters travel as HTTP headers on the JSON-RPC binding (spec 9.2).
const (
	HeaderVersion    = "A2A-Version"
	HeaderExtensions = "A2A-Extensions"
)

// JSON-RPC method names (spec 5.3, 9.4).
const (
	MethodSendMessage          = "SendMessage"
	MethodSendStreamingMessage = "SendStreamingMessage"
	MethodGetTask              = "GetTask"
	MethodListTasks            = "ListTasks"
	MethodCancelTask           = "CancelTask"
	MethodSubscribeToTask      = "SubscribeToTask"
	MethodGetExtendedAgentCard = "GetExtendedAgentCard"
)

// magi's extensions and the names that ride in metadata. All of these are the proposal's names
// (D6, D7, and the label key in its section 3.3), kept as written.
const (
	// LookingExtension carries the asker's "this is a question" (daemon Request.Looking). Declared
	// required, so a client that does not activate it is refused rather than having a question run
	// as work.
	LookingExtension = "https://github.com/sayaya1090/magi/a2a/ext/looking/v1"
	// CapabilityExtension is where a companion's published operations live as a method.
	CapabilityExtension = "https://github.com/sayaya1090/magi/a2a/ext/capability/v1"
	// MethodCapabilityCall is the method CapabilityExtension defines. Extensions may add methods —
	// the gate in the proposal's section 5.3 (b).
	MethodCapabilityCall = "magi/capabilityCall"
	// LabelKey is the Message.metadata key for who is asking. Shown to people, never trusted: who
	// may do what is decided by the caller's certificate fingerprint, not by this string.
	LabelKey = "magiLabel"
)

// TaskState is a task's lifecycle state (spec 4.1.3), spelled as ProtoJSON spells the enum.
type TaskState string

const (
	StateUnspecified   TaskState = "TASK_STATE_UNSPECIFIED"
	StateSubmitted     TaskState = "TASK_STATE_SUBMITTED"
	StateWorking       TaskState = "TASK_STATE_WORKING"
	StateCompleted     TaskState = "TASK_STATE_COMPLETED"
	StateFailed        TaskState = "TASK_STATE_FAILED"
	StateCanceled      TaskState = "TASK_STATE_CANCELED"
	StateInputRequired TaskState = "TASK_STATE_INPUT_REQUIRED"
	StateRejected      TaskState = "TASK_STATE_REJECTED"
	StateAuthRequired  TaskState = "TASK_STATE_AUTH_REQUIRED"
)

// Role says which side wrote a message (spec 4.1.5).
type Role string

const (
	RoleUser  Role = "ROLE_USER"
	RoleAgent Role = "ROLE_AGENT"
)

// Part is one piece of content (spec 4.1.6). Exactly one of Text, Raw, URL and Data is set.
//
// Text is a pointer so that an empty answer is still a text part: "the companion said nothing" and
// "this part is not text" are different things, and omitempty on a string cannot tell them apart.
type Part struct {
	Text      *string         `json:"text,omitempty"`
	Raw       []byte          `json:"raw,omitempty"`
	URL       string          `json:"url,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Metadata  map[string]any  `json:"metadata,omitempty"`
	Filename  string          `json:"filename,omitempty"`
	MediaType string          `json:"mediaType,omitempty"`
}

// TextPart is a part holding s, empty or not.
func TextPart(s string) Part { return Part{Text: &s} }

// Message is one turn of communication (spec 4.1.4).
type Message struct {
	MessageID        string         `json:"messageId"`
	ContextID        string         `json:"contextId,omitempty"`
	TaskID           string         `json:"taskId,omitempty"`
	Role             Role           `json:"role"`
	Parts            []Part         `json:"parts"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	Extensions       []string       `json:"extensions,omitempty"`
	ReferenceTaskIDs []string       `json:"referenceTaskIds,omitempty"`
}

// TaskStatus is a task's current state and what was said with it (spec 4.1.2).
type TaskStatus struct {
	State     TaskState `json:"state"`
	Message   *Message  `json:"message,omitempty"`
	Timestamp string    `json:"timestamp,omitempty"`
}

// Artifact is an output of a task (spec 4.1.7).
type Artifact struct {
	ArtifactID  string         `json:"artifactId"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parts       []Part         `json:"parts"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// Task is the unit of work (spec 4.1.1).
type Task struct {
	ID        string         `json:"id"`
	ContextID string         `json:"contextId,omitempty"`
	Status    TaskStatus     `json:"status"`
	Artifacts []Artifact     `json:"artifacts,omitempty"`
	History   []Message      `json:"history,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskStatusUpdateEvent says a task's status changed (spec 4.2.1). ContextID is required here.
type TaskStatusUpdateEvent struct {
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId"`
	Status    TaskStatus     `json:"status"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskArtifactUpdateEvent delivers an artifact (spec 4.2.2).
type TaskArtifactUpdateEvent struct {
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId"`
	Artifact  Artifact       `json:"artifact"`
	Append    bool           `json:"append,omitempty"`
	LastChunk bool           `json:"lastChunk,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// StreamResponse is one event of a stream (spec 3.2.3). Exactly one field is set.
type StreamResponse struct {
	Task           *Task                    `json:"task,omitempty"`
	Message        *Message                 `json:"message,omitempty"`
	StatusUpdate   *TaskStatusUpdateEvent   `json:"statusUpdate,omitempty"`
	ArtifactUpdate *TaskArtifactUpdateEvent `json:"artifactUpdate,omitempty"`
}

// SendMessageResponse is SendMessage's result (spec 10.4.1, the same object on JSON-RPC). Exactly
// one field is set; magi always answers with a task.
type SendMessageResponse struct {
	Task    *Task    `json:"task,omitempty"`
	Message *Message `json:"message,omitempty"`
}

// SendMessageConfiguration is how the sender wants SendMessage to behave (spec 3.2.2).
type SendMessageConfiguration struct {
	AcceptedOutputModes []string `json:"acceptedOutputModes,omitempty"`
	HistoryLength       *int     `json:"historyLength,omitempty"`
	// ReturnImmediately false — the default — means wait for a terminal or interrupted state.
	ReturnImmediately bool `json:"returnImmediately,omitempty"`
}

// SendMessageRequest is the params of SendMessage and SendStreamingMessage (spec 3.2.1).
type SendMessageRequest struct {
	Tenant        string                    `json:"tenant,omitempty"`
	Message       Message                   `json:"message"`
	Configuration *SendMessageConfiguration `json:"configuration,omitempty"`
	Metadata      map[string]any            `json:"metadata,omitempty"`
}

// TaskIDRequest is the params of GetTask, CancelTask and SubscribeToTask (spec 3.1.3, 3.1.5,
// 3.1.6): the three share id and tenant, GetTask adds historyLength and CancelTask metadata.
type TaskIDRequest struct {
	Tenant        string         `json:"tenant,omitempty"`
	ID            string         `json:"id"`
	HistoryLength *int           `json:"historyLength,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// JSONRPCVersion is the only value of the envelope's jsonrpc member.
const JSONRPCVersion = "2.0"

// Request is a JSON-RPC 2.0 request (spec 9.3).
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC 2.0 response. ID is never omitted: a response to a request whose id could
// not be read carries null, as JSON-RPC 2.0 requires.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Answer is the response carrying result.
func Answer(id json.RawMessage, result any) Response {
	return Response{JSONRPC: JSONRPCVersion, ID: id, Result: result}
}

// Fail is the response carrying err.
func Fail(id json.RawMessage, err *Error) Response {
	return Response{JSONRPC: JSONRPCVersion, ID: id, Error: err}
}
