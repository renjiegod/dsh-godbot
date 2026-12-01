package tools

// The golden traces compare tool names, so the Go tool lists must be the JS
// host's: these tests read every model request recorded in
// contracts/golden/release-v0.2.71 and dsh's own registrations.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
)

const goldenDir = "../../contracts/golden/release-v0.2.71"

// goldenToolSets reads the distinct tool-name sets of the recorded model
// requests, each with the scenarios it appears in.
func goldenToolSets(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(goldenDir, "*.json.gz"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden traces in %s: %v", goldenDir, err)
	}
	sets := map[string][]string{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		var trace struct {
			Scenario string `json:"scenario"`
			Entries  []struct {
				Source  string `json:"source"`
				Request struct {
					Tools []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"request"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(body, &trace); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, entry := range trace.Entries {
			if entry.Source != "model" || len(entry.Request.Tools) == 0 {
				continue
			}
			var list []string
			for _, tool := range entry.Request.Tools {
				list = append(list, tool.Name)
			}
			sort.Strings(list)
			key := strings.Join(list, ",")
			if !slices.Contains(sets[key], trace.Scenario) {
				sets[key] = append(sets[key], trace.Scenario)
			}
		}
	}
	return sets
}

type fixedSessions map[string]SessionInfo

func (f fixedSessions) Session(_ context.Context, id string) (SessionInfo, error) { return f[id], nil }

type ticketConnector struct{}

func (ticketConnector) Connector(context.Context, string) (Connector, error) {
	tool := func(name string) agent.Tool {
		return agent.ToolFunc{Schema: llm.ToolSchema{Name: name, Description: "Ticket fixture.", Parameters: json.RawMessage(`{"type":"object"}`)},
			Run: func(context.Context, agent.ToolCall) (agent.ToolResult, error) { return agent.TextResult("ok"), nil }}
	}
	return Connector{Tools: []agent.Tool{tool("mcp__tickets__read"), tool("mcp__tickets__write")}, ResourceServers: []string{"tickets"},
		Resources: func(context.Context, string, string, map[string]string) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}}, nil
}

func toolNamesOf(t *testing.T, s *Set, id string) string {
	t.Helper()
	tools, err := s.Tools(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, tool := range tools {
		list = append(list, tool.Definition().Name)
	}
	sort.Strings(list)
	return strings.Join(list, ",")
}

// TestToolNamesMatchTheGoldens: every tool list the 0.2.71 host sent for a Bot is
// one the Go Set builds: a Bot on a model (71 tools), a Bot on a local agent CLI
// (72), a Bot with an MCP connector (76). The other recorded lists are the 0.1.0
// host's in the E12 migration and a local CLI's own native list.
func TestToolNamesMatchTheGoldens(t *testing.T) {
	plain := fixedSessions{"bot": {Kind: Bot, BotID: "ada"}, "local": {Kind: Bot, BotID: "cli", Local: true}}
	s := New(Config{Sessions: plain})
	withConnector := New(Config{Sessions: plain, Connectors: ticketConnector{}})
	built := map[string]string{
		toolNamesOf(t, s, "bot"):             "a Bot on a model",
		toolNamesOf(t, s, "local"):           "a Bot on a local agent CLI",
		toolNamesOf(t, withConnector, "bot"): "a Bot with an MCP connector",
	}
	sizes := map[string]int{"a Bot on a model": 71, "a Bot on a local agent CLI": 72, "a Bot with an MCP connector": 76}
	matched := map[string]bool{}
	for set, scenarios := range goldenToolSets(t) {
		names := strings.Split(set, ",")
		switch {
		case slices.Contains(names, "automation"):
			what, ok := built[set]
			if !ok {
				t.Errorf("the 0.2.71 host's list in %v is not one the Set builds:\n%s", scenarios, describeDiff(set, built))
				continue
			}
			if len(names) != sizes[what] {
				t.Errorf("%s: %d tools", what, len(names))
			}
			matched[what] = true
			t.Logf("%s (%d tools) matches %d scenarios", what, len(names), len(scenarios))
		case slices.Contains(names, "godbot_list_members") || slices.Contains(names, "list_bots"):
			if !slices.Equal(scenarios, []string{"E12"}) {
				t.Errorf("a pre-0.2 list outside the E12 migration: %v", scenarios)
			}
		case !slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(name, "mcp__") }):
			for _, scenario := range scenarios {
				if scenario != "E1" && scenario != "E2" {
					t.Errorf("a native CLI list outside E1/E2: %v", scenarios)
				}
			}
		default:
			t.Errorf("an unclassified tool list in %v: %s", scenarios, set)
		}
	}
	for _, what := range []string{"a Bot on a model", "a Bot on a local agent CLI", "a Bot with an MCP connector"} {
		if !matched[what] {
			t.Errorf("no golden list for %s", what)
		}
	}
}

func describeDiff(set string, built map[string]string) string {
	want := strings.Split(set, ",")
	var lines []string
	for got, what := range built {
		have := strings.Split(got, ",")
		var missing, extra []string
		for _, name := range want {
			if !slices.Contains(have, name) {
				missing = append(missing, name)
			}
		}
		for _, name := range have {
			if !slices.Contains(want, name) {
				extra = append(extra, name)
			}
		}
		lines = append(lines, what+": missing "+strings.Join(missing, " ")+"; extra "+strings.Join(extra, " "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// TestToolSetsBySession: a group's own session relays only; a session outside
// the team takes dsh's built-ins Go runs, with the subagent hook.
func TestToolSetsBySession(t *testing.T) {
	sessions := fixedSessions{"room": {Kind: Relay}, "plain": {Kind: Plain}}
	hook := agent.ToolFunc{Schema: llm.ToolSchema{Name: "subagent", Parameters: json.RawMessage(`{"type":"object"}`)}}
	s := New(Config{Sessions: sessions, Subagent: hook})
	if got := toolNamesOf(t, s, "room"); got != "group_relay" {
		t.Fatalf("a group's own session: %s", got)
	}
	var want []string
	for _, schema := range Catalog().Dsh {
		if !slices.Contains(Unimplemented, schema.Name) {
			want = append(want, schema.Name)
		}
	}
	sort.Strings(want)
	if got := toolNamesOf(t, s, "plain"); got != strings.Join(want, ",") {
		t.Fatalf("a plain session:\n got %s\nwant %s", got, strings.Join(want, ","))
	}
	if !slices.Contains(want, "subagent") || !slices.Contains(want, "ask_user_question") || !slices.Contains(want, "schedule_create") {
		t.Fatal("the plain set lacks dsh's hidden-from-Bots tools")
	}
	// Every name Go leaves out is a delegation tool Godbot hides from Bots.
	for _, name := range Unimplemented {
		if !slices.Contains(DelegationTools, name) {
			t.Errorf("%s is unimplemented but not hidden from Bots", name)
		}
	}
}

// TestDshNames: the catalog names dsh 0.2.2-rc.5's built-ins as the dsh-base
// composition and the standard preset register them.
func TestDshNames(t *testing.T) {
	c := Catalog()
	if c.Source.Dsh != "0.2.2-rc.5" {
		t.Fatalf("schemas.json comes from dsh %s", c.Source.Dsh)
	}
	want := []string{"plugin_manager", "working_directory", "bash", "job_output", "job_list", "job_kill", "read", "read_image", "write", "edit",
		"glob", "grep", "skill", "list_agents", "wait_agent", "send_message", "interrupt_agent", "subagent", "subagent_fork", "workflow",
		"todo_write", "get_goal", "create_goal", "update_goal", "web_search", "web_fetch", "present", "ask_user_question",
		"schedule_create", "schedule_list", "schedule_view", "schedule_edit"}
	if got := names(c.Dsh); !slices.Equal(got, want) {
		t.Fatalf("dsh tools %v", got)
	}
	if len(c.Team) != 41 || len(c.Browser) != 13 || len(c.LocalAgent) != 1 || len(c.MCPResources) != 3 {
		t.Fatalf("team %d, browser %d, local %d, mcp %d", len(c.Team), len(c.Browser), len(c.LocalAgent), len(c.MCPResources))
	}
	// The subagent hook keeps dsh's argument names.
	var dshSubagent, required struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	_ = json.Unmarshal(mustSchema("subagent").Parameters, &dshSubagent)
	x := agent.New(agent.Config{})
	_ = json.Unmarshal(x.SubagentTool().Definition().Parameters, &required)
	for name := range dshSubagent.Properties {
		if _, ok := required.Properties[name]; !ok {
			t.Errorf("the subagent hook lacks dsh's %q", name)
		}
	}
	if !slices.Equal(dshSubagent.Required, required.Required) {
		t.Errorf("required %v, dsh %v", required.Required, dshSubagent.Required)
	}
}

// dshPackages finds the dsh install's @deepseek-ai directory.
func dshPackages() string {
	if dir := os.Getenv("DSH_PACKAGES"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	matches, _ := filepath.Glob(filepath.Join(home, ".nvm/versions/node/*/lib/node_modules/@deepseek-ai/dsh/node_modules/@deepseek-ai"))
	for _, dir := range matches {
		if raw, err := os.ReadFile(filepath.Join(dir, "dsh-tools/package.json")); err == nil && bytes.Contains(raw, []byte(`"0.2.2-rc.5"`)) {
			return dir
		}
	}
	return ""
}

// TestSchemasMatchTheReferences regenerates schemas.json from the dsh install
// and the repository's team runtime and compares it with the embedded copy.
func TestSchemasMatchTheReferences(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the generator runs on macOS and Linux")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := dshPackages()
	if dir == "" {
		t.Skip("no dsh 0.2.2-rc.5 install (set DSH_PACKAGES to its node_modules/@deepseek-ai)")
	}
	if _, err := os.Stat("../../node_modules/@deepseek-ai/dsh-tools"); err != nil {
		t.Skip("the repository's node_modules is missing (npm ci)")
	}
	cmd := exec.CommandContext(t.Context(), node, "testdata/gen-schemas.mjs", dir, "../..")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gen-schemas: %v\n%s", err, stderr.String())
	}
	var fresh, embedded any
	if err := json.Unmarshal(out, &fresh); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(schemasJSON, &embedded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fresh, embedded) {
		t.Fatal("schemas.json differs from the references; regenerate it with go generate ./internal/tools (DSH_PACKAGES set)")
	}
}
