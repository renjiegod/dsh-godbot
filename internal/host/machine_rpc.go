package host

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/renjiegod/godbot/internal/computercontrol"
	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/team"
)

// machineRPC is only reachable through the logged-in browser's RPC endpoint.
// The saved computer connection never provides a Bot or paired phone tool.
func (r *Runtime) machineRPC(ctx context.Context, method string, args json.RawMessage) team.Reply {
	if team.RPCCaller(ctx) != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Only the signed-in profile owner can manage remote computers.")
	}
	var body struct {
		Request *computercontrol.Request `json:"request"`
		Args    struct {
			Request *computercontrol.Request `json:"request"`
		} `json:"args"`
	}
	if err := json.Unmarshal(args, &body); err != nil {
		return team.Failure("bot/invalid", "Choose a computer action.")
	}
	req := body.Request
	if req == nil {
		req = body.Args.Request
	}
	if req == nil || req.Action == "" {
		return team.Failure("bot/invalid", "Choose a computer action.")
	}
	if method == "machineHost" {
		if req.Action == "status" {
			return team.Success(object{"supported": false, "enabled": false, "managed": false, "running": false})
		}
		return team.Failure("bot/unavailable", "This Godbot installation does not manage a local Computer Host service.")
	}
	value, err := r.computers.Handle(ctx, *req)
	if err != nil {
		var fault *link.CallError
		if errors.As(err, &fault) && fault.Code != "" {
			return team.Failure(fault.Code, fault.Message)
		}
		return team.Failure("bot/refused", err.Error())
	}
	return team.Success(value)
}
