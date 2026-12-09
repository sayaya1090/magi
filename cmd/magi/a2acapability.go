package main

import (
	"context"
	"encoding/json"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/companionpolicy"
	"github.com/sayaya1090/magi/internal/version"
)

// The published operations over A2A (D7 of docs/proposals/a2a-companion-delegation-2026-12-08.md).
//
// The same declaration and the same executor the older doors use (companion_contract.go): what is
// published is read from the user-owned policy on every call, and an operation runs no model and no
// shell. Only the shapes differ: the card carries what capabilities and capability answered, and
// magi/capabilityCall is capability-call.
//
// Who may ask was settled at the door: an admitted fingerprint, or this machine on the loopback door
// (D2). Unlike a task there is nothing here a caller owns, so there is no per-fingerprint scope to
// keep beyond that.

// a2aCard answers GetExtendedAgentCard.
func (h handover) a2aCard(call a2aRelayCall, emit func(a2a.Response) error) error {
	c, err := companionpolicy.Load(h.configDir, h.workdir)
	if err != nil {
		// Declared in the card it would have answered (capabilities.extendedAgentCard), and not
		// configured: spec 13.3 names this error for exactly that.
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.ExtendedAgentCardNotConfigured,
			"this companion publishes no operations: "+err.Error(), nil)))
	}
	contract, err := json.Marshal(c)
	if err != nil {
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InternalError, err.Error(), nil)))
	}
	skills := make([]a2a.AgentSkill, 0, len(c.Operations))
	for _, op := range c.Operations {
		writes := "writes"
		if op.ReadOnly {
			writes = "read-only"
		}
		desc := op.Description
		if desc == "" {
			desc = op.ID // required by the spec, and an empty one says nothing
		}
		skills = append(skills, a2a.AgentSkill{ID: op.ID, Name: op.ID, Description: desc,
			Tags: []string{"companion-operation", op.Kind, writes}})
	}
	name := call.Companion
	if name == "" {
		name = h.workdir
	}
	card, err := a2a.CardOf(name, c.Purpose, call.URL, version.Version, skills, contract)
	if err != nil {
		return emit(a2a.Fail(call.ID, a2a.NewError(a2a.InternalError, err.Error(), nil)))
	}
	return emit(a2a.Answer(call.ID, card))
}

// a2aCapabilityCall answers magi/capabilityCall.
func (h handover) a2aCapabilityCall(ctx context.Context, call a2aRelayCall, emit func(a2a.Response) error) error {
	p, aerr := a2a.ReadCapabilityCall(call.Params)
	if aerr != nil {
		return emit(a2a.Fail(call.ID, aerr))
	}
	res, err := companionpolicy.Call(ctx, h.configDir, h.workdir, p.ID, p.Arguments)
	if err != nil {
		// The companion saying no, in its own words, the way a refused hand_off is said (D5).
		return emit(a2a.Fail(call.ID, a2a.Refused(err.Error())))
	}
	return emit(a2a.Answer(call.ID, a2a.CapabilityCallResult{Content: res.Content, IsError: res.IsError}))
}
