package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

func TestDiagnosticsBrowserErrorsFromRPC(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	service := NewService(NewRepository(nil, root), Config{})
	reply := service.Call(t.Context(), BrowserOwner, Request{Endpoint: "diagnostics", Payload: json.RawMessage(`{
		"clientErrors": [
			{"time":123,"level":"warn","text":"Reload failed ?token=synthetic-diagnostic-value"},
			{"time":1.234e3,"text":"Exponential timestamp"},
			{"time":-1.7,"text":"Fractional timestamp"},
			{"time":"123","text":"Invalid timestamp string"},
			{"time":true,"text":"Invalid timestamp boolean"},
			{"time":null,"text":"Invalid timestamp null"},
			{"text":"Invalid timestamp missing"}
		]
	}`)})
	if !reply.OK {
		t.Fatalf("diagnostics: %v", reply.Error)
	}
	markdown := (*reply.Value).(object)["markdown"].(string)
	for _, want := range []string{
		"Recent browser errors (3)",
		"1970-01-01T00:00:00.123Z WARN browser Reload failed ?token=[hidden]",
		"1970-01-01T00:00:01.234Z ERROR browser Exponential timestamp",
		"1969-12-31T23:59:59.999Z ERROR browser Fractional timestamp",
	} {
		if !strings.Contains(markdown, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(markdown, "synthetic-diagnostic-value") || strings.Contains(markdown, "Invalid timestamp") {
		t.Error("diagnostic report included an unredacted value or an invalid timestamp")
	}
}

func TestDiagnosticsAfterStoreReadError(t *testing.T) {
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	root, err := os.OpenRoot(home.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	service := NewService(NewRepository(home, root), Config{})
	if _, err := home.Main.Exec("ALTER TABLE meta RENAME TO saved_meta"); err != nil {
		t.Fatal(err)
	}
	reply := service.Call(t.Context(), BrowserOwner, Request{Endpoint: "hello"})
	if reply.Error == nil || reply.Error.Code != "bot/internal" {
		t.Fatalf("expected a store read error, got %#v", reply)
	}
	if _, err := home.Main.Exec("ALTER TABLE saved_meta RENAME TO meta"); err != nil {
		t.Fatal(err)
	}
	reply = service.Call(t.Context(), BrowserOwner, Request{Endpoint: "diagnostics-log"})
	if !reply.OK || !strings.Contains((*reply.Value).(string), "[store] could not read the Godbot data store") {
		t.Fatalf("missing store read warning in diagnostics-log: %#v", reply)
	}
}

type diagnosticsScenario struct {
	Home    string          `json:"home"`
	Secrets []SecretValue   `json:"-"`
	Raw     []object        `json:"secrets"`
	Earlier []string        `json:"earlier"`
	Steps   []object        `json:"steps"`
	Facts   DiagnosticFacts `json:"facts"`
}

func roundTrip(t *testing.T, value any) any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	json.Unmarshal(data, &out)
	return out
}

// withoutTable drops the facts table: the frozen host's facts describe its own
// process (Node, DSH), the rest of the Markdown must match.
func withoutTable(markdown string) string {
	var lines []string
	for _, line := range strings.Split(markdown, "\n") {
		if !strings.HasPrefix(line, "|") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// The same synthetic events and negatives through the frozen JS module
// (scripts/go-rewrite/diagnostics-reference.mjs) and this port give the same
// entries, order, totals, Markdown, log text, clearing and log file.
func TestDiagnosticsMatchFrozenJS(t *testing.T) {
	var scenario diagnosticsScenario
	data, err := os.ReadFile("testdata/diagnostics/scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &scenario); err != nil {
		t.Fatal(err)
	}
	for _, s := range scenario.Raw {
		scenario.Secrets = append(scenario.Secrets, SecretValue{Name: str(s["name"]), Value: str(s["value"])})
	}
	var expected struct {
		Results []object `json:"results"`
	}
	data, _ = os.ReadFile("testdata/diagnostics/expected-js-0.2.71.json")
	if err := json.Unmarshal(data, &expected); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "logs", "diagnostics.jsonl")
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(strings.Join(scenario.Earlier, "\n")+"\n"), 0o600)
	var now int64
	open := func() *Diagnostics {
		d := OpenDiagnostics(path)
		d.home = scenario.Home
		d.now = func() time.Time { return time.UnixMilli(now) }
		d.SetRedactor(secretRedactor(scenario.Secrets))
		return d
	}
	d := open()
	var results []object
	for _, step := range scenario.Steps {
		if at, ok := step["at"].(float64); ok {
			now = int64(at)
		}
		switch str(step["op"]) {
		case "note":
			fields := map[string]any{}
			for key, value := range obj(step["fields"]) {
				fields[key] = value
			}
			d.Note(str(step["text"]), fields)
		case "warn":
			d.Warn(str(step["text"]), "")
		case "report":
			report := d.Report(DiagnosticFacts{}, obj(step["body"]), "")
			results = append(results, object{"op": "report", "entries": report["entries"], "total": report["total"],
				"markdown": report["markdown"], "issuesUrl": report["issuesUrl"],
				"fixedFactsMarkdown": reportMarkdown(scenario.Facts, diagnosticClient{}, d.Entries(), nil)})
		case "log":
			results = append(results, object{"op": "log", "text": d.LogText()})
		case "clear":
			d.Clear()
			results = append(results, object{"op": "clear", "value": true})
		case "file":
			text, _ := os.ReadFile(path)
			lines := []any{}
			for _, line := range strings.Split(string(text), "\n") {
				if line == "" {
					continue
				}
				var parsed any
				if json.Unmarshal([]byte(line), &parsed) != nil {
					parsed = object{"unparsed": line}
				}
				lines = append(lines, parsed)
			}
			results = append(results, object{"op": "file", "lines": lines})
			d.Close()
			d = open()
		case "reopen":
			d.Close()
			d = open()
		default:
			t.Fatalf("unknown op %v", step["op"])
		}
	}
	if len(results) != len(expected.Results) {
		t.Fatalf("%d results, JS gave %d", len(results), len(expected.Results))
	}
	for i, want := range expected.Results {
		got := roundTrip(t, results[i]).(map[string]any)
		wantMap := roundTrip(t, want).(map[string]any)
		if got["op"] == "report" {
			got["markdown"] = withoutTable(got["markdown"].(string))
			wantMap["markdown"] = withoutTable(wantMap["markdown"].(string))
		}
		for key := range wantMap {
			if !reflect.DeepEqual(got[key], wantMap[key]) {
				g, _ := json.MarshalIndent(got[key], "", " ")
				w, _ := json.MarshalIndent(wantMap[key], "", " ")
				t.Fatalf("result %d (%s) %s differs:\n go: %.1500s\n js: %.1500s", i, got["op"], key, g, w)
			}
		}
	}
}
