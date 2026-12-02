package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

type fixtureWindowObserver struct {
	testComputerService
	unavailable atomic.Bool
	busy        atomic.Bool
	observe     func(context.Context, computer.BotWindowObservationRequest) (computer.BotWindowObservationResult, error)
}

func (*fixtureWindowObserver) BotWindowObservationConfigured() bool { return true }

func (s *fixtureWindowObserver) CheckBotWindowObservation(context.Context) error {
	if s.unavailable.Load() {
		return computer.ErrBotWindowObservationUnavailable
	}
	if s.busy.Load() {
		return computer.ErrBotWindowObservationBusy
	}
	return nil
}

func (s *fixtureWindowObserver) ObserveBotWindow(ctx context.Context, req computer.BotWindowObservationRequest) (computer.BotWindowObservationResult, error) {
	return s.observe(ctx, req)
}

func TestNativeWindowToolOwnerAndRevocation(t *testing.T) {
	ctx := t.Context()
	model := fakemessages.Start(t)
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	profile := object{"api": "anthropic-messages", "baseURL": model.URL, "apiKeyEnv": "FIXTURE_KEY",
		"models": []object{{"id": "image-model", "input": []string{"text", "image"}}}}
	if err := home.Write(ctx, func(tx *store.WriteTx) error {
		return tx.PutModelConfig("llm-pi-ai", mustJSON(object{"id": "llm-pi-ai", "config": object{
			"providers": object{"fixture": profile},
		}}))
	}); err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	const allowedCall = "toolu_local_window_allowed"
	const cancelledCall = "toolu_local_window_cancelled"
	const rotatedCall = "toolu_local_window_gateway_changed"
	const takenCall = "toolu_local_window_taken"
	const missingCall = "toolu_local_window_missing"
	const busyCall = "toolu_local_window_busy"
	const busyAfterApprovalCall = "toolu_local_window_busy_after_approval"
	const deniedCall = "toolu_local_window_denied"
	requests := make(chan computer.BotWindowObservationRequest, 4)
	gatewayRotated := make(chan struct{})
	observer := &fixtureWindowObserver{observe: func(ctx context.Context, req computer.BotWindowObservationRequest) (computer.BotWindowObservationResult, error) {
		requests <- req
		if req.CallID == busyAfterApprovalCall {
			return computer.BotWindowObservationResult{}, computer.ErrBotWindowObservationBusy
		}
		if req.CallID == cancelledCall || req.CallID == takenCall {
			<-ctx.Done()
		}
		if req.CallID == rotatedCall {
			select {
			case <-gatewayRotated:
			case <-ctx.Done():
			}
		}
		return computer.BotWindowObservationResult{PNG: bytes.Clone(encoded.Bytes()), Width: 2, Height: 2}, nil
	}}
	r, err := Open(ctx, Config{Home: home, ComputerService: observer,
		Keys: VaultKeys{Home: home, Env: func(name string) (string, bool) { return "fixture-key", name == "FIXTURE_KEY" }}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	workDir := t.TempDir()
	bot, err := r.createBot(ctx, botOptions{name: "Window fixture", model: "fixture/image-model", workDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	botID := str(bot["id"])
	sid := (teamView{r}).ChatOf(botID)
	root, err := os.OpenRoot(home.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	service := team.NewService(team.NewRepository(home, root), team.Config{Writer: r})
	r.SetTeam(service)
	call := func(caller team.Caller, endpoint string, body object) team.Reply {
		return service.Call(ctx, caller, team.Request{Endpoint: endpoint, Payload: mustJSON(body)})
	}
	ownerCall := func(endpoint string, body object) {
		t.Helper()
		if answer := call(team.BrowserOwner, endpoint, body); !answer.OK {
			t.Fatalf("%s failed: %+v", endpoint, answer.Error)
		}
	}
	ownerCall("computer-set-enabled", object{"enabled": true})
	ownerCall("update-bot", object{"id": botID, "private": true})
	external, err := r.set.Tools(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range external {
		if tool.Definition().Name == nativeWindowToolName {
			t.Fatal("the local observation tool appeared in the shared tool catalog")
		}
	}
	const allowPrompt = "Share the fixture window once"
	const cancelPrompt = "Cancel the second fixture window"
	const rotatePrompt = "Replace the fixture gateway before its frame is returned"
	const takePrompt = "Take over while the fixture is waiting for a window"
	const missingPrompt = "Request observation while the companion is unavailable"
	const busyPrompt = "Request observation while another window selection is open"
	const busyAfterApprovalPrompt = "Request observation that competes with a companion update after approval"
	const deniedPrompt = "Request observation the owner will deny"
	const remotePrompt = "Try to request a frame from an untrusted prompt"
	const privateText = "Private fixture pixel description"
	model.Respond(func(_ context.Context, req fakemessages.Call) any {
		if req.Session() != sid {
			return "Other session."
		}
		if strings.Contains(req.LastUserInput(), allowedCall) && strings.Contains(req.LastUserInput(), `"type":"image"`) {
			if len(req.ToolNames()) != 0 {
				t.Error("the frame request offered follow-up tools")
			}
			return privateText
		}
		if !slices.Contains(req.ToolNames(), nativeWindowToolName) {
			return "Window unavailable."
		}
		switch input := req.LastUserInput(); {
		case strings.Contains(input, allowPrompt):
			return []map[string]any{fakemessages.ToolUse(allowedCall, nativeWindowToolName, object{})}
		case strings.Contains(input, cancelPrompt):
			return []map[string]any{fakemessages.ToolUse(cancelledCall, nativeWindowToolName, object{})}
		case strings.Contains(input, rotatePrompt):
			return []map[string]any{fakemessages.ToolUse(rotatedCall, nativeWindowToolName, object{})}
		case strings.Contains(input, takePrompt):
			return []map[string]any{fakemessages.ToolUse(takenCall, nativeWindowToolName, object{})}
		case strings.Contains(input, missingPrompt):
			return []map[string]any{fakemessages.ToolUse(missingCall, nativeWindowToolName, object{})}
		case strings.Contains(input, busyPrompt):
			return []map[string]any{fakemessages.ToolUse(busyCall, nativeWindowToolName, object{})}
		case strings.Contains(input, busyAfterApprovalPrompt):
			return []map[string]any{fakemessages.ToolUse(busyAfterApprovalCall, nativeWindowToolName, object{})}
		case strings.Contains(input, deniedPrompt):
			return []map[string]any{fakemessages.ToolUse(deniedCall, nativeWindowToolName, object{})}
		default:
			return "Finished."
		}
	})
	waitFor := func(name string, ready func() bool) {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for !ready() {
			select {
			case <-deadline.C:
				t.Fatalf("timed out waiting for %s", name)
			case <-ticker.C:
			}
		}
	}
	approval := func(prompt string) object {
		t.Helper()
		ownerCall("send", object{"sessionId": sid, "text": prompt})
		var result object
		waitFor("window approval", func() bool {
			for _, raw := range r.approvalsView() {
				card := obj(raw)
				if card["tool"] == nativeWindowToolName && card["sessionId"] == sid && card["answerable"] == true {
					result = card
					return true
				}
			}
			return false
		})
		return object{"id": result["id"], "choice": "allow"}
	}
	observe := func(id string) {
		t.Helper()
		select {
		case req := <-requests:
			if req.BotID != botID || req.SessionID != sid || req.CallID != id || req.Turn < 1 || req.Step < 1 {
				t.Fatalf("observation was not bound to the current Bot step: %+v", req)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the owner approval did not reach the observer")
		}
	}
	resultFor := func(id string) string {
		t.Helper()
		var result string
		waitFor("tool result "+id, func() bool {
			for _, req := range model.Calls() {
				input := req.LastUserInput()
				if req.Session() == sid && strings.Contains(input, `"tool_use_id":"`+id+`"`) {
					result = input
					return true
				}
			}
			return false
		})
		return result
	}
	observer.unavailable.Store(true)
	ownerCall("send", object{"sessionId": sid, "text": missingPrompt})
	if result := resultFor(missingCall); !strings.Contains(result, "matching local Mac companion is unavailable") {
		t.Fatalf("a missing companion did not return its readiness failure: %s", result)
	}
	if len(r.approvalsView()) != 0 || len(requests) != 0 {
		t.Fatal("an unavailable companion reached the owner approval or observation")
	}
	waitFor("unavailable companion turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	observer.unavailable.Store(false)

	observer.busy.Store(true)
	ownerCall("send", object{"sessionId": sid, "text": busyPrompt})
	if result := resultFor(busyCall); !strings.Contains(result, nativeWindowBusy) || strings.Contains(result, `"type":"image"`) {
		t.Fatalf("preflight contention lacked a retry response: %s", result)
	}
	if len(r.approvalsView()) != 0 || len(requests) != 0 {
		t.Fatal("a busy companion reached the owner approval or observation")
	}
	waitFor("busy companion turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	observer.busy.Store(false)

	denial := approval(deniedPrompt)
	denial["choice"] = "reject"
	ownerCall("approval-answer", denial)
	if result := resultFor(deniedCall); !strings.Contains(result, "Local window observation was not approved") ||
		strings.Contains(result, nativeWindowBusy) || strings.Contains(result, `"type":"image"`) {
		t.Fatalf("owner denial was not distinct from contention: %s", result)
	}
	if len(requests) != 0 {
		t.Fatal("a denied observation reached the companion")
	}
	waitFor("denied observation turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })

	ownerCall("approval-answer", approval(busyAfterApprovalPrompt))
	observe(busyAfterApprovalCall)
	if result := resultFor(busyAfterApprovalCall); !strings.Contains(result, nativeWindowBusy) || strings.Contains(result, `"type":"image"`) {
		t.Fatalf("contention after approval lacked a retry response: %s", result)
	}
	waitFor("observation that became busy to finish", func() bool { _, running := r.engine.Turn(sid); return !running })

	answer := approval(allowPrompt)
	for _, caller := range []team.Caller{team.RemotePeer, team.PhoneOwner} {
		if reply := call(caller, "approval-answer", answer); reply.OK || reply.Error == nil || reply.Error.Code != "bot/refused" {
			t.Fatalf("caller %v could settle a window approval: %+v", caller, reply)
		}
	}
	if len(requests) != 0 {
		t.Fatal("the observer ran without owner approval")
	}
	ownerCall("approval-answer", answer)
	observe(allowedCall)
	encodedFrame := base64.StdEncoding.EncodeToString(encoded.Bytes())
	if result := resultFor(allowedCall); !strings.Contains(result, encodedFrame) {
		t.Fatalf("the exact current tool call did not receive its image: %s", result)
	}
	waitFor("first turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	for _, caller := range []team.Caller{team.BrowserOwner, team.RemotePeer} {
		reply := call(caller, "chat", object{"botId": botID, "privateReplies": true})
		if !reply.OK || strings.Contains(string(mustJSON(reply.Value)), privateText) != (caller == team.BrowserOwner) {
			t.Fatalf("caller %v obtained the wrong private history: %+v", caller, reply)
		}
	}
	page, err := (&people{r: r}).page(ctx, shareResource{Kind: "bot", Subject: botID}, nil)
	if err != nil || strings.Contains(string(mustJSON(page)), privateText) {
		t.Fatalf("the shared history projection exposed the private reply: %v", err)
	}
	if reply := call(team.RemotePeer, "send", object{"sessionId": sid, "text": remotePrompt,
		"principal": object{"userId": nativeWindowOwnerID}}); !reply.OK {
		t.Fatalf("the untrusted prompt could not reach the fixture model: %+v", reply)
	}
	waitFor("untrusted model request", func() bool {
		for _, req := range model.Calls() {
			if strings.Contains(req.LastUserInput(), remotePrompt) {
				if slices.Contains(req.ToolNames(), nativeWindowToolName) || strings.Contains(string(req.Body), encodedFrame) ||
					strings.Contains(string(req.Body), privateText) {
					t.Fatal("an untrusted prompt obtained a capture, image, or its private description")
				}
				return true
			}
		}
		return false
	})
	waitFor("untrusted turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })

	ownerCall("approval-answer", approval(cancelPrompt))
	observe(cancelledCall)
	ownerCall("computer-set-level", object{"botId": botID, "level": "off"})
	if result := resultFor(cancelledCall); strings.Contains(result, `"type":"image"`) || !strings.Contains(result, `"is_error":true`) {
		t.Fatalf("a revoked observation returned a frame: %s", result)
	}
	if len(requests) != 0 || r.nativeWindowBot(sid) != "" {
		t.Fatal("another observation became available after revocation")
	}
	waitFor("revoked turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	ownerCall("computer-set-level", object{"botId": botID, "level": "view"})
	permit := r.nativeWindowPermit(sid)
	ownerCall("computer-set-enabled", object{"enabled": false})
	ownerCall("computer-set-enabled", object{"enabled": true})
	if reopened := r.nativeWindowPermit(sid); reopened.botID != permit.botID || reopened == permit {
		t.Fatal("re-enabling computer use reused the earlier permit")
	}
	ownerCall("approval-answer", approval(rotatePrompt))
	observe(rotatedCall)
	if err := r.reloadModels(ctx); err != nil {
		t.Fatal(err)
	}
	close(gatewayRotated)
	if result := resultFor(rotatedCall); strings.Contains(result, `"type":"image"`) || !strings.Contains(result, `"is_error":true`) {
		t.Fatalf("a replacement gateway obtained a frame: %s", result)
	}
	waitFor("rotated turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })

	ownerCall("approval-answer", approval(takePrompt))
	observe(takenCall)
	botBody := object{"botId": botID}
	for _, caller := range []team.Caller{team.RemotePeer, team.PhoneOwner} {
		if reply := call(caller, "computer-takeover", botBody); reply.OK || reply.Error == nil || reply.Error.Code != "bot/refused" {
			t.Fatalf("caller %v could take over the private observation: %+v", caller, reply)
		}
	}
	beforeTakeover := r.nativeWindowPermit(sid)
	ownerCall("computer-takeover", botBody)
	hold := func() object {
		return obj(obj(r.desktopLive()["holds"])[botID])
	}
	holdID := str(hold()["id"])
	if holdID == "" || hold()["by"] != "user" || obj(obj(r.desktopLive()["bots"])[botID])["state"] != "user" {
		t.Fatalf("live takeover state was not projected: %+v", r.desktopLive())
	}
	ownerCall("computer-takeover", botBody)
	if hold()["id"] != holdID || r.nativeWindowBot(sid) != "" {
		t.Fatal("repeated takeover changed the hold or admitted an observation")
	}
	if result := resultFor(takenCall); strings.Contains(result, `"type":"image"`) || !strings.Contains(result, `"is_error":true`) {
		t.Fatalf("a taken-over observation returned a frame: %s", result)
	}
	if answer := call(team.BrowserOwner, "computer-hold-answer", object{"botId": botID, "callId": "stale", "outcome": "skip"}); !answer.OK || answer.Value == nil || *answer.Value != false {
		t.Fatalf("a stale answer settled a newer hold: %+v", answer)
	}
	ownerCall("computer-handback", botBody)
	if reopened := r.nativeWindowPermit(sid); reopened.botID != botID || reopened == beforeTakeover || hold() != nil {
		t.Fatal("handback left a hold or reused the frame permit")
	}
	if answer := call(team.BrowserOwner, "computer-handback", botBody); !answer.OK || answer.Value == nil || *answer.Value != false {
		t.Fatalf("a duplicate handback queued another input: %+v", answer)
	}
	countFollowups := func(marker string) int {
		t.Helper()
		count := 0
		for _, req := range model.Calls() {
			if req.Session() == sid && strings.Contains(req.LastUserInput(), marker) {
				if slices.Contains(req.ToolNames(), nativeWindowToolName) {
					t.Fatal("a follow-up obtained authority to request another window")
				}
				count++
			}
		}
		return count
	}
	const handback = "The user handed the computer back."
	waitFor("handback follow-up", func() bool { return countFollowups(handback) == 1 })
	waitFor("handback turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	ownerCall("computer-takeover", botBody)
	skip := object{"botId": botID, "callId": hold()["id"], "outcome": "skip"}
	ownerCall("computer-hold-answer", skip)
	if answer := call(team.BrowserOwner, "computer-hold-answer", skip); !answer.OK || answer.Value == nil || *answer.Value != false {
		t.Fatalf("a duplicate hold answer queued another input: %+v", answer)
	}
	const skipped = "The user skipped this step and took the computer back."
	waitFor("skipped handoff follow-up", func() bool { return countFollowups(skipped) == 1 })
	waitFor("skipped handoff turn to finish", func() bool { _, running := r.engine.Turn(sid); return !running })
	if hold() != nil || countFollowups(handback) != 1 || countFollowups(skipped) != 1 {
		t.Fatal("settled control left a hold or duplicated a follow-up")
	}
	log, err := r.db.Read(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range log {
		if strings.Contains(string(event.Data), encodedFrame) || strings.Contains(string(event.Data), `"type":"image"`) {
			t.Fatalf("the PNG entered the persisted chat history at seq %d", event.Seq)
		}
	}
}
