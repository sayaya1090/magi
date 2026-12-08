package a2a

import (
	"fmt"
	"sort"
)

// Kind is one kind of error this wire can answer with: a JSON-RPC code and, for every kind but the
// five JSON-RPC 2.0 defines itself, the ErrorInfo reason and domain that say which it is.
//
// The A2A kinds and their codes are the specification's table (spec 5.4); their reasons follow the
// rule the specification states for gRPC and shows for JSON-RPC (spec 10.6, 9.5): the error's name
// in UPPER_SNAKE_CASE without "Error". The magi kinds reuse the nearest standard code and are told
// apart from it by their ErrorInfo reason and domain — see the magi kinds below.
type Kind int

const (
	// JSON-RPC 2.0's own.
	ParseError Kind = iota
	InvalidRequest
	MethodNotFound
	InvalidParams
	InternalError

	// A2A v1.0 (spec 3.3.2).
	TaskNotFound
	TaskNotCancelable
	PushNotificationNotSupported
	UnsupportedOperation
	ContentTypeNotSupported
	InvalidAgentResponse
	ExtendedAgentCardNotConfigured
	ExtensionSupportRequired
	VersionNotSupported

	// magi's. CompanionRefused is D5: a companion that would not take the work. UpgradeRequired and
	// RestartRequired are D4: the two ways one side of a crossing can be too old for the other, said
	// so that the person reading it knows which side and what to do.
	CompanionRefused
	UpgradeRequired
	RestartRequired
)

// The ErrorInfo domains.
const (
	DomainA2A  = "a2a-protocol.org"
	DomainMagi = "magi"
)

// ErrorInfoType is the @type of the one detail object every A2A and magi error carries (spec 9.5).
const ErrorInfoType = "type.googleapis.com/google.rpc.ErrorInfo"

type kindSpec struct {
	name   string
	code   int
	reason string // empty: JSON-RPC's own, which carry no ErrorInfo
	domain string
}

var kinds = map[Kind]kindSpec{
	ParseError:     {"JSONParseError", -32700, "", ""},
	InvalidRequest: {"InvalidRequestError", -32600, "", ""},
	MethodNotFound: {"MethodNotFoundError", -32601, "", ""},
	InvalidParams:  {"InvalidParamsError", -32602, "", ""},
	InternalError:  {"InternalError", -32603, "", ""},

	TaskNotFound:                   {"TaskNotFoundError", -32001, "TASK_NOT_FOUND", DomainA2A},
	TaskNotCancelable:              {"TaskNotCancelableError", -32002, "TASK_NOT_CANCELABLE", DomainA2A},
	PushNotificationNotSupported:   {"PushNotificationNotSupportedError", -32003, "PUSH_NOTIFICATION_NOT_SUPPORTED", DomainA2A},
	UnsupportedOperation:           {"UnsupportedOperationError", -32004, "UNSUPPORTED_OPERATION", DomainA2A},
	ContentTypeNotSupported:        {"ContentTypeNotSupportedError", -32005, "CONTENT_TYPE_NOT_SUPPORTED", DomainA2A},
	InvalidAgentResponse:           {"InvalidAgentResponseError", -32006, "INVALID_AGENT_RESPONSE", DomainA2A},
	ExtendedAgentCardNotConfigured: {"ExtendedAgentCardNotConfiguredError", -32007, "EXTENDED_AGENT_CARD_NOT_CONFIGURED", DomainA2A},
	ExtensionSupportRequired:       {"ExtensionSupportRequiredError", -32008, "EXTENSION_SUPPORT_REQUIRED", DomainA2A},
	VersionNotSupported:            {"VersionNotSupportedError", -32009, "VERSION_NOT_SUPPORTED", DomainA2A},

	// magi's reuse the nearest standard code, so a stock client that reads only the code still takes
	// the right broad action, and say which magi case it is in the ErrorInfo reason (domain "magi"):
	// a refusal is an operation this companion does not take now (-32004), an old method name is a
	// method this side no longer has (-32601), and a door whose daemon is too old to relay is a
	// failure inside this side (-32603). Chosen by the user in CASE-81 over one application-defined
	// code; see the proposal's section 5.3 (c).
	CompanionRefused: {"MagiCompanionRefused", -32004, "MAGI_COMPANION_REFUSED", DomainMagi},
	UpgradeRequired:  {"MagiUpgradeRequired", -32601, "MAGI_UPGRADE_REQUIRED", DomainMagi},
	RestartRequired:  {"MagiRestartRequired", -32603, "MAGI_RESTART_REQUIRED", DomainMagi},
}

// Name is the kind's name as the specification writes it (magi's are this package's).
func (k Kind) Name() string { return kinds[k].name }

// Code is the kind's JSON-RPC error code.
func (k Kind) Code() int { return kinds[k].code }

// Reason is the ErrorInfo reason, empty for JSON-RPC's own kinds.
func (k Kind) Reason() string { return kinds[k].reason }

// Kinds lists every kind, in declaration order.
func Kinds() []Kind {
	out := make([]Kind, 0, len(kinds))
	for k := range kinds {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ErrorInfo is the google.rpc.ErrorInfo detail (spec 9.5).
type ErrorInfo struct {
	Type     string            `json:"@type"`
	Reason   string            `json:"reason"`
	Domain   string            `json:"domain"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Error is a JSON-RPC 2.0 error object (spec 9.5): code, a sentence for a person, and the details.
type Error struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    []ErrorInfo `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("a2a %d: %s", e.Code, e.Message) }

// Reason is the error's ErrorInfo reason, or "" when it carries none.
func (e *Error) Reason() string {
	for _, d := range e.Data {
		if d.Type == ErrorInfoType {
			return d.Reason
		}
	}
	return ""
}

// NewError is an error of kind k saying message, with metadata in its ErrorInfo.
//
// The message is the caller's sentence and not a fixed text: on this wire the message is the one
// place a person reads, and the sentences a companion already says ("no handover here with that
// receipt…", a refusal) are the ones worth keeping word for word.
func NewError(k Kind, message string, metadata map[string]string) *Error {
	s, ok := kinds[k]
	if !ok {
		s = kinds[InternalError]
	}
	e := &Error{Code: s.code, Message: message}
	if s.reason != "" {
		if len(metadata) == 0 {
			metadata = nil
		}
		e.Data = []ErrorInfo{{Type: ErrorInfoType, Reason: s.reason, Domain: s.domain, Metadata: metadata}}
	}
	return e
}
