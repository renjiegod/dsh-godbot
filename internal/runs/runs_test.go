package runs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const runID = "00000000-0000-4000-8000-000000000001"

// answer is one reply of the fake automation API.
type answer struct {
	status int
	body   string
}

// fakeAPI answers each request with the next answer for its path (the last one
// repeats) and records what it was sent.
type fakeAPI struct {
	server *httptest.Server
	mu     sync.Mutex
	script map[string][]answer
	seen   []string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{script: map[string][]answer{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, fmt.Sprintf("%s %s auth=%s type=%s body=%s", r.Method, r.URL.Path, r.Header.Get("Authorization"),
			r.Header.Get("Content-Type"), body))
		list := f.script[r.URL.Path]
		var a answer
		switch {
		case len(list) > 1:
			a, f.script[r.URL.Path] = list[0], list[1:]
		case len(list) == 1:
			a = list[0]
		default:
			a = answer{404, `{"error":"Unknown run"}`}
		}
		f.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// reset forgets the script and the requests.
func (f *fakeAPI) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = map[string][]answer{}
	f.seen = nil
}

func (f *fakeAPI) set(path string, answers ...answer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[path] = answers
	f.seen = nil
}

func (f *fakeAPI) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

type outcome struct {
	code           int
	stdout, stderr string
}

func goRun(env map[string]string, stdin string, args ...string) outcome {
	var stdout, stderr bytes.Buffer
	code := Main(args, Env{Getenv: func(k string) string { return env[k] }, Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr,
		Sleep: func(d time.Duration) { time.Sleep(d) }})
	return outcome{code, stdout.String(), stderr.String()}
}

func TestRunWaitInspectExport(t *testing.T) {
	api := newFakeAPI(t)
	env := map[string]string{"GODBOT_URL": api.server.URL, "GODBOT_TOKEN": "secret"}
	api.set("/runs", answer{200, `{"runId":"` + runID + `","state":"running","replayed":false}`})
	got := goRun(env, "", "run", "--title", "Check", "--criteria", "Receipt", "--bot", "worker", "--request-id", "req-1")
	if got.code != 0 || got.stdout != "{\n  \"runId\": \""+runID+"\",\n  \"state\": \"running\",\n  \"replayed\": false\n}\n" || got.stderr != "" {
		t.Fatalf("run: %+v", got)
	}
	if seen := api.requests(); len(seen) != 1 || seen[0] != `POST /runs auth=Bearer secret type=application/json body={"requestId":"req-1","title":"Check","criteria":"Receipt","ownerId":"worker"}` {
		t.Fatalf("run sent %q", seen)
	}
	// A request ID is made up and shown when none is given.
	got = goRun(env, "", "run", "--title", "Check", "--criteria", "Receipt")
	if got.code != 0 || !regexp.MustCompile(`^Request ID: [0-9a-f-]{36}\n$`).MatchString(got.stderr) {
		t.Fatalf("run without an ID: %+v", got)
	}
	for _, c := range []struct {
		state string
		code  int
	}{{"completed", 0}, {"failed", 1}, {"stopped", 1}, {"needs_input", 3}, {"unknown", 5}} {
		api.set("/runs/"+runID, answer{200, `{"runId":"` + runID + `","state":"` + c.state + `"}`})
		if got := goRun(env, "", "wait", runID); got.code != c.code {
			t.Fatalf("wait for %s: %+v", c.state, got)
		}
	}
	// Gateway failures are retried; a run still going past the timeout exits 4.
	api.set("/runs/"+runID, answer{503, `{"error":"Restarting"}`}, answer{200, `{"runId":"` + runID + `","state":"completed"}`})
	if got := goRun(env, "", "wait", runID, "--timeout", "5"); got.code != 0 || !strings.Contains(got.stdout, `"completed"`) {
		t.Fatalf("wait through a 503: %+v", got)
	}
	api.set("/runs/"+runID, answer{200, `{"runId":"` + runID + `","state":"running","tasks":[]}`})
	got = goRun(env, "", "wait", runID, "--timeout", "0")
	if got.code != 4 || got.stdout != "{\n  \"runId\": \""+runID+"\",\n  \"state\": \"timeout\",\n  \"tasks\": [],\n  \"reason\": \"Wait timed out. Resume using this run ID.\"\n}\n" {
		t.Fatalf("wait timeout: %+v", got)
	}
	api.set("/runs/"+runID+"/export", answer{200, `{"runId":"` + runID + `","reports":[{"evidence":"e","revision":1}]}`})
	file := filepath.Join(t.TempDir(), "evidence.json")
	got = goRun(env, "", "export", runID, "--output", file)
	saved, _ := os.ReadFile(file)
	if got.code != 0 || string(saved) != got.stdout {
		t.Fatalf("export: %+v, file %q", got, saved)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o600 {
		t.Fatalf("export file mode %v", info.Mode())
	}
	if got := goRun(env, "", "export", runID, "--output", file); got.code != 2 || got.stderr != `{"error":"EEXIST: file already exists, open '`+file+`'"}`+"\n" {
		t.Fatalf("export over a file: %+v", got)
	}
	api.set("/runs/"+runID, answer{403, `{"error":"Grant does not allow inspect"}`})
	if got := goRun(env, "", "inspect", runID); got.code != 2 || got.stderr != `{"error":"Grant does not allow inspect"}`+"\n" {
		t.Fatalf("refused inspect: %+v", got)
	}
}

// TestMatchesTheJSCommand runs bin/godbot.mjs of this checkout (the frozen
// 0.2.71 command) and the Go command on the same invocations against the same
// fake API: stdout, stderr, the exit code and the requests sent must match.
func TestMatchesTheJSCommand(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "bin", "godbot.mjs"))
	if _, err := os.Stat(script); err != nil {
		t.Skip("bin/godbot.mjs is not in this checkout")
	}
	api := newFakeAPI(t)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	os.WriteFile(tokenFile, []byte("  file-token\n"), 0o600)
	base := map[string]string{"GODBOT_URL": api.server.URL, "GODBOT_TOKEN": "env-token"}
	with := func(extra ...string) map[string]string {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for i := 0; i+1 < len(extra); i += 2 {
			env[extra[i]] = extra[i+1]
		}
		return env
	}
	running := answer{200, `{"runId":"` + runID + `","state":"running","n":1.50,"big":12345678901234567890,"text":"<a> & \u2028"}`}
	done := answer{200, `{"runId":"` + runID + `","state":"completed","tasks":[{"id":"t1","attempt":1}]}`}
	cases := []struct {
		name    string
		env     map[string]string
		answers map[string][]answer
		stdin   string
		args    []string
	}{
		{"run", base, map[string][]answer{"/runs": {running}}, "", []string{"run", "--title", "T", "--criteria", "C", "--member", "m", "--request-id", "r1"}},
		{"run json flag", base, map[string][]answer{"/runs": {running}}, "", []string{"run", "--title=T", "--criteria=C", "--json", "--request-id", "r1"}},
		{"run empty request id", base, map[string][]answer{"/runs": {running}}, "", []string{"run", "--title", "T", "--criteria", "C", "--request-id="}},
		{"run and wait", base, map[string][]answer{"/runs": {running}, "/runs/" + runID: {done}}, "", []string{"run", "--title", "T", "--criteria", "C", "--request-id", "r1", "--wait"}},
		{"run workflow", base, map[string][]answer{"/runs": {running}}, "", []string{"run", "--workflow", "wf", "--revision", "0x2", "--request-id", "r1"}},
		{"workflow revision zero", base, nil, "", []string{"run", "--workflow", "wf", "--revision", "0", "--request-id", "r1"}},
		{"workflow without id", base, nil, "", []string{"run", "--revision", "2", "--request-id", "r1"}},
		{"workflow and title", base, nil, "", []string{"run", "--workflow", "wf", "--revision", "1", "--title", "T"}},
		{"bot and member", base, nil, "", []string{"run", "--bot", "a", "--member", "b", "--title", "T", "--criteria", "C"}},
		{"run positional", base, nil, "", []string{"run", "extra", "--title", "T", "--criteria", "C"}},
		{"run missing criteria", base, nil, "", []string{"run", "--title", "T"}},
		{"missing value", base, nil, "", []string{"run", "--title"}},
		{"ambiguous value", base, nil, "", []string{"run", "--title", "--criteria", "C"}},
		{"unknown option", base, nil, "", []string{"inspect", runID, "--force"}},
		{"boolean with value", base, nil, "", []string{"run", "--wait=yes"}},
		{"unknown command", base, nil, "", []string{"bogus"}},
		{"inspect", base, map[string][]answer{"/runs/" + runID: {running}}, "", []string{"inspect", runID}},
		{"inspect bad id", base, nil, "", []string{"inspect", "not-a-run"}},
		{"inspect two ids", base, nil, "", []string{"inspect", runID, runID}},
		{"inspect with workflow", base, nil, "", []string{"inspect", runID, "--workflow", "wf"}},
		{"export", base, map[string][]answer{"/runs/" + runID + "/export": {done}}, "", []string{"export", runID}},
		{"wait done", base, map[string][]answer{"/runs/" + runID: {done}}, "", []string{"wait", runID}},
		{"wait needs input", base, map[string][]answer{"/runs/" + runID: {{200, `{"state":"needs_input"}`}}}, "", []string{"wait", runID}},
		{"wait timeout", base, map[string][]answer{"/runs/" + runID: {running}}, "", []string{"wait", runID, "--timeout", "0"}},
		{"wait bad timeout", base, nil, "", []string{"wait", runID, "--timeout", "abc"}},
		{"wait long timeout", base, nil, "", []string{"wait", runID, "--timeout", "86401"}},
		{"wait gateway", base, map[string][]answer{"/runs/" + runID: {{502, `{"error":"Bad gateway"}`}, done}}, "", []string{"wait", runID}},
		{"refused", base, map[string][]answer{"/runs/" + runID: {{403, `{"error":"Grant does not allow inspect"}`}}}, "", []string{"inspect", runID}},
		{"refused without message", base, map[string][]answer{"/runs/" + runID: {{500, `{"error":""}`}}}, "", []string{"inspect", runID}},
		{"not json", base, map[string][]answer{"/runs/" + runID: {{502, `<html><body>Bad gateway</body></html>`}}}, "", []string{"inspect", runID}},
		{"empty body", base, map[string][]answer{"/runs/" + runID: {{200, ``}}}, "", []string{"inspect", runID}},
		{"token file", with("GODBOT_TOKEN_FILE", tokenFile), map[string][]answer{"/runs/" + runID: {done}}, "", []string{"inspect", runID}},
		{"missing token file", with("GODBOT_TOKEN_FILE", filepath.Join(dir, "absent")), nil, "", []string{"inspect", runID}},
		{"no token", with("GODBOT_TOKEN", ""), nil, "", []string{"inspect", runID}},
		{"no url", with("GODBOT_URL", ""), nil, "", []string{"inspect", runID}},
		{"remote http", with("GODBOT_URL", "http://example.com"), nil, "", []string{"inspect", runID}},
		{"url with path", with("GODBOT_URL", api.server.URL+"/api"), nil, "", []string{"inspect", runID}},
		{"url with query", with("GODBOT_URL", api.server.URL+"/?x=1"), nil, "", []string{"inspect", runID}},
		{"url with user", with("GODBOT_URL", strings.Replace(api.server.URL, "http://", "http://u:p@", 1)), nil, "", []string{"inspect", runID}},
		{"run empty bot", base, map[string][]answer{"/runs": {running}}, "", []string{"run", "--title", "T", "--criteria", "C", "--bot", "", "--request-id", "r1"}},
		{"mcp", base, map[string][]answer{"/runs/" + runID: {done}, "/runs": {running}}, strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","id":"p","method":"ping"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
			`not json`,
			``,
			`[1,2]`,
			`{"jsonrpc":"1.0","id":3,"method":"ping"}`,
			`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"inspect","arguments":{"runId":"` + runID + `"}}}`,
		}, "\n") + "\n", []string{"mcp"}},
		{"mcp errors", base, map[string][]answer{"/runs": {running}}, strings.Join([]string{
			`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"delete","arguments":{}}}`,
		}, "\n"), []string{"mcp"}},
		{"mcp run", base, map[string][]answer{"/runs": {running}}, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"run","arguments":{"title":"T","criteria":"C","requestId":"r9","revision":1}}}` + "\n", []string{"mcp"}},
		{"mcp wait", base, map[string][]answer{"/runs/" + runID: {running}}, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"wait","arguments":{"runId":"` + runID + `","timeout":0}}}` + "\n", []string{"mcp"}},
		{"mcp workflow", base, map[string][]answer{"/runs": {running}}, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"run_workflow","arguments":{"workflowId":"wf","revision":1.5,"requestId":"r"}}}` + "\n", []string{"mcp"}},
	}
	uuid := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	normalize := func(text string) string { return uuid.ReplaceAllString(text, "<uuid>") }
	sortLines := func(text string) string {
		lines := strings.Split(strings.TrimSpace(text), "\n")
		sort.Strings(lines)
		return strings.Join(lines, "\n")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api.reset()
			for path, answers := range c.answers {
				api.set(path, answers...)
			}
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(node, append([]string{script}, c.args...)...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
			for k, v := range c.env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(c.stdin), &stdout, &stderr
			err := cmd.Run()
			js := outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
			if err != nil && js.code < 0 {
				t.Fatal(err)
			}
			jsSent := api.requests()
			api.reset()
			for path, answers := range c.answers {
				api.set(path, answers...)
			}
			got := goRun(c.env, c.stdin, c.args...)
			goSent := api.requests()
			if c.args[0] == "mcp" {
				js.stdout, got.stdout = sortLines(js.stdout), sortLines(got.stdout)
			}
			if got.code != js.code || normalize(got.stdout) != normalize(js.stdout) || normalize(got.stderr) != normalize(js.stderr) {
				t.Fatalf("JS  %d\nstdout %s\nstderr %s\nGo  %d\nstdout %s\nstderr %s", js.code, js.stdout, js.stderr, got.code, got.stdout, got.stderr)
			}
			if strings.Join(goSent, "\n") != strings.Join(jsSent, "\n") && normalize(strings.Join(goSent, "\n")) != normalize(strings.Join(jsSent, "\n")) {
				t.Fatalf("requests\nJS %q\nGo %q", jsSent, goSent)
			}
		})
	}
}

func TestToolDefinitionsMatchTheContract(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "contracts", "cli-mcp.json"))
	if err != nil {
		t.Skip(err)
	}
	var contract struct {
		ExitCodes map[string]int `json:"stateCodes"`
		MCP       struct {
			ProtocolVersion string `json:"protocolVersion"`
			Tools           []struct {
				Name       string   `json:"name"`
				Required   []string `json:"required"`
				Properties []string `json:"properties"`
			} `json:"tools"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(data, &contract); err != nil {
		t.Fatal(err)
	}
	for state, code := range contract.ExitCodes {
		if stateCodes[state] != code {
			t.Errorf("state %s exits %d, contract %d", state, stateCodes[state], code)
		}
	}
	if len(contract.MCP.Tools) != len(definitions) {
		t.Fatalf("%d tools, contract %d", len(definitions), len(contract.MCP.Tools))
	}
	for i, tool := range contract.MCP.Tools {
		d := definitions[i]
		properties := d.properties.Keys()
		sort.Strings(properties)
		var required []string
		for _, r := range d.required {
			required = append(required, r.(string))
		}
		if d.name != tool.Name || strings.Join(properties, ",") != strings.Join(tool.Properties, ",") || strings.Join(required, ",") != strings.Join(tool.Required, ",") {
			t.Errorf("tool %s %v %v, contract %+v", d.name, properties, required, tool)
		}
	}
}
