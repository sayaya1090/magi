// Package session defines the core domain types for conversations: sessions,
// messages, and the streaming/persisted parts that compose them.
//
// This package is pure domain — it imports nothing outside the standard library
// and other core packages. Adapters depend on it, never the reverse.
package session

import (
	"encoding/json"
	"time"
)

// SessionID uniquely identifies a conversation session.
type SessionID string

// Role identifies who authored a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
	RoleSystem    Role = "system"
)

// ModelRef points at a concrete model behind a provider.
type ModelRef struct {
	Provider string `json:"provider"` // e.g. "openai" (OpenAI-compatible base)
	Model    string `json:"model"`    // e.g. "qwen2.5-coder"
}

// Session is the top-level unit of organization for a conversation.
type Session struct {
	ID      SessionID         `json:"id"`
	Workdir string            `json:"workdir"`
	Agent   string            `json:"agent"` // name of the agent driving this session
	Model   ModelRef          `json:"model"`
	Created time.Time         `json:"created"`
	Meta    map[string]string `json:"meta,omitempty"`
}

// SessionMeta is a lightweight summary used for listing sessions without
// loading their full event logs.
type SessionMeta struct {
	ID      SessionID `json:"id"`
	Workdir string    `json:"workdir"`
	Title   string    `json:"title,omitempty"`
	Agent   string    `json:"agent,omitempty"` // subagent role (child sessions)
	// Model is the model this session is on: the newest model.changed in its log, or the one it
	// was opened with when nothing has changed it. Carried because a list of past work is a list
	// of work done by something, and which engine did it is the one fact about a finished session
	// that is neither in its title nor derivable later.
	//
	// It read the OPENING model once, off the first event, which made every reader of this field
	// wrong the moment somebody used /route or the console's model select — the scan now carries
	// the change forward.
	//
	// Free: the scan already reads every event to find the title.
	Model string `json:"model,omitempty"`
	// Labels is what the agent said this work was about, as of the last time it said so. Free to
	// carry: the scan that builds this already reads every event to find the title.
	Labels []string `json:"labels,omitempty"`
	// For is what the client that opened the session said it was for — its own handle, such as
	// an Office document's key. Off the created event; empty for a session nobody claimed.
	For    string `json:"for,omitempty"`
	Parent string `json:"parent,omitempty"` // spawning session id (child sessions)
	// Origin is the actor id that opened the session — "cli", "tui", "cron:<name>". It answers a
	// question a list of past work cannot otherwise answer: whether a person asked for this or
	// something did it unattended. The scheduled-work editors read it to show a job's last run,
	// which is why no separate run ledger exists — a second record of when something happened is a
	// second record that can disagree with the first.
	//
	// Free to carry: the scan that builds this already unmarshals the created event to find the
	// parent, and the actor is on the same envelope.
	Origin       string    `json:"origin,omitempty"`
	Created      time.Time `json:"created"`
	LastActivity time.Time `json:"lastActivity"`
}

// Message is a single turn authored by one role, composed of ordered parts.
type Message struct {
	ID    string `json:"id"`
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
	// At is when the message began — the timestamp of the event that opened it.
	//
	// A message is not persisted; it is rebuilt from the log, and the log has always carried the
	// time on every envelope. Dropping it in the rebuild meant the time existed only in whatever
	// UI happened to be watching live: the terminal stamped its blocks from the events as they
	// arrived, so the same conversation reopened tomorrow — or read from the console, which only
	// ever reads rebuilt messages — had no times on it at all.
	//
	// Zero for anything assembled rather than replayed (a prompt on its way to the model, a
	// compaction summary), and a zero time is shown as nothing rather than as 1970.
	At time.Time `json:"at,omitzero"`
	// Author is which of magi's own parts wrote this, for the messages magi writes to the agent:
	// "orchestrator", "planner", "specmine". Empty for everything a person or the model said.
	//
	// The terminal has named it since these notes existed — it draws them as "⟳ orchestrator
	// note:" — because "something injected this" and "the orchestrator nudged it" are different
	// facts and only the second is useful. The rebuild dropped the actor, so every other reader
	// had one word for all of them.
	Author string `json:"author,omitempty"`
	// Abandoned marks a prompt no turn will ever answer: it was cancelled, or it was merged into a
	// later request that carries its text. The log says so in its own event, and the terminal has
	// drawn the note since prompts could be cancelled — a reader who cannot tell an abandoned
	// request from an answered one is reading a conversation with a question in it that appears to
	// have been ignored.
	Abandoned bool `json:"abandoned,omitempty"`
}

// PartKind discriminates the variant of a Part (tagged union).
type PartKind string

const (
	PartText       PartKind = "text"
	PartReasoning  PartKind = "reasoning"
	PartToolCall   PartKind = "tool-call"
	PartToolResult PartKind = "tool-result"
	PartImage      PartKind = "image"
	PartError      PartKind = "error"
)

// Part is the smallest stream/persist unit of a message. Exactly one of the
// kind-specific fields is populated, selected by Kind.
type Part struct {
	ID   string   `json:"id"`
	Kind PartKind `json:"kind"`

	Text       string      `json:"text,omitempty"`       // PartText | PartReasoning
	ToolCall   *ToolCall   `json:"toolCall,omitempty"`   // PartToolCall
	ToolResult *ToolResult `json:"toolResult,omitempty"` // PartToolResult
	Image      *ImageRef   `json:"image,omitempty"`      // PartImage
	Err        string      `json:"error,omitempty"`      // PartError
}

// ToolCall is a model's request to invoke a tool with JSON arguments.
type ToolCall struct {
	CallID string          `json:"callId"`
	Name   string          `json:"name"`
	Args   json.RawMessage `json:"args"`
	// Parent is the CallID of the tool call that ran this one through ToolEnv.CallTool. Such a
	// call is recorded like any other, so permission, recovery and the turn's steps see it, but it
	// is kept out of the model's history: what a script read stays in the script.
	Parent string `json:"parent,omitempty"`
}

// ToolResult is the outcome of executing a ToolCall.
type ToolResult struct {
	// Background means the call launched work; success is confirmed by a later tool.background fact.
	Background        bool            `json:"background,omitempty"`
	JobOutcome        string          `json:"-"` // live completion only: succeeded, failed, or pending
	BackgroundService bool            `json:"-"` // local lifecycle for the live completion gate
	BackgroundJobID   string          `json:"-"` // issued by the local job registry, used only by the live observer
	CallID            string          `json:"callId"`
	Content           json.RawMessage `json:"content"`
	// ContentSHA256 records the hex SHA-256 digest of the full pre-cap tool output
	// when capToolResult truncated Content before persisting it. Empty when Content
	// already holds the complete output.
	ContentSHA256 string `json:"contentSha256,omitempty"`
	IsError       bool   `json:"isError,omitempty"`
	// Advisory marks a call that DID what it was asked and has something attached the agent must
	// read: a post-edit hook's output, or a language server's complaint about the file it just
	// wrote. Those set IsError, deliberately — that is what makes the model stop and act on them
	// instead of moving on — and IsError is also what every screen draws its outcome glyph from,
	// so a file that was written and then linted showed up as a write that FAILED. Reported from a
	// live run: the file was on disk, the model treated it as done, and both windows said ✗.
	//
	// So the two questions are separated. IsError still steers the agent; this says the work
	// happened, and a surface can draw "done, with something to read" instead of "failed".
	Advisory bool `json:"advisory,omitempty"`
	// MayHaveRun marks an answer magi wrote for a call it cannot vouch for: the call had started (or
	// the log predates start records) and magi stopped before its own result was saved, or a shutdown
	// cut it mid-run. The text says so to the model; this says so to the next recovery, which would
	// otherwise count the call as answered like a finished one and close the turn as resumable.
	MayHaveRun bool `json:"mayHaveRun,omitempty"`
	// Images are what the call produced that is not words: a rendered slide, a chart, a screenshot.
	// References, not bytes — the log stays small and a viewer opens the file (ImageRef).
	//
	// On the result rather than as its own Part: a Part carries exactly one kind, so an image Part
	// beside a tool-result Part would be two entries that only a convention ties together, and the
	// first surface to forget the convention shows the picture under the wrong call. This says
	// whose picture it is by being inside that answer.
	Images []ImageRef `json:"images,omitempty"`
}

// ImageRef references image data stored outside the event log (file path or
// blob hash); the log carries only the reference to keep it small.
type ImageRef struct {
	Path string `json:"path"`
	MIME string `json:"mime"`
}

// Todo is one item in an agent's plan (TodoWrite). Status is
// pending|in_progress|completed.
type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}
