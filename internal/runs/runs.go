// Package runs is the godbot command line a CI runner or script uses against a
// team's automation API: run, wait, inspect, export and the mcp stdio server. It
// takes over from bin/godbot.mjs of Godbot 0.2.71 with the same commands, flags,
// JSON output, error output and exit codes (contracts/cli-mcp.json), so scripts
// written for the JS command keep working.
package runs

//lint:file-ignore ST1005 errors keep bin/godbot.mjs's messages, which the command prints as JSON

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/nodecompat"
)

// Commands are the usage lines of the automation and workspace commands
// (bin/godbot.mjs help, without the sandbox account commands the standalone host
// does not have yet); Notes is the paragraph after them.
const (
	Commands = `godbot run --title TEXT --criteria TEXT [--bot NAME_OR_ID] [--request-id ID] [--wait]
godbot run --workflow WORKFLOW_ID --revision N [--request-id ID] [--wait]
godbot wait RUN_ID [--timeout SECONDS]
godbot inspect RUN_ID
godbot export RUN_ID [--output FILE]
godbot mcp
godbot workspace backup|restore|recover|rollback --home PATH [--file ARCHIVE --password-file FILE --map FROM=TO]`
	Notes = `Use GODBOT_URL and GODBOT_TOKEN_FILE (or GODBOT_TOKEN) from the team's CI access settings.
Commands print JSON. Exit codes: 0 success, 1 failed/stopped, 2 request error,
3 needs input, 4 wait timed out, 5 result unknown. Waiting never cancels the task.`
)

// Help is the text `godbot --help` prints: these commands, then extra (the host's
// own commands), then the notes.
func Help(extra string) string {
	if extra != "" {
		return Commands + "\n" + extra + "\n\n" + Notes
	}
	return Commands + "\n\n" + Notes
}

// stateCodes are the exit codes of a waited run's final state.
var stateCodes = map[string]int{"failed": 1, "stopped": 1, "needs_input": 3, "timeout": 4, "unknown": 5}

// Env is what a command reads and writes; tests replace the parts they control.
type Env struct {
	Getenv func(string) string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Client sends the automation API requests; nil uses a client that refuses
	// redirects, as fetch's redirect: 'error' does.
	Client *http.Client
	Now    func() time.Time
	Sleep  func(time.Duration)
	NewID  func() string
	// Workspace runs `godbot workspace …` and returns its JSON result.
	Workspace func(args []string) (any, error)
	// HelpExtra lists the host's own commands in the help text.
	HelpExtra string
}

func (e *Env) defaults() {
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.Stdin == nil {
		e.Stdin = os.Stdin
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Client == nil {
		e.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Sleep == nil {
		e.Sleep = time.Sleep
	}
	if e.NewID == nil {
		e.NewID = uuid.NewString
	}
}

var errRedirect = errors.New("unexpected redirect")

// Main runs one command (args without the program name) and returns its exit code.
func Main(args []string, env Env) int {
	env.defaults()
	code, err := main(args, &env)
	if err != nil {
		// JSON.stringify({ error: error.message }) + '\n'
		env.Stderr.Write(append(jsvalue.Stringify(jsvalue.Obj("error", err.Error())), '\n'))
		return 2
	}
	return code
}

var stringOption = nodecompat.Option{String: true}

var runOptions = map[string]nodecompat.Option{
	"title": stringOption, "criteria": stringOption, "bot": stringOption, "member": stringOption,
	"workflow": stringOption, "revision": stringOption, "request-id": stringOption, "output": stringOption,
	"timeout": stringOption, "wait": {}, "json": {},
}

func main(args []string, env *Env) (int, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(env.Stdout, Help(env.HelpExtra))
		return 0, nil
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "sandbox":
		return 0, errors.New("Sandbox accounts are not available on the standalone Godbot host yet")
	case "workspace":
		if env.Workspace == nil {
			return 0, errors.New("Workspace backup is not available in this build")
		}
		result, err := env.Workspace(rest)
		if err != nil {
			return 0, err
		}
		env.Stdout.Write(append(jsvalue.Indent(result, "  "), '\n'))
		return 0, nil
	case "mcp":
		return 0, ServeMCP(env)
	}
	values, positionals, err := nodecompat.ParseArgs(rest, runOptions, true)
	if err != nil {
		return 0, err
	}
	c := &client{env: env}
	ctx := context.Background()
	var result any
	if verb == "run" {
		if len(positionals) > 0 {
			return 0, errors.New("Unexpected positional argument to run")
		}
		bot, hasBot := values.Str("bot")
		member, hasMember := values.Str("member")
		if hasBot && hasMember && bot != member {
			return 0, errors.New("--bot and --member must identify the same Bot")
		}
		owner, hasOwner := bot, hasBot
		if !hasBot {
			owner, hasOwner = member, hasMember
		}
		workflow, hasWorkflow := values.Str("workflow")
		revision, hasRevision := values.Str("revision")
		title, hasTitle := values.Str("title")
		criteria, hasCriteria := values.Str("criteria")
		isWorkflow := hasWorkflow || hasRevision
		if isWorkflow && (hasTitle || hasCriteria || hasOwner) {
			return 0, errors.New("Choose a saved workflow or an individual task")
		}
		if !isWorkflow && (title == "" || criteria == "") {
			return 0, errors.New("run requires --title and --criteria")
		}
		requestID, given := values.Str("request-id")
		if !given {
			requestID = env.NewID()
		}
		// An empty --request-id is kept, and JavaScript still reads it as missing.
		if !given || requestID == "" {
			fmt.Fprint(env.Stderr, "Request ID: "+requestID+"\n")
		}
		if isWorkflow {
			body := jsvalue.NewObject()
			body.Set("requestId", requestID)
			if hasWorkflow {
				body.Set("workflowId", workflow)
			}
			body.Set("revision", numberArg(revision, hasRevision))
			result, err = c.execute(ctx, "run_workflow", body)
		} else {
			body := jsvalue.Obj("requestId", requestID, "title", title, "criteria", criteria)
			if hasOwner {
				body.Set("ownerId", owner)
			}
			result, err = c.execute(ctx, "run", body)
		}
		if err != nil {
			return 0, err
		}
		if values.Booleans["wait"] {
			runID, given := field(result, "runId")
			text := "undefined"
			if given {
				text = jsString(runID)
			}
			fmt.Fprint(env.Stderr, "Run ID: "+text+"\n")
			wait := jsvalue.Obj("runId", runID)
			if timeout, ok := values.Str("timeout"); ok {
				wait.Set("timeout", timeout)
			}
			if result, err = c.execute(ctx, "wait", wait); err != nil {
				return 0, err
			}
		}
	} else {
		_, hasWorkflow := values.Str("workflow")
		_, hasRevision := values.Str("revision")
		if (verb != "inspect" && verb != "wait" && verb != "export") || len(positionals) != 1 || hasWorkflow || hasRevision {
			return 0, errors.New("Expected inspect, wait or export and one run ID")
		}
		call := jsvalue.Obj("runId", positionals[0])
		if timeout, ok := values.Str("timeout"); ok {
			call.Set("timeout", timeout)
		}
		if result, err = c.execute(ctx, verb, call); err != nil {
			return 0, err
		}
	}
	text := append(jsvalue.Indent(result, "  "), '\n')
	if output, ok := values.Str("output"); verb == "export" && ok && output != "" {
		if err := writeNew(output, text); err != nil {
			return 0, err
		}
	}
	env.Stdout.Write(text)
	if verb == "wait" || values.Booleans["wait"] {
		state, _ := field(result, "state")
		if text, ok := state.(string); ok {
			if code, ok := stateCodes[text]; ok {
				return code, nil
			}
		}
	}
	return 0, nil
}

// numberArg is Number(values.revision): NaN when the flag is absent.
func numberArg(text string, given bool) float64 {
	if !given {
		return math.NaN()
	}
	return jsvalue.StringNumber(text)
}

// writeNew is writeFile(path, text, { flag: 'wx', mode: 0o600 }).
func writeNew(path string, text []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nodecompat.FSError(err, "open", path)
	}
	if _, err := f.Write(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ---------------------------------------------------------------------------
// The automation API client

type client struct{ env *Env }

// requestError is a refusal with its HTTP status (error.status in JS).
type requestError struct {
	message string
	status  int
}

func (e *requestError) Error() string { return e.message }

// transportError is fetch's TypeError("fetch failed") with a cause: the request
// did not reach the host or its answer did not arrive.
type transportError struct{ cause error }

func (e *transportError) Error() string { return "fetch failed" }

// timeoutError is AbortSignal.timeout's TimeoutError.
type timeoutError struct{}

func (timeoutError) Error() string { return "The operation was aborted due to timeout" }

var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// base reads GODBOT_URL as new URL() and the checks bin/godbot.mjs made.
func (c *client) base() (*url.URL, error) {
	raw := c.env.Getenv("GODBOT_URL")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || raw == "" {
		return nil, errors.New("Invalid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme == "http" || scheme == "https") && u.Host == "" {
		return nil, errors.New("Invalid URL")
	}
	path := u.EscapedPath()
	if path == "" && (scheme == "http" || scheme == "https") {
		path = "/"
	}
	host := strings.ToLower(u.Hostname())
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || path != "/" ||
		!(scheme == "https" || (scheme == "http" && loopbackHosts[host])) {
		return nil, errors.New("Use an HTTPS service URL or a loopback HTTP address")
	}
	u.Scheme = scheme
	return u, nil
}

func (c *client) token() (string, error) {
	if file := c.env.Getenv("GODBOT_TOKEN_FILE"); file != "" {
		data, err := nodecompat.ReadFile(file)
		if err != nil {
			return "", err
		}
		return jsvalue.Trim(string(data)), nil
	}
	return c.env.Getenv("GODBOT_TOKEN"), nil
}

// request is bin/godbot.mjs request(): GET, or POST with a JSON body, under a
// timeout in milliseconds.
func (c *client) request(ctx context.Context, path string, body any, timeoutMs float64) (any, error) {
	base, err := c.base()
	if err != nil {
		return nil, err
	}
	token, err := c.token()
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("Set GODBOT_TOKEN_FILE or GODBOT_TOKEN")
	}
	target := base.ResolveReference(&url.URL{Path: path})
	limit := time.Duration(math.Max(1, math.Ceil(timeoutMs))) * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		reader = bytes.NewReader(jsvalue.Stringify(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, &transportError{err}
	}
	req.Header.Set("authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	res, err := c.env.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, timeoutError{}
		}
		return nil, &transportError{err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, timeoutError{}
		}
		return nil, &transportError{err}
	}
	value, err := jsvalue.Parse(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		obj, isObject := value.(*jsvalue.Object)
		if value == nil {
			return nil, errors.New("Cannot read properties of null (reading 'error')")
		}
		message := ""
		if isObject {
			if v, ok := obj.Get("error"); ok && truthy(v) {
				message = jsString(v)
			}
		}
		if message == "" {
			message = fmt.Sprintf("Host request failed: %d", res.StatusCode)
		}
		return nil, &requestError{message: message, status: res.StatusCode}
	}
	return value, nil
}

// truthy is JavaScript's ToBoolean for a JSON value.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// jsString is String(value) for a JSON value.
func jsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return jsvalue.FormatNumber(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	case *jsvalue.Object:
		return "[object Object]"
	case []any:
		parts := make([]string, len(t))
		for i, item := range t {
			if item != nil {
				parts[i] = jsString(item)
			}
		}
		return strings.Join(parts, ",")
	}
	return ""
}

var runIDPattern = regexp.MustCompile(`^[a-f0-9-]{36}$`)

// definitions are the five tools, also the commands execute() takes.
var definitions = []struct {
	name, description string
	properties        *jsvalue.Object
	required          []any
}{
	{"run", "Assign a task to a Bot in the authorized workspace. Reuse the same requestId when retrying.",
		jsvalue.Obj("title", str(), "criteria", str(), "ownerId", str(), "requestId", str()), []any{"title", "criteria", "requestId"}},
	{"run_workflow", "Run a saved Bot workspace workflow at its selected revision. Reuse the requestId on retries.",
		jsvalue.Obj("workflowId", str(), "revision", jsvalue.Obj("type", "integer", "minimum", 1.0), "requestId", str()), []any{"workflowId", "revision", "requestId"}},
	{"wait", "Wait for a run and its delegated tasks, or return when input, reconciliation or a timeout is reached.",
		jsvalue.Obj("runId", str(), "timeout", jsvalue.Obj("type", "number", "minimum", 0.0)), []any{"runId"}},
	{"inspect", "Read the tasks, revisions and pending interactions for a run.",
		jsvalue.Obj("runId", str()), []any{"runId"}},
	{"export", "Export the evidence and review receipts of one run.",
		jsvalue.Obj("runId", str()), []any{"runId"}},
}

func str() *jsvalue.Object { return jsvalue.Obj("type", "string") }

func defined(name string) bool {
	for _, d := range definitions {
		if d.name == name {
			return true
		}
	}
	return false
}

// hasOwn is Object.hasOwn(args, key) for any JSON value.
func hasOwn(v any, key string) bool {
	obj, ok := v.(*jsvalue.Object)
	return ok && obj.Has(key)
}

func field(v any, key string) (any, bool) {
	obj, ok := v.(*jsvalue.Object)
	if !ok {
		return nil, false
	}
	return obj.Get(key)
}

// execute is bin/godbot.mjs execute(): one command or tool call.
func (c *client) execute(ctx context.Context, name string, args any) (any, error) {
	switch name {
	case "run_workflow":
		workflow, _ := field(args, "workflowId")
		id, isString := workflow.(string)
		revision, _ := field(args, "revision")
		number, isNumber := revision.(float64)
		if !isString || jsvalue.Trim(id) == "" || !isNumber || !jsvalue.SafeInteger(number) || number < 1 {
			return nil, errors.New("A workflow ID and a positive integer revision are required")
		}
		return c.request(ctx, "/runs", args, 15000)
	case "run":
		if hasOwn(args, "workflowId") || hasOwn(args, "revision") {
			return nil, errors.New("Use run_workflow for a saved workflow")
		}
		return c.request(ctx, "/runs", args, 15000)
	}
	runIDRaw, _ := field(args, "runId")
	runID, _ := runIDRaw.(string)
	if !truthy(runIDRaw) {
		runID = ""
	} else if runID == "" {
		runID = jsString(runIDRaw)
	}
	if !defined(name) || !runIDPattern.MatchString(runID) {
		return nil, errors.New("Choose a command and a valid run ID")
	}
	resource := "/runs/" + runID
	if name != "wait" {
		if name == "export" {
			resource += "/export"
		}
		return c.request(ctx, resource, nil, 15000)
	}
	timeout, given := field(args, "timeout")
	seconds := 300.0
	if given && timeout != nil {
		seconds = jsvalue.Number(timeout)
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 || seconds > 86400 {
		return nil, errors.New("Timeout must be between 0 and 86400 seconds")
	}
	deadline := c.env.Now().Add(time.Duration(seconds * float64(time.Second)))
	var view any = jsvalue.Obj("runId", runIDRaw)
	for {
		remainingBefore := float64(deadline.Sub(c.env.Now())) / float64(time.Millisecond)
		limit := 15000.0
		if seconds != 0 {
			limit = math.Min(15000, math.Max(1, remainingBefore))
		}
		read, err := c.request(ctx, resource, nil, limit)
		if err == nil && read == nil {
			return nil, errors.New("Cannot read properties of null (reading 'state')")
		}
		if err == nil {
			view = read
			if state, _ := field(read, "state"); state != "running" {
				return read, nil
			}
		} else if !transient(err) {
			return nil, err
		}
		remaining := deadline.Sub(c.env.Now())
		if remaining <= 0 {
			out := jsvalue.NewObject()
			if obj, ok := view.(*jsvalue.Object); ok {
				out = jsvalue.Clone(obj).(*jsvalue.Object)
			}
			out.Set("state", "timeout")
			out.Set("reason", "Wait timed out. Resume using this run ID.")
			return out, nil
		}
		c.env.Sleep(min(remaining, 300*time.Millisecond))
	}
}

// transient is what wait retries: a timeout, an unreachable host, and the
// gateway answers 502, 503 and 504.
func transient(err error) bool {
	var timeout timeoutError
	var transport *transportError
	var refused *requestError
	var netErr net.Error
	switch {
	case errors.As(err, &timeout), errors.As(err, &transport):
		return true
	case errors.As(err, &refused):
		return refused.status == 502 || refused.status == 503 || refused.status == 504
	case errors.As(err, &netErr):
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// godbot mcp

// ServeMCP answers MCP JSON-RPC requests, one per line on stdin, with the five
// tools. A tool call runs while later lines are read and answers when it
// finishes; every other line is answered in turn. It returns once stdin ends and
// every answer is written.
func ServeMCP(env *Env) error {
	env.defaults()
	c := &client{env: env}
	var out sync.Mutex
	respond := func(value any) {
		line := append(jsvalue.Stringify(value), '\n')
		out.Lock()
		env.Stdout.Write(line)
		out.Unlock()
	}
	var pending sync.WaitGroup
	scanner := bufio.NewScanner(env.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		reply, call := c.handle(line)
		if call == nil {
			if reply != nil {
				respond(reply)
			}
			continue
		}
		pending.Add(1)
		go func() {
			defer pending.Done()
			respond(call())
		}()
	}
	pending.Wait()
	return nil
}

func rpcError(id any, code float64, message string) *jsvalue.Object {
	return jsvalue.Obj("jsonrpc", "2.0", "id", id, "error", jsvalue.Obj("code", code, "message", message))
}

// handle answers one line at once (nil for a notification), or returns the tool
// call that answers it.
func (c *client) handle(line string) (any, func() any) {
	parsed, err := jsvalue.Parse([]byte(line))
	if err != nil {
		return rpcError(nil, -32700, "Invalid JSON"), nil
	}
	msg, _ := parsed.(*jsvalue.Object)
	version, _ := field(parsed, "jsonrpc")
	method, isMethod := field(parsed, "method")
	_, methodIsString := method.(string)
	if msg == nil || version != "2.0" || !isMethod || !methodIsString {
		var id any
		if msg != nil {
			id, _ = msg.Get("id")
		}
		return rpcError(id, -32600, "Invalid request"), nil
	}
	id, _ := msg.Get("id")
	if id == nil {
		return nil, nil
	}
	reply := jsvalue.Obj("jsonrpc", "2.0", "id", id)
	switch method {
	case "initialize":
		reply.Set("result", jsvalue.Obj("protocolVersion", "2025-03-26", "capabilities", jsvalue.Obj("tools", jsvalue.NewObject()),
			"serverInfo", jsvalue.Obj("name", "godbot", "version", "1")))
	case "ping":
		reply.Set("result", jsvalue.NewObject())
	case "tools/list":
		tools := make([]any, 0, len(definitions))
		for _, d := range definitions {
			tools = append(tools, jsvalue.Obj("name", d.name, "description", d.description, "inputSchema",
				jsvalue.Obj("type", "object", "properties", jsvalue.Clone(d.properties), "required", jsvalue.Clone(d.required), "additionalProperties", false)))
		}
		reply.Set("result", jsvalue.Obj("tools", tools))
	case "tools/call":
		params, _ := msg.Get("params")
		name, _ := field(params, "name")
		args, given := field(params, "arguments")
		if !given || args == nil {
			args = jsvalue.NewObject()
		}
		toolName, _ := name.(string)
		return nil, func() any {
			var result any
			var err error
			if !defined(toolName) {
				err = errors.New("Unknown tool")
			} else {
				result, err = c.execute(context.Background(), toolName, args)
			}
			if err != nil {
				reply.Set("result", jsvalue.Obj("isError", true, "content", []any{jsvalue.Obj("type", "text", "text", err.Error())}))
			} else {
				reply.Set("result", jsvalue.Obj("content", []any{jsvalue.Obj("type", "text", "text", string(jsvalue.Stringify(result)))}))
			}
			return reply
		}
	default:
		reply.Set("error", jsvalue.Obj("code", -32601.0, "message", "Unknown method"))
	}
	return reply, nil
}
