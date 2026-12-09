package companion

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/sayaya1090/magi/internal/adapter/a2a"
	"github.com/sayaya1090/magi/internal/adapter/companionpolicy"
	"github.com/sayaya1090/magi/internal/adapter/fleet"
	corecompanion "github.com/sayaya1090/magi/internal/core/companion"
	"github.com/sayaya1090/magi/internal/core/session"
)

// callA2A carries one companion_call over A2A (D7 of docs/proposals/a2a-companion-delegation-2026-12-08.md).
//
// done is false only for a door that answered 404, a magi from before D7: nothing ran there, so the
// caller takes the older door instead. Every other outcome, a refusal included, is the answer.
//
// list and describe come from the card, rebuilt into exactly what the older capabilities and
// capability answered, so the model reads the same thing whichever wire carried it.
func callA2A(ctx context.Context, cl *a2a.Client, target fleet.Agent, action, id string, args json.RawMessage) (session.ToolResult, bool) {
	defer cl.Close()
	failed := func(err error) (session.ToolResult, bool) {
		if errors.Is(err, a2a.ErrOldDoor) {
			return session.ToolResult{}, false
		}
		if s := a2a.Explain(err, target.Name, target.Host); s != "" {
			return errText("companion operation failed: " + s), true
		}
		return errText("companion operation failed: " + err.Error()), true
	}
	if action == "call" {
		out, err := cl.CapabilityCall(ctx, id, args)
		if err != nil {
			return failed(err)
		}
		return session.ToolResult{Content: out.Content, IsError: out.IsError}, true
	}
	card, err := cl.Card(ctx)
	if err != nil {
		return failed(err)
	}
	raw, err := a2a.ContractOf(card)
	if err != nil {
		return errText("companion operation failed: " + err.Error()), true
	}
	var c corecompanion.Contract
	if err := json.Unmarshal(raw, &c); err != nil {
		return errText("companion operation failed: the card carries an unreadable declaration: " + err.Error()), true
	}
	var v any = companionpolicy.Summaries(c)
	if action == "describe" {
		op, ferr := companionpolicy.Find(c, id)
		if ferr != nil {
			return errText("companion operation failed: " + ferr.Error()), true
		}
		v = op
	}
	b, err := json.Marshal(v)
	if err != nil {
		return errText("companion operation failed: " + err.Error()), true
	}
	return session.ToolResult{Content: b}, true
}
