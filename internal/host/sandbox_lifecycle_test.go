package host

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestLimaManagementRequiresAuthenticatedBrowserOwner(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	request := json.RawMessage(`{"request":{"action":"sandbox-manage","operation":"stop","id":"not-managed","caller":"owner"}}`)
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		got, handled := r.RPC(team.WithRPCCaller(t.Context(), caller), "dispatch", request)
		if !handled || got.Error == nil || !strings.Contains(got.Error.Message, "profile owner") {
			t.Fatalf("unexpected sandbox management authorization for caller %d", caller)
		}
	}
	got, handled := r.RPC(team.WithRPCCaller(t.Context(), team.BrowserOwner), "dispatch", request)
	if !handled || got.Error == nil || !strings.Contains(got.Error.Message, "registered Godbot Lima") {
		t.Fatal("the owner did not reach the managed registration check")
	}
}
