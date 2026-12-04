package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

func TestStrictACPArmsBeforeAnyPossiblePromptWrite(t *testing.T) {
	ctx := context.Background()
	storageErr := errors.New("attempt journal is unavailable")
	writeErr := io.ErrShortWrite
	armed, writes := false, 0
	proto := &acpProto{caps: acpCaps{image: false}}
	proto.peer = newPeer(func(raw []byte) error {
		writes++
		mustEqual(t, "armed at write", armed, true)
		if !strings.Contains(string(raw), `"method":"session/prompt"`) {
			t.Fatalf("unexpected RPC %s", raw)
		}
		return writeErr
	})
	session := &acpSession{proto: proto, strict: true, sessionID: "native-session"}
	if err := session.promptStrict(ctx, []Input{TextInput("task")}, func(context.Context) error { return storageErr }); !errors.Is(err, storageErr) {
		t.Fatalf("failed storage hook: %v", err)
	}
	mustEqual(t, "writes when journal is unavailable", writes, 0)
	if err := session.promptStrict(ctx, []Input{{Type: "image", Data: "aW1hZ2U="}}, func(context.Context) error {
		t.Fatal("unsupported attachment reached the dispatch hook")
		return nil
	}); err == nil {
		t.Fatal("accepted an unsupported image attachment")
	}
	err := session.promptStrict(ctx, []Input{TextInput("task")}, func(context.Context) error {
		armed = true
		return nil
	})
	if !DeliveryUnknown(err) || !errors.Is(err, writeErr) {
		t.Fatalf("a partial write should leave delivery unknown: %v", err)
	}
	mustEqual(t, "possible prompt writes", writes, 1)
}

func TestStrictACPLoadDoesNotCreateOrDropMCP(t *testing.T) {
	var calls []string
	var p *peer
	p = newPeer(func(raw []byte) error {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				SessionID  string
				MCPServers []map[string]any
			}
		}
		must(t, json.Unmarshal(raw, &req))
		calls = append(calls, req.Method)
		mustEqual(t, "method", req.Method, "session/load")
		mustEqual(t, "native session", req.Params.SessionID, "bound")
		if len(req.Params.MCPServers) != 1 {
			t.Fatal("attempt lost the required MCP tools")
		}
		p.handleLine(append(append([]byte(`{"jsonrpc":"2.0","id":`), req.ID...), []byte(`,"error":{"code":-32602,"message":"unknown session"}}`)...))
		return nil
	})
	a := &acpProto{caps: acpCaps{mcp: "http"}}
	_, err := a.load(context.Background(), p, OpenOptions{
		StrictACP: true, ResumeID: "bound", MCP: &MCP{URL: "http://127.0.0.1/mcp", Token: "test-token"},
	})
	if err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("load failure: %v", err)
	}
	mustEqual(t, "number of requests", len(calls), 1)
}

func TestStrictACPFreshBindingSendsOnlyClaimedInput(t *testing.T) {
	h := newRunner(t, map[string]Launch{acpRoute: fakeLaunch(t, "fake-acp.mjs", "--agy-modes")}, nil)
	server := newTeamServer(t)
	var dispatched []Record
	turn := Turn{
		SessionID: "conversation", TurnID: "turn", Route: acpRoute, Model: "default",
		Preset: ReadOnly, Cwd: t.TempDir(), MCP: server.mcp(),
		Messages:      []llm.Message{msg("old", llm.RoleUser, "show-mode")},
		ACPProfileKey: "profile-generation",
		ACPInput:      []llm.Message{msg("new", llm.RoleUser, "current request")},
		BeforeACPPrompt: func(_ context.Context, record Record) error {
			dispatched = append(dispatched, record)
			return nil
		},
	}
	mustEqual(t, "turn status", h.run(turn).Status, "completed")
	output := turnText(h.recorder(turn.SessionID), turn.TurnID)
	if !strings.Contains(output, "current request") || strings.Contains(output, "mode:") {
		t.Fatalf("fresh binding received the wrong input: %q", output)
	}
	mustEqual(t, "number of accepted journal barriers", len(dispatched), 1)
	mustEqual(t, "profile key", dispatched[0].ACPProfileKey, turn.ACPProfileKey)
	if dispatched[0].NativeID == "" || h.lastRecord(turn.SessionID).NativeID != "" {
		t.Fatal("the strict record was not scoped exclusively to the dispatch hook")
	}
}

func TestStrictACPDoesNotMistakeApprovalModeForReadOnly(t *testing.T) {
	server := newTeamServer(t)
	_, err := Open(context.Background(), definition(t, acpRoute), fakeLaunch(t, "fake-acp.mjs"), OpenOptions{
		StrictACP: true, Cwd: t.TempDir(), MCP: server.mcp(), Preset: ReadOnly,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "does not advertise a mode for the Bot's permission preset") {
		t.Fatalf("expected a refusal when the only approval mode was ask: %v", err)
	}
}

func TestStrictACPPreparationFailureSurvivesTurnProjection(t *testing.T) {
	h := newEngineHarness(t, acpRoute, fakeLaunch(t, "fake-acp.mjs", "--reject-mcp"))
	bind := h.x.cfg.Bind
	h.x.cfg.Bind = func(ctx context.Context, id string) (Binding, bool) {
		b, ok := bind(ctx, id)
		b.StrictACP, b.ACPProfileKey = true, "test-profile-generation"
		b.Preset = ReadOnly
		return b, ok
	}
	var calls atomic.Int32
	h.x.cfg.BeforeACPPrompt = func(context.Context, string, int64, Record) error {
		calls.Add(1)
		return nil
	}
	h.prompt("strict turn")
	events := h.waitFor("the candidate preparation error", func(events []session.Event) bool {
		return len(endsOf(events)) > 0
	})
	err := endsOf(events)[0].Reason.Error
	if err == nil || !ACPPreparationFailed(err) {
		t.Fatalf("lost the positive pre-dispatch failure signal: %v", err)
	}
	mustEqual(t, "number of durable dispatches", calls.Load(), int32(0))
}
