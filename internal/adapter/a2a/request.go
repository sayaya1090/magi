package a2a

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Hand is one piece of work as an asker hands it over — what daemon's hand request carries today
// (label, text, looking), plus how the asker wants SendMessage to answer.
type Hand struct {
	Label             string
	Text              string
	Looking           bool
	ReturnImmediately bool
}

// lookingParams is the value under LookingExtension in Message.metadata.
type lookingParams struct {
	Looking bool `json:"looking"`
}

// SendMessageOf is the request an asker sends for h, as the message messageID.
//
// The looking extension is declared on every request, question or not: it is required (D6), and a
// piece of work is the extension saying looking=false, not the extension being absent.
func SendMessageOf(h Hand, messageID string) SendMessageRequest {
	meta := map[string]any{LookingExtension: lookingParams{Looking: h.Looking}}
	if h.Label != "" {
		meta[LabelKey] = h.Label
	}
	req := SendMessageRequest{Message: Message{
		MessageID:  messageID,
		Role:       RoleUser,
		Parts:      []Part{TextPart(h.Text)},
		Metadata:   meta,
		Extensions: []string{LookingExtension},
	}}
	if h.ReturnImmediately {
		req.Configuration = &SendMessageConfiguration{ReturnImmediately: true}
	}
	return req
}

// ExtensionsHeader is the A2A-Extensions value an asker sends with SendMessageOf's request.
func ExtensionsHeader() string { return LookingExtension }

// Activated reads an A2A-Extensions header value: comma-separated URIs (spec 9.2), possibly over
// several header lines.
func Activated(values ...string) map[string]bool {
	out := map[string]bool{}
	for _, v := range values {
		for _, u := range strings.Split(v, ",") {
			if u = strings.TrimSpace(u); u != "" {
				out[u] = true
			}
		}
	}
	return out
}

// ReadSendMessage is the receiving side: the params of SendMessage or SendStreamingMessage, with the
// extensions the request activated, read into the work they hand over.
//
// Everything that would make the work something other than what was asked is refused here, before
// any work exists: a question that did not say it was one (D6), a part that is not text, a message
// that tries to continue a task — magi has no turn to continue into.
func ReadSendMessage(params json.RawMessage, activated map[string]bool) (Hand, *Error) {
	var req SendMessageRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return Hand{}, NewError(InvalidParams, "the params are not a SendMessageRequest: "+err.Error(), nil)
	}
	if !activated[LookingExtension] {
		// Before anything else about the message: without it, nothing says whether this is a
		// question or work, and guessing work is how a question gets to write.
		return Hand{}, NewError(ExtensionSupportRequired,
			"this companion needs to know whether it is being asked a question or handed work — "+
				"activate "+LookingExtension+" in "+HeaderExtensions,
			map[string]string{"extension": LookingExtension})
	}
	m := req.Message
	switch {
	case m.MessageID == "":
		return Hand{}, NewError(InvalidParams, "message.messageId is required", nil)
	case m.Role != RoleUser:
		return Hand{}, NewError(InvalidParams, fmt.Sprintf("message.role must be %s, not %q", RoleUser, m.Role), nil)
	case len(m.Parts) == 0:
		return Hand{}, NewError(InvalidParams, "message.parts must hold at least one part", nil)
	case m.TaskID != "":
		return Hand{}, NewError(UnsupportedOperation,
			"a companion's work cannot be continued by another message — send a new one",
			map[string]string{"taskId": m.TaskID})
	}
	texts := make([]string, 0, len(m.Parts))
	for i, p := range m.Parts {
		if p.Text == nil || p.Raw != nil || p.URL != "" || p.Data != nil {
			return Hand{}, NewError(ContentTypeNotSupported,
				fmt.Sprintf("message.parts[%d] is not text — a companion is handed words", i), nil)
		}
		texts = append(texts, *p.Text)
	}
	h := Hand{Text: strings.Join(texts, "\n")}
	if req.Configuration != nil {
		h.ReturnImmediately = req.Configuration.ReturnImmediately
	}
	if l, ok := m.Metadata[LabelKey].(string); ok {
		h.Label = l
	}
	if raw, ok := m.Metadata[LookingExtension]; ok {
		b, _ := json.Marshal(raw)
		var lp lookingParams
		if err := json.Unmarshal(b, &lp); err != nil {
			return Hand{}, NewError(InvalidParams,
				"message.metadata["+LookingExtension+"] is not {\"looking\": bool}", nil)
		}
		h.Looking = lp.Looking
	}
	return h, nil
}

// CheckVersion is D3: this wire speaks A2A 1.0 and nothing else.
//
// An empty value is a 0.3 client by the specification's rule (spec 3.6.2), not a 1.0 client that
// forgot, so it is refused like any other version. A patch number is ignored (spec 3.6).
func CheckVersion(value string) *Error {
	v := strings.TrimSpace(value)
	if majorMinor(v) == ProtocolVersion {
		return nil
	}
	said := v
	if said == "" {
		said = "none (which A2A reads as 0.3)"
	}
	return NewError(VersionNotSupported,
		fmt.Sprintf("this companion speaks A2A %s only; the request's %s was %s", ProtocolVersion, HeaderVersion, said),
		map[string]string{"requested": v, "supported": ProtocolVersion})
}

func majorMinor(v string) string {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return v
	}
	return parts[0] + "." + parts[1]
}

// legacyMethods are the methods magi's own fleet door carried before A2A (cmd/magi/door.go).
var legacyMethods = map[string]bool{
	"about": true, "hand": true, "hand-state": true, "watch": true,
	"capabilities": true, "capability": true, "capability-call": true,
}

// UnknownMethod is the answer to a method this wire does not have.
//
// D4: a method an older magi used is not "method not found" — that is true and tells the person
// nothing. It says that the other side is older and what to do about it.
func UnknownMethod(method string) *Error {
	if legacyMethods[method] {
		return NewError(UpgradeRequired,
			fmt.Sprintf("%q is how magi handed work over before A2A; this machine takes A2A %s only — "+
				"upgrade magi on the machine that sent it", method, ProtocolVersion),
			map[string]string{"method": method})
	}
	return NewError(MethodNotFound, "Method not found", nil)
}

// Refused is D5: a companion that would not take the work, in its own words. A refusal is an
// error and not a REJECTED task: it happens before there is a task to look up.
func Refused(sentence string) *Error {
	return NewError(CompanionRefused, sentence, nil)
}

// NeedsRestart is D4's other side: a door that is new in front of a companion still running an
// older build, which does not know how to be reached this way until it restarts.
func NeedsRestart(companion string) *Error {
	return NewError(RestartRequired,
		fmt.Sprintf("companion %q is running a magi older than this machine's door and cannot take "+
			"A2A work until it is restarted — restart it", companion),
		map[string]string{"companion": companion})
}
