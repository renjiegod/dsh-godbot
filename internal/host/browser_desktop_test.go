package host

import (
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestStopDesktopInputChecksProfileOwner(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	for _, caller := range []team.Caller{team.RemotePeer, team.PhoneOwner} {
		res, handled := r.Write(t.Context(), caller, "computer-stop", object{"botId": "fixture", "deviceId": "paired-fixture"})
		if !handled || res.Error == nil || res.Error.Code != "bot/refused" {
			t.Fatalf("untrusted caller %d got %+v", caller, res)
		}
	}
	ctx := team.WithPhoneDevice(t.Context(), "paired-fixture")
	res, handled := r.Write(ctx, team.PhoneOwner, "computer-stop", object{"botId": "fixture"})
	if !handled || res.Error == nil || res.Error.Code != "bot/stale" {
		t.Fatalf("an authenticated phone with no pending request got %+v", res)
	}
}
