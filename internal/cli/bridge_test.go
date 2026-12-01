package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

// bridgeHelperEnv makes the test binary run the stdio bridge, as
// `godbot mcp --bridge` does, so an ACP fixture can start it.
const bridgeHelperEnv = "GODBOT_CLI_TEST_BRIDGE"

func TestMain(m *testing.M) {
	if os.Getenv(bridgeHelperEnv) == "1" {
		os.Exit(BridgeMain(nil, os.Getenv, os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

// bridgeCommand starts this test binary as the bridge.
func bridgeCommand(t *testing.T) []string {
	env, err := exec.LookPath("env")
	if err != nil {
		t.Skip("no env program")
	}
	return []string{env, bridgeHelperEnv + "=1", os.Args[0]}
}

func messageBot() []llm.ToolSchema {
	return []llm.ToolSchema{{Name: "message_bot", Description: "Message a Bot", Parameters: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`)}}
}

// The bridge relays each line to the team server, its SSE answer (progress
// notifications, then the result) line by line, and answers what it cannot relay.
func TestBridgeRelaysTheTeamServer(t *testing.T) {
	keepalive := mcpKeepalive
	mcpKeepalive = 40 * time.Millisecond
	t.Cleanup(func() { mcpKeepalive = keepalive })
	server, err := StartTeamServer(messageBot, func(ctx context.Context, call TeamCall) TeamResult {
		time.Sleep(150 * time.Millisecond)
		return TeamResult{Text: "delivered " + string(call.Arguments)}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- BridgeMain(nil, func(k string) string {
			return map[string]string{BridgeURLEnv: server.URL, BridgeTokenEnv: server.Token}[k]
		}, inR, outW)
		outW.Close()
	}()
	lines := bufio.NewScanner(outR)
	write := func(line string) {
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		if !lines.Scan() {
			t.Fatal("the bridge closed its output")
		}
		var msg map[string]any
		if err := json.Unmarshal(lines.Bytes(), &msg); err != nil {
			t.Fatalf("line %q: %v", lines.Text(), err)
		}
		return msg
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if msg := read(); msg["id"] != 1.0 || msg["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "godbot" {
		t.Fatalf("initialize %v", msg)
	}
	write(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if msg := read(); msg["id"] != 2.0 || len(msg["result"].(map[string]any)["tools"].([]any)) != 1 {
		t.Fatalf("tools/list %v", msg)
	}
	write(`{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"message_bot","arguments":{"to":"River"},"_meta":{"progressToken":"p1"}}}`)
	sawProgress := false
	for {
		msg := read()
		if msg["method"] == "notifications/progress" {
			sawProgress = true
			continue
		}
		result := msg["result"].(map[string]any)
		text := result["content"].([]any)[0].(map[string]any)["text"]
		if msg["id"] != "call" || text != `delivered {"to":"River"}` {
			t.Fatalf("tools/call %v", msg)
		}
		break
	}
	if !sawProgress {
		t.Fatal("no progress notification came through while the call ran")
	}
	write(`not json`)
	if msg := read(); msg["error"].(map[string]any)["code"] != -32700.0 || msg["id"] != nil {
		t.Fatalf("parse error %v", msg)
	}
	inW.Close()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
	if code := BridgeMain(nil, func(string) string { return "" }, strings.NewReader(""), io.Discard); code != 1 {
		t.Fatalf("without a server the bridge exits %d", code)
	}
}

// An ACP agent without Streamable HTTP MCP (fake-acp --no-http-mcp, which spawns
// the stdio server it is given) reaches the team tools through the bridge.
func TestACPTeamToolCallsThroughTheStdioBridge(t *testing.T) {
	server, err := StartTeamServer(messageBot, func(ctx context.Context, call TeamCall) TeamResult {
		var args struct{ To string }
		_ = json.Unmarshal(call.Arguments, &args)
		return TeamResult{Text: call.Name + " delivered to " + args.To}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	mcp := server.MCP()
	mcp.StdioCommand = bridgeCommand(t)
	s, r := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs", "--no-http-mcp"), OpenOptions{MCP: mcp})
	if !s.Capabilities().TeamTools {
		t.Fatal("the session has no team tools")
	}
	for _, c := range []struct{ prompt, want string }{
		{"call-tool", "tool said: message_bot delivered to GodBot"},
		{"two-calls", "tool said: message_bot delivered to GodBot | message_bot delivered to GodBot"},
		{"team-permission", "allowed via allow-once; tool said: message_bot delivered to River"},
	} {
		start(t, s, c.prompt, c.prompt)
		r.wait(t, "the end of "+c.prompt, is(EventDone, c.prompt))
		mustEqual(t, "reply to "+c.prompt, turnText(r, c.prompt), c.want)
	}
	// Without the bridge the same agent runs with no team tools.
	plain := server.MCP()
	s2, _ := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs", "--no-http-mcp"), OpenOptions{MCP: plain})
	if s2.Capabilities().TeamTools {
		t.Fatal("an agent without HTTP MCP and without the bridge reports team tools")
	}
}
