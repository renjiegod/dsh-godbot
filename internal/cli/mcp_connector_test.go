package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
)

// The loopback team server lists a connector tool (mcp__<server>__<tool>) with
// the schema the host expanded for the CLI as it is: flattening would drop a
// property that happens to be named like a keyword. Team tools stay flattened.
func TestTeamServerKeepsConnectorSchemas(t *testing.T) {
	connector := json.RawMessage(`{"type":"object","properties":{"const":{"type":"string"},"mode":{"enum":["a"]}},"required":["const"]}`)
	team := json.RawMessage(`{"type":"object","properties":{"to":{"anyOf":[{"type":"string"},{"type":"null"}]}}}`)
	server, err := StartTeamServer(func() []llm.ToolSchema {
		return []llm.ToolSchema{{Name: "mcp__tickets__read", Parameters: connector}, {Name: "message_bot", Parameters: team}}
	}, func(context.Context, TeamCall) TeamResult { return TeamResult{} })
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	req, _ := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	req.Header.Set("Authorization", "Bearer "+server.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || len(answer.Result.Tools) != 2 {
		t.Fatalf("%+v %v", answer, err)
	}
	var kept, flat map[string]any
	_ = json.Unmarshal(answer.Result.Tools[0].InputSchema, &kept)
	_ = json.Unmarshal(answer.Result.Tools[1].InputSchema, &flat)
	if _, ok := kept["properties"].(map[string]any)["const"]; !ok {
		t.Fatalf("the connector schema lost a property: %s", answer.Result.Tools[0].InputSchema)
	}
	if to := flat["properties"].(map[string]any)["to"].(map[string]any); to["type"] != "string" || to["anyOf"] != nil {
		t.Fatalf("a team tool was not flattened: %s", answer.Result.Tools[1].InputSchema)
	}
}
