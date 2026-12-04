package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/browser"
	"github.com/renjiegod/godbot/internal/team"
)

func TestLegacyBrowserControlIsScopedToItsPairedPhone(t *testing.T) {
	if browser.FindExecutable() == "" {
		t.Skip("Chromium or Google Chrome is required")
	}
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	if err := r.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	var botID, partID string
	r.read(func(st *teamState) {
		botID = st.mainBotIDs()[0]
		partID = currentPart(st.bot(botID))
	})
	modern := func(action, lease string) (object, error) {
		return r.browserDispatch(ctx, object{"action": "browser." + action, "botId": botID, "sessionId": partID, "lease": lease})
	}
	call := func(ctx context.Context, caller team.Caller, endpoint, fault string, body object) team.Reply {
		t.Helper()
		if body == nil {
			body = object{}
		}
		body["botId"] = botID
		reply, handled := r.Write(ctx, caller, endpoint, body)
		if !handled || (fault == "" && !reply.OK) || (fault != "" && (reply.Error == nil || reply.Error.Code != fault)) {
			t.Fatalf("%s: %+v, expected error %q", endpoint, reply, fault)
		}
		return reply
	}
	phoneOne := team.WithPhoneDevice(ctx, "paired-one")
	phoneTwo := team.WithPhoneDevice(ctx, "paired-two")
	call(ctx, team.RemotePeer, "browser-frame", "bot/refused", nil)
	call(ctx, team.PhoneOwner, "browser-takeover", "bot/refused", nil)
	call(phoneOne, team.PhoneOwner, "browser-frame", "bot/not-found", nil)
	if _, err := r.browserDispatch(ctx, object{"action": "browser.open", "botId": botID, "sessionId": partID, "target": "local"}); err != nil {
		t.Fatal(err)
	}
	take, err := modern("take", "")
	if err != nil {
		t.Fatal(err)
	}
	lease := str(take["lease"])
	call(phoneOne, team.PhoneOwner, "browser-takeover", "bot/forbidden", nil)
	call(phoneOne, team.PhoneOwner, "browser-stop", "bot/forbidden", nil)
	call(phoneOne, team.PhoneOwner, "browser-give-back", "bot/forbidden", nil)
	if frame, err := modern("frame", lease); err != nil || frame["control"] != "mine" {
		t.Fatalf("a legacy operation detached the active modern viewer: %v %v", frame, err)
	}
	if _, err := modern("release", lease); err != nil {
		t.Fatal(err)
	}

	call(phoneOne, team.PhoneOwner, "browser-takeover", "", nil)
	hold := obj(r.browsers.legacyHolds()[botID])
	if hold["by"] != "user" || hold["reason"] != "takeover" || len(hold) != 3 {
		t.Fatalf("unexpected public hold: %+v", hold)
	}
	call(phoneTwo, team.PhoneOwner, "browser-give-back", "bot/forbidden", object{"deviceId": "paired-one"})
	call(ctx, team.BrowserOwner, "browser-give-back", "bot/forbidden", nil)
	call(phoneOne, team.PhoneOwner, "browser-give-back", "bot/stale", object{"callId": "retired", "outcome": "done"})
	call(phoneOne, team.PhoneOwner, "browser-give-back", "bot/invalid", object{"outcome": "unrecognized"})
	if _, err := modern("take", ""); err == nil {
		t.Fatal("a modern viewer took control of a different client's lease")
	}
	frame := obj(*call(phoneOne, team.PhoneOwner, "browser-frame", "", nil).Value)
	data, err := base64.StdEncoding.DecodeString(str(frame["data"]))
	if frame["mime"] != "image/jpeg" || err != nil || !bytes.HasPrefix(data, []byte{0xff, 0xd8}) || len(frame) != 4 {
		t.Fatalf("legacy snapshot is not the expected JPEG response: mime=%v bytes=%d err=%v", frame["mime"], len(data), err)
	}
	call(phoneOne, team.PhoneOwner, "browser-stop", "", nil)
	if reason := obj(r.browsers.legacyHolds()[botID])["reason"]; reason != "stopped" {
		t.Fatalf("stop hold reason = %v", reason)
	}
	tool, err := r.browserTool(ctx, agent.ToolCall{SessionID: partID, Name: "browser_status"})
	if err != nil || !strings.Contains(tool.Content[0].Text, "BROWSER_TAKEN_OVER") {
		t.Fatalf("Bot could access its held browser: %+v (%v)", tool, err)
	}
	call(phoneOne, team.PhoneOwner, "browser-give-back", "", nil)
	if len(r.browsers.legacyHolds()) != 0 {
		t.Fatal("legacy give-back kept the browser hold")
	}
	if _, err := modern("take", ""); err != nil {
		t.Fatalf("browser did not return to its normal control path: %v", err)
	}
}
