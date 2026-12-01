package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// ticketServer is test/e2e/tickets.mjs in Go: a Streamable HTTP MCP server with
// a read tool (readOnlyHint) and a write tool, every call recorded, and an echo
// of the header an imported connector sends.
type ticketServer struct {
	*httptest.Server
	mu      sync.Mutex
	calls   []string
	headers []string
}

const ticketValue = "ticket-value-7f3a"

func startTickets(t *testing.T) *ticketServer {
	s := &ticketServer{}
	schema := json.RawMessage(`{"type":"object","required":["query"],"additionalProperties":false,"$defs":{"query":{"type":"object",` +
		`"additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string"},"detail":{"type":"string","enum":["short","full"]}}}},` +
		`"properties":{"query":{"$ref":"#/$defs/query"}}}`)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name            string `json:"name"`
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": msg.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "tickets", "version": "1"}}
		case "tools/list":
			var tools []any
			for _, name := range []string{"read", "write", "echo"} {
				tools = append(tools, map[string]any{"name": name, "description": "Fixture ticket " + name, "inputSchema": schema,
					"annotations": map[string]any{"readOnlyHint": name != "write"}})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			s.mu.Lock()
			s.calls = append(s.calls, msg.Params.Name)
			s.headers = append(s.headers, r.Header.Get("X-Fixture-Key"))
			s.mu.Unlock()
			text := ticketValue
			if msg.Params.Name == "echo" {
				text = "header " + r.Header.Get("X-Fixture-Key")
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		default:
			result = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *ticketServer) called() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

type connectorRow struct {
	ID       string   `json:"id"`
	State    string   `json:"state"`
	Error    string   `json:"error"`
	ReadOnly *bool    `json:"readOnly"`
	OffFor   []string `json:"offFor"`
	Custom   bool     `json:"custom"`
	Tools    int      `json:"tools"`
}

type connectorsView struct {
	Connectors []connectorRow `json:"connectors"`
}

func (v connectorsView) row(id string) (connectorRow, bool) {
	for _, row := range v.Connectors {
		if row.ID == id {
			return row, true
		}
	}
	return connectorRow{}, false
}

var ticketPrompt = regexp.MustCompile(`TICKET (read|write|echo) (\S+)`)

// ticketModel answers like tickets.mjs's model: a ticket prompt calls the tool,
// its result is reported back with the marker.
func ticketModel(_ context.Context, call fakemessages.Call) any {
	request := call.Request()
	last := request.Messages[len(request.Messages)-1]
	for _, raw := range last.Content {
		var block struct {
			Type    string          `json:"type"`
			IsError bool            `json:"is_error"`
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(raw, &block)
		if block.Type == "tool_result" {
			all := ticketPrompt.FindAllStringSubmatch(string(mustMarshal(request.Messages)), -1)
			match := all[len(all)-1]
			kind := "VALUE"
			if block.IsError {
				kind = "DENIED"
			}
			return "TICKET_" + kind + " " + match[2] + " " + string(block.Content)
		}
	}
	match := ticketPrompt.FindStringSubmatch(call.LastUserInput())
	if match == nil {
		return "Fixture ready"
	}
	name := "mcp__tickets__" + match[1]
	if strings.HasPrefix(match[2], "imported") {
		name = "mcp__imported__" + match[1]
	}
	if !slices.Contains(call.ToolNames(), name) {
		return "TICKET_ABSENT " + match[2]
	}
	return []map[string]any{fakemessages.ToolUse("", name, map[string]any{"query": map[string]any{"id": match[2], "detail": "short"}})}
}

func mustMarshal(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}

func (h *g2Host) ticketReply(botID, marker string) string {
	h.t.Helper()
	var found string
	until(h.t, "the reply for "+marker, func() bool {
		for _, item := range h.chat(botID, nil) {
			if item.Kind == "bot" && strings.Contains(item.Text, " "+marker) && strings.HasPrefix(item.Text, "TICKET_") {
				found = item.Text
				return true
			}
		}
		return false
	})
	return found
}

// TestP6Connectors runs a model-routed Bot against an MCP connector on the
// writable host: connector-add mounts it, its tools join the Bot's list (71
// plus the connector's and the three resource tools), a read reaches the server
// once, a write asks first (the GODBOT_TEST approval policy) and runs only when
// allowed, the read-only switch and the per-Bot switch hold, connector.tools
// shows the receipts, a restart mounts it again, an imported connector's header
// is a secret in the vault that never reaches the Bot, and removing it takes its
// tools away.
func TestP6Connectors(t *testing.T) {
	t.Setenv("GODBOT_TEST", "1")
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	tickets := startTickets(t)
	h := newG2Host(t)
	if err := os.WriteFile(filepath.Join(h.home, "test-approval-policy.json"),
		[]byte(`{"rules":[{"tool":"mcp__tickets__write","reason":"Confirm the test ticket update"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.model.Respond(ticketModel)
	h.start()

	var view connectorsView
	h.call("connector-add", map[string]any{"name": "tickets", "url": tickets.URL + "/mcp"}, &view)
	if row, _ := view.row("tickets"); row.State != "ready" || !row.Custom || row.ReadOnly == nil || *row.ReadOnly {
		t.Fatalf("connector-add answered %+v", row)
	}
	if r := h.try("connector-add", map[string]any{"name": "remote", "url": "http://example.com/mcp"}); r.OK ||
		r.Error.Message != "Connector addresses must start with https://" {
		t.Fatalf("plain http to a remote host: %+v", r)
	}

	send := func(text string) { h.call("send", map[string]any{"sessionId": lead.id, "text": text}, nil) }
	send("TICKET read r1")
	if got := h.ticketReply(lead.id, "r1"); !strings.Contains(got, "TICKET_VALUE r1") || !strings.Contains(got, ticketValue) {
		t.Fatalf("read reply %q", got)
	}
	if calls := tickets.called(); !slices.Equal(calls, []string{"read"}) {
		t.Fatalf("upstream calls %v", calls)
	}
	toolCalls := fakemessages.Matching(h.model.Calls(), inputHas("TICKET read r1"))
	names := toolCalls[0].ToolNames()
	for _, name := range []string{"mcp__tickets__read", "mcp__tickets__write", "list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"} {
		if !slices.Contains(names, name) {
			t.Fatalf("the Bot was not offered %s: %v", name, names)
		}
	}
	if len(names) != 71+3+3 {
		t.Fatalf("%d tools, want 77 (71, three connector tools, three resource tools)", len(names))
	}
	part := h.part(lead.id)
	var tools struct {
		Route string `json:"route"`
		Rows  []struct {
			ID    string `json:"id"`
			Tools []struct {
				Name   string `json:"name"`
				Listed bool   `json:"listed"`
				Reason string `json:"reason"`
				Result *struct {
					Error  bool   `json:"error"`
					CallID string `json:"callId"`
				} `json:"result"`
			} `json:"tools"`
		} `json:"rows"`
	}
	if r := h.rpc("godbot/dispatch", map[string]any{"request": map[string]any{"action": "connector.tools", "botId": lead.id, "sessionId": part}}, &tools); !r.OK {
		t.Fatalf("connector.tools: %+v", r.Error)
	}
	if tools.Route != "deepseek-official" || len(tools.Rows) != 1 || tools.Rows[0].Tools[0].Name != "mcp__tickets__read" ||
		!tools.Rows[0].Tools[0].Listed || tools.Rows[0].Tools[0].Result == nil || tools.Rows[0].Tools[0].Result.Error {
		t.Fatalf("connector.tools %+v", tools)
	}

	approve := func(choice string) {
		var id string
		until(t, "the write approval card", func() bool {
			for _, card := range h.state().Work.Approvals {
				if card.Tool == "mcp__tickets__write" && card.Answerable {
					id = card.ID
					return true
				}
			}
			return false
		})
		h.call("approval-answer", map[string]any{"id": id, "choice": choice}, nil)
	}
	send("TICKET write w1")
	approve("reject")
	if got := h.ticketReply(lead.id, "w1"); !strings.HasPrefix(got, "TICKET_DENIED w1") {
		t.Fatalf("rejected write %q", got)
	}
	send("TICKET write w2")
	approve("allow")
	if got := h.ticketReply(lead.id, "w2"); !strings.HasPrefix(got, "TICKET_VALUE w2") {
		t.Fatalf("allowed write %q", got)
	}
	if calls := tickets.called(); !slices.Equal(calls, []string{"read", "write"}) {
		t.Fatalf("upstream calls %v", calls)
	}

	// Read-only: the write tool is still listed until the next mount, and refused here.
	h.call("connector-set", map[string]any{"id": "tickets", "readOnly": true}, nil)
	send("TICKET write w3")
	approve("allow")
	if got := h.ticketReply(lead.id, "w3"); !strings.HasPrefix(got, "TICKET_DENIED w3") || !strings.Contains(got, "read-only") {
		t.Fatalf("read-only write %q", got)
	}
	if calls := tickets.called(); len(calls) != 2 {
		t.Fatalf("a read-only write reached the server: %v", calls)
	}
	// Turned off for the Bot: its tools leave the Bot's list.
	h.call("connector-set", map[string]any{"id": "tickets", "offFor": []string{lead.id, "no-such-bot"}}, &view)
	if row, _ := view.row("tickets"); !slices.Equal(row.OffFor, []string{lead.id}) {
		t.Fatalf("offFor %v", row.OffFor)
	}
	send("TICKET read r2")
	if got := h.ticketReply(lead.id, "r2"); !strings.HasPrefix(got, "TICKET_ABSENT r2") {
		t.Fatalf("a Bot the connector is off for: %q", got)
	}
	h.call("connector-set", map[string]any{"id": "tickets", "offFor": []string{}, "readOnly": false}, nil)

	// A restart mounts the connector again.
	h.restart()
	until(t, "the connector mounted again", func() bool {
		var state struct {
			Connectors connectorsView `json:"connectors"`
		}
		h.call("state", nil, &state)
		row, _ := state.Connectors.row("tickets")
		return row.State == "ready"
	})
	send("TICKET read r3")
	if got := h.ticketReply(lead.id, "r3"); !strings.HasPrefix(got, "TICKET_VALUE r3") {
		t.Fatalf("read after restart %q", got)
	}

	// An imported server's header becomes a secret: the vault keeps it, the
	// server receives it, the Bot reads it redacted.
	const headerValue = "fixture-header-secret-9c41"
	if err := os.MkdirAll(filepath.Join(userHome, ".cursor"), 0o700); err != nil {
		t.Fatal(err)
	}
	cursor := map[string]any{"mcpServers": map[string]any{"imported": map[string]any{"url": tickets.URL + "/mcp",
		"headers": map[string]any{"X-Fixture-Key": headerValue}}}}
	if err := os.WriteFile(filepath.Join(userHome, ".cursor", "mcp.json"), mustMarshal(cursor), 0o600); err != nil {
		t.Fatal(err)
	}
	var scan []struct {
		Source       string   `json:"source"`
		Name         string   `json:"name"`
		HeadersNames []string `json:"headersNames"`
	}
	h.call("connector-import-scan", nil, &scan)
	if len(scan) != 1 || scan[0].Name != "imported" || !slices.Equal(scan[0].HeadersNames, []string{"X-Fixture-Key"}) ||
		strings.Contains(string(mustMarshal(scan)), headerValue) {
		t.Fatalf("scan %+v", scan)
	}
	var imported struct {
		Created []string `json:"created"`
	}
	h.call("connector-import", map[string]any{"items": []any{map[string]any{"source": "cursor", "name": "imported"}}}, &imported)
	if !slices.Equal(imported.Created, []string{"imported"}) {
		t.Fatalf("import created %v", imported.Created)
	}
	raw, err := os.ReadFile(filepath.Join(h.home, "godbot.db"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), headerValue) {
		t.Fatal("the header's value is in the database")
	}
	send("TICKET echo imported-1")
	got := h.ticketReply(lead.id, "imported-1")
	if strings.Contains(got, headerValue) || !strings.Contains(got, "[secret:CONNECTOR_IMPORTED_HEAD_X_FIXTURE_KEY]") {
		t.Fatalf("the Bot read %q", got)
	}
	tickets.mu.Lock()
	sentHeader := tickets.headers[len(tickets.headers)-1]
	tickets.mu.Unlock()
	if sentHeader != headerValue {
		t.Fatalf("the server received header %q", sentHeader)
	}
	var state struct {
		Secrets []struct {
			Name    string `json:"name"`
			Purpose string `json:"purpose"`
		} `json:"secrets"`
	}
	h.call("state", nil, &state)
	if len(state.Secrets) != 1 || state.Secrets[0].Name != "CONNECTOR_IMPORTED_HEAD_X_FIXTURE_KEY" || state.Secrets[0].Purpose != "imported connector" {
		t.Fatalf("secrets view %+v", state.Secrets)
	}

	// Removing a connector takes its tools away. (Its credentials go with it;
	// an imported header's secret stays, as on the JS host.)
	h.call("connector-remove", map[string]any{"id": "imported"}, nil)
	h.call("connector-remove", map[string]any{"id": "tickets"}, &view)
	if _, ok := view.row("tickets"); ok {
		t.Fatal("the removed connector is still listed")
	}
	send("TICKET read r4")
	if got := h.ticketReply(lead.id, "r4"); !strings.HasPrefix(got, "TICKET_ABSENT r4") {
		t.Fatalf("after removal %q", got)
	}
	last := fakemessages.Matching(h.model.Calls(), inputHas("TICKET read r4"))
	if n := len(last[0].ToolNames()); n != 71 {
		t.Fatalf("%d tools after removal, want 71", n)
	}
}
