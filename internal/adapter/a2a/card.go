package a2a

import (
	"context"
	"encoding/json"
	"fmt"
)

// The Agent Card and magi/capabilityCall: D7 of docs/proposals/a2a-companion-delegation-2026-12-08.md.
//
// The published operations of a companion (the user-owned declaration companion_call reads) move from
// the capabilities, capability and capability-call methods of the older doors to two A2A shapes:
//
//   - what it offers is its Agent Card: one skill per operation, and the declaration itself, schemas
//     included, as the params of the capability extension the card declares;
//   - invoking one is magi/capabilityCall, the method that extension defines (spec, extensions
//     document: "Method Extensions").
//
// There is no public card (D1: no well-known URL). The card is the answer to GetExtendedAgentCard,
// which the spec says MUST be authenticated (13.3) and MAY differ by caller; the door has already
// pinned the caller to an admitted fingerprint (D2) before the call reaches the companion.

// AgentCard is spec 4.4.1, the fields magi fills. Field names are ProtoJSON (5.5).
type AgentCard struct {
	Name                string            `json:"name"`
	Description         string            `json:"description"`
	SupportedInterfaces []AgentInterface  `json:"supportedInterfaces"`
	Version             string            `json:"version"`
	Capabilities        AgentCapabilities `json:"capabilities"`
	DefaultInputModes   []string          `json:"defaultInputModes"`
	DefaultOutputModes  []string          `json:"defaultOutputModes"`
	Skills              []AgentSkill      `json:"skills"`
}

// AgentInterface is spec 4.4.6.
type AgentInterface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
}

// AgentCapabilities is spec 4.4.3.
type AgentCapabilities struct {
	Streaming         bool             `json:"streaming"`
	PushNotifications bool             `json:"pushNotifications"`
	Extensions        []AgentExtension `json:"extensions"`
	ExtendedAgentCard bool             `json:"extendedAgentCard"`
}

// AgentExtension is spec 4.4.4.
type AgentExtension struct {
	URI         string          `json:"uri"`
	Description string          `json:"description,omitempty"`
	Required    bool            `json:"required"`
	Params      json.RawMessage `json:"params,omitempty"`
}

// AgentSkill is spec 4.4.5.
type AgentSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// CapabilityParams is the params of the capability extension on the card: the declaration as the
// companion holds it. Carried whole so an asker can show exactly what the older capabilities and
// capability answered, since a skill has no place for an input schema.
type CapabilityParams struct {
	Method   string          `json:"method"`
	Contract json.RawMessage `json:"contract"`
}

// CardOf is the card for one companion: url is the door route it is reached at, contract the
// published declaration (JSON), skills one per operation.
func CardOf(name, description, url, version string, skills []AgentSkill, contract json.RawMessage) (AgentCard, error) {
	params, err := json.Marshal(CapabilityParams{Method: MethodCapabilityCall, Contract: contract})
	if err != nil {
		return AgentCard{}, err
	}
	if skills == nil {
		skills = []AgentSkill{}
	}
	return AgentCard{
		Name: name, Description: description, Version: version,
		SupportedInterfaces: []AgentInterface{{URL: url, ProtocolBinding: ProtocolBinding, ProtocolVersion: ProtocolVersion}},
		Capabilities: AgentCapabilities{
			Streaming: true, ExtendedAgentCard: true,
			Extensions: []AgentExtension{
				{URI: LookingExtension, Description: "whether a request is a question (read-only) or work", Required: true},
				{URI: CapabilityExtension, Description: "the published operations of this companion, invoked with " + MethodCapabilityCall, Params: params},
			},
		},
		DefaultInputModes: []string{"text/plain"}, DefaultOutputModes: []string{"text/plain"},
		Skills: skills,
	}, nil
}

// ContractOf is the declaration a card carries, or an error when it carries none.
func ContractOf(card AgentCard) (json.RawMessage, error) {
	for _, e := range card.Capabilities.Extensions {
		if e.URI != CapabilityExtension {
			continue
		}
		var p CapabilityParams
		if err := json.Unmarshal(e.Params, &p); err != nil || len(p.Contract) == 0 {
			return nil, fmt.Errorf("the card declares %s with no published operations in it", CapabilityExtension)
		}
		return p.Contract, nil
	}
	return nil, fmt.Errorf("%s publishes no operations (its card does not declare %s)", card.Name, CapabilityExtension)
}

// CapabilityCallRequest is the params of magi/capabilityCall: which operation, and its arguments.
type CapabilityCallRequest struct {
	ID        string          `json:"id"`
	Arguments json.RawMessage `json:"arguments"`
}

// CapabilityCallResult is its result: the output of the operation, as companion_call has always shown it.
type CapabilityCallResult struct {
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"isError,omitempty"`
}

// ReadCapabilityCall reads magi/capabilityCall params, refusing what is not one.
func ReadCapabilityCall(params json.RawMessage) (CapabilityCallRequest, *Error) {
	var p CapabilityCallRequest
	if err := json.Unmarshal(params, &p); err != nil {
		return p, NewError(InvalidParams, "the params are not a capability call: "+err.Error(), nil)
	}
	if p.ID == "" {
		return p, NewError(InvalidParams, "id is required", nil)
	}
	var object map[string]json.RawMessage
	if len(p.Arguments) == 0 || json.Unmarshal(p.Arguments, &object) != nil {
		return p, NewError(InvalidParams, "arguments must be an object", nil)
	}
	return p, nil
}

// Card asks the companion for its card (GetExtendedAgentCard).
func (c *Client) Card(ctx context.Context) (AgentCard, error) {
	resp, err := c.post(ctx, MethodGetExtendedAgentCard, map[string]any{})
	if err != nil {
		return AgentCard{}, err
	}
	s := newStream(resp)
	defer s.Close()
	r, err := s.next()
	if err != nil {
		return AgentCard{}, err
	}
	var card AgentCard
	if err := json.Unmarshal(r.Result, &card); err != nil || card.Name == "" {
		return AgentCard{}, fmt.Errorf("GetExtendedAgentCard answered no card: %.200s", r.Result)
	}
	return card, nil
}

// CapabilityCall invokes one published operation, activating the extension that defines the method.
func (c *Client) CapabilityCall(ctx context.Context, id string, args json.RawMessage) (CapabilityCallResult, error) {
	resp, err := c.postWith(ctx, MethodCapabilityCall, CapabilityCallRequest{ID: id, Arguments: args}, CapabilityExtension)
	if err != nil {
		return CapabilityCallResult{}, err
	}
	s := newStream(resp)
	defer s.Close()
	r, err := s.next()
	if err != nil {
		return CapabilityCallResult{}, err
	}
	var out CapabilityCallResult
	if err := json.Unmarshal(r.Result, &out); err != nil || len(out.Content) == 0 {
		return CapabilityCallResult{}, fmt.Errorf("%s answered no result: %.200s", MethodCapabilityCall, r.Result)
	}
	return out, nil
}
