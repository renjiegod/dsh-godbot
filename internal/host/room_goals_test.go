package host

import (
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestGroupGoalWritesRequireAProfileOwner(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	for _, endpoint := range []string{"goal-draft", "goal-control"} {
		for _, caller := range []struct {
			typ     team.Caller
			message string
		}{
			{team.RemotePeer, "Group goals require the profile owner."},
			{team.BrowserOwner, "Unknown group chat"},
			{team.PhoneOwner, "Unknown group chat"},
		} {
			got, handled := r.Write(t.Context(), caller.typ, endpoint, object{"roomId": "unknown"})
			if !handled || got.OK || got.Error == nil || got.Error.Code != "bot/refused" || got.Error.Message != caller.message {
				t.Fatalf("%s from %v: %+v", endpoint, caller.typ, got)
			}
		}
	}
}
