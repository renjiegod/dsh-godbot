package host

import (
	"encoding/json"
	"testing"

	"github.com/renjiegod/godbot/internal/computercontrol"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMachineRPCRequiresAuthenticatedBrowserOwner(t *testing.T) {
	ctx := t.Context()
	r := &Runtime{computers: computercontrol.New(ctx, t.TempDir())}
	defer r.computers.Close()
	body := json.RawMessage(`{"args":{"request":{"action":"list","viewId":"access-test-view-id","caller":"owner"}}}`)
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		reply, handled := r.RPC(team.WithRPCCaller(ctx, caller), "machine", body)
		if !handled || reply.Error == nil || reply.Error.Code != "bot/forbidden" {
			t.Fatalf("caller %d was not refused: %+v", caller, reply)
		}
	}
	owner := team.WithRPCCaller(ctx, team.BrowserOwner)
	reply, handled := r.RPC(owner, "machine", body)
	if !handled || !reply.OK {
		t.Fatalf("browser owner's list refused: %+v", reply)
	}
	reply, handled = r.RPC(owner, "machineHost", json.RawMessage(`{"request":{"action":"enable"}}`))
	if !handled || reply.Error == nil || reply.Error.Code != "bot/unavailable" {
		t.Fatalf("local host activation should stay unavailable: %+v", reply)
	}
}
