package host

// Connectors (plan step P6): outside services every Bot can use, as
// core/connectors/index.js and connector-tools.js ran them in the JS host. Each
// connected service's MCP server is mounted here with internal/connectors; its
// tools join every Bot's tool list as mcp__<id>__<tool> (and the three resource
// tools), local agent CLIs reach them through their loopback team server, and a
// call goes through the Bot's ordinary tool pipeline (approval cards, execution
// policies, secret redaction). Credentials are team secrets the host adds to
// each request; they never reach a Bot or a log.
//
// The JS host mounted remote servers through a local gateway so the credential
// never reached its MCP client's configuration. The Go client is in this
// process, so the gateway's rules apply in the transport directly: the
// credential is added per request, a 401 refreshes the token once, read-only
// connectors list only readOnlyHint tools and refuse other calls locally.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/tools"
)

const (
	// connectorCallTimeout is dsh-mcp-client's per-call budget.
	connectorCallTimeout = 60 * time.Second
	// connectorStartTimeout bounds one connection attempt and its first tool list.
	connectorStartTimeout  = 60 * time.Second
	connectorCheckTimeout  = 15 * time.Second
	connectorSignInTimeout = 10 * time.Minute
	maxConnectorRequests   = 20
	// reconnect policy (dsh-mcp-client RECONNECT_DEFAULTS).
	reconnectInitial  = 500 * time.Millisecond
	reconnectMax      = 30 * time.Second
	reconnectAttempts = 10
)

// errGrantChanged is connector-tools.js's refusal of a call whose grant or mount
// changed after the tool was offered.
var errGrantChanged = errors.New("此会话的连接器授权或挂载已变更，请重新检查成员工具。")

// connectorStatus is a connector's state other than ready: connecting, error,
// needs-sign-in, needs-client, off.
type connectorStatus struct {
	state string
	err   string
}

// mcpTool is one tool of a mounted server's current tool list.
type mcpTool struct {
	public, raw, description string
	input                    json.RawMessage
	bridge                   json.RawMessage
	unsupported              string
	taskRequired             bool
}

// mount is one connector's mounted server.
type mount struct {
	id         string
	fp         string
	capability *capabilitySpec
	// gen changes with every published tool list; a tool offered from an older
	// one is refused (errGrantChanged).
	gen    uint64
	client *connectors.Client
	stdio  bool
	tools  []mcpTool
	// readOnly are the readOnlyHint annotations of the last tool list, by raw name.
	readOnly     map[string]bool
	instructions string
	stop         chan struct{}
	stopOnce     sync.Once
}

// closeMount stops a mount's supervisor and closes its connection; a
// reconnect that lands after this closes its own (supervise).
func (h *connectorHub) closeMount(m *mount) {
	m.stopOnce.Do(func() { close(m.stop) })
	h.mu.Lock()
	client := m.client
	h.mu.Unlock()
	if client != nil {
		_ = client.Close()
	}
}

// connectorHub is the connectors of a running team.
type connectorHub struct {
	r        *Runtime
	oauth    *connectors.OAuth
	http     *http.Client
	clientID string // GitHub OAuth app for device sign-in
	// githubAPI is GitHub's API address (tests use a fake).
	githubAPI string
	device    connectors.DeviceEndpoints
	environ   func() []string
	userHome  func() (string, error)
	goos      string
	// catalog is the service catalog (tests point an entry at a loopback fake).
	catalog func() []connectors.Entry

	syncMu sync.Mutex // one reconcile at a time (the JS queue)

	mu        sync.Mutex
	mounts    map[string]*mount
	statuses  map[string]connectorStatus
	pendings  map[string]*pendingSignIn
	refreshes map[string]*refreshJob
	observed  map[string]*observation
	nextGen   uint64
	stopped   bool
}

func newConnectorHub(r *Runtime) *connectorHub {
	clientID := os.Getenv("GODBOT_GITHUB_OAUTH_CLIENT_ID")
	if clientID == "" {
		clientID = os.Getenv("DS_BOT_GITHUB_OAUTH_CLIENT_ID")
	}
	cimd := strings.TrimSpace(os.Getenv("GODBOT_OAUTH_CLIENT_METADATA_URL"))
	if !strings.HasPrefix(cimd, "https://") {
		cimd = ""
	}
	h := &connectorHub{r: r, http: connectors.NewHTTPClient(), clientID: clientID, githubAPI: "https://api.github.com",
		environ: os.Environ, userHome: os.UserHomeDir, goos: hostOS(),
		mounts: map[string]*mount{}, statuses: map[string]connectorStatus{}, pendings: map[string]*pendingSignIn{},
		refreshes: map[string]*refreshJob{}, observed: map[string]*observation{}}
	h.catalog = func() []connectors.Entry { return connectors.Catalog(h.clientID) }
	h.oauth = &connectors.OAuth{CIMDClientID: cimd}
	if r.cfg.ConnectorHTTP != nil {
		h.http = r.cfg.ConnectorHTTP
		h.oauth.Client = r.cfg.ConnectorHTTP
	}
	return h
}

// --- entries ---------------------------------------------------------------------

// connectorEntry is a catalog service or a connector the user added.
type connectorEntry struct {
	connectors.Entry
	custom object
}

func (e connectorEntry) isCustom() bool { return e.custom != nil }

func customEntry(id string, custom object) connectorEntry {
	about := firstString(custom["url"], custom["command"])
	return connectorEntry{Entry: connectors.Entry{ID: id, Name: str(custom["name"]), Category: "custom", About: about,
		Auth: connectors.Auth{Kind: "custom"}}, custom: custom}
}

// githubOn reports the GitHub connector (off when host-features.github is false).
func (h *connectorHub) githubOn() bool {
	return h.r.setting("host-features")["github"] != false
}

// entries are the catalog (GitHub when on) then the added connectors.
func (h *connectorHub) entries(saved object) []connectorEntry {
	var list []connectorEntry
	github := h.githubOn()
	for _, entry := range h.catalog() {
		if entry.ID == "github" && !github {
			continue
		}
		list = append(list, connectorEntry{Entry: entry})
	}
	ids := make([]string, 0, len(saved))
	for id := range saved {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if custom := obj(obj(saved[id])["custom"]); custom != nil {
			list = append(list, customEntry(id, custom))
		}
	}
	return list
}

// entryFor finds an entry by id.
func (h *connectorHub) entryFor(saved object, id string) (connectorEntry, bool) {
	for _, entry := range h.catalog() {
		if entry.ID == id {
			if id == "github" && !h.githubOn() {
				return connectorEntry{}, false
			}
			return connectorEntry{Entry: entry}, true
		}
	}
	if custom := obj(obj(saved[id])["custom"]); custom != nil {
		return customEntry(id, custom), true
	}
	return connectorEntry{}, false
}

// saved is a copy of state.connectors.
func (h *connectorHub) saved() object {
	var out object
	h.r.read(func(st *teamState) { out = cloneObject(obj(st.fields["connectors"])) })
	if out == nil {
		out = object{}
	}
	return out
}

func (h *connectorHub) known(saved object, id string) (connectorEntry, error) {
	entry, ok := h.entryFor(saved, id)
	if !ok {
		return connectorEntry{}, refused("No such connector")
	}
	return entry, nil
}

// --- credentials -------------------------------------------------------------------

// credential is what a connector signs in with: the OAuth token, the API key, or
// nothing (ok true) for one that needs none.
func (h *connectorHub) credential(entry connectorEntry) (token, key string, ok bool) {
	switch entry.Auth.Kind {
	case "none", "custom":
		return "", "", true
	case "oauth":
		token, ok = h.r.secretValue(connectors.TokenSecret(entry.ID))
		return token, "", ok
	case "key":
		key, ok = h.r.secretValue(connectors.KeySecret(entry.ID))
		return "", key, ok
	}
	return "", "", true
}

// hasCredential reports a connector that is connected (an added one always is;
// one that needs no sign-in once it was turned on).
func (h *connectorHub) hasCredential(saved object, entry connectorEntry) bool {
	if entry.isCustom() {
		return true
	}
	if entry.Auth.Kind == "none" {
		_, on := saved[entry.ID]
		return on
	}
	_, _, ok := h.credential(entry)
	return ok
}

var secretRef = regexp.MustCompile(`\$DSH_SECRET_([A-Z][A-Z0-9_]*)`)

func (h *connectorHub) resolveRefs(value string) string {
	return secretRef.ReplaceAllStringFunc(value, func(match string) string {
		value, _ := h.r.secretValue(secretRef.FindStringSubmatch(match)[1])
		return value
	})
}

// upstream is where a remote connector's requests go, with its credential
// (core/connectors upstreamOf).
func (h *connectorHub) upstream(id string) (connectors.Upstream, bool) {
	saved := h.saved()
	entry, ok := h.entryFor(saved, id)
	if !ok || !h.hasCredential(saved, entry) {
		return connectors.Upstream{}, false
	}
	address := entry.RemoteURL()
	if entry.isCustom() {
		address = str(entry.custom["url"])
	}
	if address == "" {
		return connectors.Upstream{}, false
	}
	headers := map[string]string{}
	for name, value := range entry.Headers {
		headers[name] = value
	}
	token, key, _ := h.credential(entry)
	if entry.Auth.Kind == "oauth" && token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	if entry.Auth.Kind == "key" && key != "" {
		switch {
		case entry.Auth.Header != "":
			headers[entry.Auth.Header] = entry.Auth.Prefix + key
		case entry.Auth.Query != "":
			if parsed, err := url.Parse(address); err == nil {
				query := parsed.Query()
				query.Set(entry.Auth.Query, key)
				parsed.RawQuery = query.Encode()
				address = parsed.String()
			}
		}
	}
	if entry.isCustom() {
		for name, raw := range obj(entry.custom["headers"]) {
			headers[name] = h.resolveRefs(fmt.Sprint(raw))
		}
	}
	return connectors.Upstream{URL: address, Headers: headers}, true
}

// --- mounting ------------------------------------------------------------------------

// transportFor builds the transport of one connection attempt and its
// fingerprint: what a change must re-mount for. A remote connector's credential
// is read per request, so a new token never re-mounts.
func (h *connectorHub) transportFor(saved object, entry connectorEntry) (connectors.Transport, string, bool) {
	if entry.isCustom() && str(entry.custom["command"]) != "" {
		env := connectors.ScrubbedEnv(h.environ())
		extra := map[string]string{}
		for name, raw := range obj(entry.custom["env"]) {
			value := h.resolveRefs(fmt.Sprint(raw))
			env[name] = value
			extra[name] = value
		}
		args := strs(entry.custom["args"])
		sum := sha256.Sum256(mustJSON(map[string]any{"transport": "stdio", "command": entry.custom["command"], "args": args, "env": extra}))
		return &connectors.Stdio{Command: str(entry.custom["command"]), Args: args, Env: env}, "stdio:" + hex.EncodeToString(sum[:]), true
	}
	id := entry.ID
	return &connectors.HTTP{
		Upstream: func() (connectors.Upstream, bool) { return h.upstream(id) },
		Refresh:  func(ctx context.Context) bool { return h.refresh(ctx, id) },
		SignInAgain: "The " + id + " connector needs sign-in again. Call request_connector with id " + id +
			" so the user can sign in, or ask them to sign in under Settings → Connectors.",
		Client: h.http,
		Warn: func(format string, args ...any) {
			h.r.warn("godbot: connector %s "+format, append([]any{id}, args...)...)
		},
	}, "http:" + id, false
}

// sync reconciles the mounts with the connected connectors (core/connectors
// sync): force re-mounts every one.
func (h *connectorHub) sync(force bool) {
	h.syncMu.Lock()
	defer h.syncMu.Unlock()
	if h.isStopped() {
		return
	}
	if force {
		h.mu.Lock()
		ids := make([]string, 0, len(h.mounts))
		for id := range h.mounts {
			ids = append(ids, id)
		}
		h.mu.Unlock()
		for _, id := range ids {
			h.unmount(id)
		}
	}
	saved := h.saved()
	h.mu.Lock()
	var gone []string
	for id := range h.mounts {
		if h.mounts[id].capability != nil {
			continue
		}
		if entry, ok := h.entryFor(saved, id); !ok || !h.hasCredential(saved, entry) {
			gone = append(gone, id)
		}
	}
	h.mu.Unlock()
	for _, id := range gone {
		h.unmount(id)
	}
	for _, entry := range h.entries(saved) {
		if entry.ID == "mail" || !h.hasCredential(saved, entry) {
			continue
		}
		h.mountOne(saved, entry)
	}
	h.syncCapabilities()
	h.r.liveChanged()
}

func (h *connectorHub) isStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

func (h *connectorHub) unmount(id string) {
	h.mu.Lock()
	m := h.mounts[id]
	delete(h.mounts, id)
	h.mu.Unlock()
	if m != nil {
		h.closeMount(m)
	}
}

func (h *connectorHub) setStatus(id string, status *connectorStatus) {
	h.mu.Lock()
	if status == nil {
		delete(h.statuses, id)
	} else {
		h.statuses[id] = *status
	}
	h.mu.Unlock()
	h.r.liveChanged()
}

// reason is a failure as the row shows it: secret values removed, 300 characters.
func (h *connectorHub) reason(err error) string {
	text := "error"
	if err != nil && err.Error() != "" {
		text = err.Error()
	}
	return clip(h.r.redactStored(text), 300)
}

func (h *connectorHub) mountOne(saved object, entry connectorEntry) {
	transport, fp, stdio := h.transportFor(saved, entry)
	h.mu.Lock()
	if current := h.mounts[entry.ID]; current != nil && current.fp == fp {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	h.unmount(entry.ID)
	h.setStatus(entry.ID, &connectorStatus{state: "connecting"})
	m := &mount{id: entry.ID, fp: fp, stdio: stdio, stop: make(chan struct{})}
	err := h.connect(m, transport, obj(saved[entry.ID]))
	if h.isStopped() {
		h.closeMount(m)
		return
	}
	if err != nil {
		reason := h.reason(err)
		h.mu.Lock()
		h.mounts[entry.ID] = &mount{id: entry.ID, fp: fp, stdio: stdio, stop: make(chan struct{})}
		h.mu.Unlock()
		h.setStatus(entry.ID, &connectorStatus{state: "error", err: reason})
		h.r.warn("godbot: connector %s failed: %s", entry.ID, reason)
		return
	}
	h.mu.Lock()
	h.mounts[entry.ID] = m
	h.mu.Unlock()
	h.setStatus(entry.ID, nil)
	go h.supervise(m)
	h.settleRequests(entry.ID)
}

// connect opens one connection and publishes its tool list into m.
func (h *connectorHub) connect(m *mount, transport connectors.Transport, saved object) error {
	ctx, cancel := context.WithTimeout(h.r.ctx, connectorStartTimeout)
	defer cancel()
	client, err := connectors.Connect(ctx, transport)
	if err != nil {
		_ = transport.Close()
		return err
	}
	client.OnToolsChanged = func() { h.resyncTools(m, client) }
	instructions := strings.TrimRight(client.Instructions(), " \t\r\n")
	if instructions != "" {
		instructions = "### MCP server: " + m.serverName() + "\n\n" + instructions
		if len(instructions) > 32768 {
			_ = client.Close()
			return fmt.Errorf("mcp-client(%s): server instructions exceed maxInstructionBytes (32768)", m.id)
		}
	}
	if err := h.listTools(ctx, m, client, yes(saved["readOnly"])); err != nil {
		_ = client.Close()
		return err
	}
	h.mu.Lock()
	m.client, m.instructions = client, instructions
	h.mu.Unlock()
	return nil
}

// listTools reads a server's tools and publishes them as m's next generation. A
// read-only remote connector publishes only its readOnlyHint tools.
func (h *connectorHub) listTools(ctx context.Context, m *mount, client *connectors.Client, readOnly bool) error {
	listed, err := client.ListTools(ctx)
	if err != nil {
		return err
	}
	flags := map[string]bool{}
	var next []mcpTool
	seen := map[string]bool{}
	for _, tool := range listed {
		flags[tool.Name] = tool.ReadOnly()
		public := connectors.PublicToolName(m.serverName(), tool.Name)
		if seen[public] {
			return fmt.Errorf("mcp-client(%s): server listed tool %q more than once — invalid tool list", m.id, tool.Name)
		}
		seen[public] = true
		if readOnly && !m.stdio && !tool.ReadOnly() {
			continue
		}
		input := tool.InputSchema
		if len(input) == 0 || string(input) == "null" {
			input = json.RawMessage(`{"type":"object"}`)
		}
		item := mcpTool{public: public, raw: tool.Name, description: tool.Description, input: input,
			taskRequired: tool.Execution.TaskSupport == "required"}
		if bridge, err := connectors.BridgeSchema(input); err != nil {
			item.unsupported = err.Error()
		} else {
			item.bridge = bridge
		}
		next = append(next, item)
	}
	h.mu.Lock()
	h.nextGen++
	m.gen, m.tools, m.readOnly = h.nextGen, next, flags
	h.mu.Unlock()
	return nil
}

// resyncTools follows a tools/list_changed notification.
func (h *connectorHub) resyncTools(m *mount, client *connectors.Client) {
	h.mu.Lock()
	current := h.mounts[m.id] == m && m.client == client
	h.mu.Unlock()
	if !current {
		return
	}
	ctx, cancel := context.WithTimeout(h.r.ctx, connectorStartTimeout)
	defer cancel()
	if err := h.listTools(ctx, m, client, yes(obj(h.saved()[m.id])["readOnly"])); err != nil {
		h.r.warn("godbot: connector %s tool re-sync failed: %s", m.id, h.reason(err))
	}
	h.r.liveChanged()
}

// supervise reconnects a mount whose connection was lost, with dsh-mcp-client's
// backoff; after the last attempt its tools are gone until the next re-mount.
func (h *connectorHub) supervise(m *mount) {
	attempts := 0
	connectedAt := time.Now()
	for {
		h.mu.Lock()
		client := m.client
		h.mu.Unlock()
		select {
		case <-m.stop:
			return
		case <-client.Done():
		}
		lost := client.Err()
		reason := "connection closed"
		if lost != nil {
			reason = h.reason(lost)
		}
		if time.Since(connectedAt) >= reconnectMax {
			attempts = 0
		}
		for {
			attempts++
			if attempts > reconnectAttempts {
				h.mu.Lock()
				m.tools, m.instructions = nil, ""
				h.nextGen++
				m.gen = h.nextGen
				h.mu.Unlock()
				h.r.warn("godbot: connector %s gave up after %d failed reconnect attempts: %s", m.id, reconnectAttempts, reason)
				h.r.liveChanged()
				return
			}
			delay := reconnectInitial << (attempts - 1)
			if delay > reconnectMax || delay <= 0 {
				delay = reconnectMax
			}
			h.r.warn("godbot: connector %s connection lost; reconnecting in %s (attempt %d/%d)", m.id, delay, attempts, reconnectAttempts)
			select {
			case <-m.stop:
				return
			case <-time.After(delay):
			}
			var next connectors.Transport
			var settings object
			if m.capability != nil {
				if !h.currentCapability(m.capability) {
					return
				}
				fresh, err := h.capabilityTransport(m.capability)
				if err != nil {
					reason = h.reason(err)
					continue
				}
				next = fresh
			} else {
				saved := h.saved()
				entry, ok := h.entryFor(saved, m.id)
				if !ok {
					return
				}
				next, _, _ = h.transportFor(saved, entry)
				settings = obj(saved[m.id])
			}
			if err := h.connect(m, next, settings); err != nil {
				reason = h.reason(err)
				continue
			}
			select {
			case <-m.stop:
				h.mu.Lock()
				_ = m.client.Close()
				h.mu.Unlock()
				return
			default:
			}
			connectedAt = time.Now()
			h.r.liveChanged()
			break
		}
	}
}

// start mounts the connected connectors once the team is loaded.
func (h *connectorHub) start() { go h.sync(false) }

// close unmounts everything and ends the sign-ins waiting.
func (h *connectorHub) close() {
	h.mu.Lock()
	h.stopped = true
	mounts := h.mounts
	h.mounts = map[string]*mount{}
	pendings := h.pendings
	h.pendings = map[string]*pendingSignIn{}
	h.mu.Unlock()
	for _, p := range pendings {
		p.end()
	}
	for _, m := range mounts {
		h.closeMount(m)
	}
}

// --- what a session gets ---------------------------------------------------------------

func offFor(saved object, id string) []string { return strs(obj(saved[id])["offFor"]) }

// usable reports a mount whose tools botID may use (connector-tools.js allowed):
// connected, ready, not turned off for the Bot, and not a read-only connector
// that runs a local command (nothing can filter its calls).
func (h *connectorHub) usable(saved object, m *mount, botID string) bool {
	if m == nil || m.client == nil {
		return false
	}
	if status, ok := h.statuses[m.id]; ok && status.state != "ready" {
		return false
	}
	select {
	case <-m.client.Done():
		return false
	default:
	}
	if m.capability != nil {
		return botID == m.capability.botID
	}
	if botID != "" && slices.Contains(offFor(saved, m.id), botID) {
		return false
	}
	return !(m.stdio && yes(obj(saved[m.id])["readOnly"]))
}

// Connector lists a session's connector tools (tools.Connectors).
func (h *connectorHub) Connector(ctx context.Context, sessionID string) (tools.Connector, error) {
	info, err := toolSessions{h.r}.Session(ctx, sessionID)
	if err != nil {
		return tools.Connector{}, err
	}
	saved := h.saved()
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.mounts))
	for id, m := range h.mounts {
		if m.client != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out tools.Connector
	for _, id := range ids {
		m := h.mounts[id]
		if m.capability != nil {
			if info.BotID != m.capability.botID || h.mounts[m.serverName()] != nil {
				continue
			}
		}
		out.ResourceServers = append(out.ResourceServers, m.serverName())
		if !h.usable(saved, m, info.BotID) {
			continue
		}
		for _, tool := range m.tools {
			out.Tools = append(out.Tools, connectorTool{h: h, id: id, gen: m.gen, tool: tool})
		}
	}
	if len(out.ResourceServers) > 0 {
		botID := info.BotID
		out.Resources = func(ctx context.Context, server, method string, params map[string]string) (json.RawMessage, error) {
			return h.resource(ctx, botID, server, method, params)
		}
	}
	return out, nil
}

// isTool reports a name of a mounted connector's tool.
func (h *connectorHub) isTool(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.mounts {
		for _, tool := range m.tools {
			if tool.public == name {
				return true
			}
		}
	}
	return false
}

// bridge is the schema a local agent CLI sees for a connector tool: the expanded
// input schema, or none for one the CLI transport cannot express.
func (h *connectorHub) bridge(schema llm.ToolSchema) (llm.ToolSchema, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.mounts {
		for _, tool := range m.tools {
			if tool.public == schema.Name {
				if tool.bridge == nil {
					return schema, false
				}
				schema.Parameters = tool.bridge
				return schema, true
			}
		}
	}
	return schema, true
}

// connectorTool is one connector tool as a session's tool list offers it.
type connectorTool struct {
	h    *connectorHub
	id   string
	gen  uint64
	tool mcpTool
}

func (t connectorTool) Definition() llm.ToolSchema {
	return llm.ToolSchema{Name: t.tool.public, Description: t.tool.description, Parameters: t.tool.input}
}

// Execute calls the tool on the server. A call whose grant or mount changed after
// it was offered (approval cards can take long) is refused; a read-only connector
// refuses a tool without readOnlyHint, as the JS gateway did.
func (t connectorTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	h := t.h
	info, err := toolSessions{h.r}.Session(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	saved := h.saved()
	h.mu.Lock()
	m := h.mounts[t.id]
	ok := m != nil && m.gen == t.gen && h.usable(saved, m, info.BotID)
	var client *connectors.Client
	readOnlyTool := false
	if ok {
		client, readOnlyTool = m.client, m.readOnly[t.tool.raw]
	}
	h.mu.Unlock()
	if ok && m.capability != nil && !h.currentCapability(m.capability) {
		ok = false
	}
	if !ok {
		return agent.ToolResult{}, errGrantChanged
	}
	if t.tool.taskRequired {
		return agent.ToolResult{}, connectors.Errorf("Tool %q requires task-based execution, which this bridge does not support", t.tool.raw)
	}
	if yes(obj(saved[t.id])["readOnly"]) && !readOnlyTool {
		return agent.ToolResult{}, &connectors.RPCError{Code: -32600, Message: "The " + t.id +
			" connector is read-only: this tool can change things, so it is off. Turn off the read-only switch in Settings → Connectors to use it."}
	}
	callCtx, cancel := context.WithTimeoutCause(ctx, connectorCallTimeout, context.DeadlineExceeded)
	defer cancel()
	result, err := client.CallTool(callCtx, t.tool.raw, call.Arguments)
	if err != nil {
		if ctx.Err() != nil {
			return agent.ToolResult{}, ctx.Err()
		}
		return agent.ToolResult{}, err
	}
	text := connectors.ResultText(result.Content, t.tool.raw)
	if result.IsError {
		return agent.ToolResult{}, errors.New(text)
	}
	return agent.ToolResult{Content: []llm.Block{llm.Text(text)}}, nil
}

// resource runs a resource request for a session's Bot: a server it may use,
// and an empty page from one that declared no resources (dsh-mcp-client).
func (h *connectorHub) resource(ctx context.Context, botID, server, method string, params map[string]string) (json.RawMessage, error) {
	saved := h.saved()
	h.mu.Lock()
	m := h.mounts[server]
	ok := m != nil && m.client != nil && (botID == "" || !slices.Contains(offFor(saved, server), botID))
	if m == nil {
		m = h.mounts[capabilityMountID(botID, server)]
		ok = h.usable(saved, m, botID)
	}
	var client *connectors.Client
	if ok {
		client = m.client
	}
	h.mu.Unlock()
	if ok && m.capability != nil && !h.currentCapability(m.capability) {
		ok = false
	}
	if !ok {
		return nil, fmt.Errorf("MCP resource server %q is unavailable in this agent's scope", server)
	}
	if !client.Has("resources") {
		switch method {
		case "resources/list":
			return json.RawMessage(`{"resources":[]}`), nil
		case "resources/templates/list":
			return json.RawMessage(`{"resourceTemplates":[]}`), nil
		}
	}
	var body any
	if len(params) > 0 {
		body = params
	}
	callCtx, cancel := context.WithTimeoutCause(ctx, connectorCallTimeout, context.DeadlineExceeded)
	defer cancel()
	return client.Request(callCtx, method, body)
}

// promptSection is the system prompt's MCP part (order MCP_SERVERS): the servers
// the resource tools reach, then each server's own instructions.
func (h *connectorHub) promptSection() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var names []string
	for id, m := range h.mounts {
		if m.client != nil && m.capability == nil {
			names = append(names, id)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	sections := []string{"## MCP resource servers\n\nUse list_mcp_resources, list_mcp_resource_templates, or read_mcp_resource with one of these names " +
		"as the server argument: " + jsStringify(names) + "."}
	for _, id := range names {
		if text := h.mounts[id].instructions; text != "" {
			sections = append(sections, text)
		}
	}
	return strings.Join(sections, "\n\n")
}

// --- the row view --------------------------------------------------------------------

func authView(auth connectors.Auth) object {
	var out object
	_ = decode(mustJSON(auth), &out)
	return out
}

// view is core/connectors connectorsView: one row per connector (mail apart).
func (h *connectorHub) view() object {
	saved := h.saved()
	entries := h.entries(saved)
	connected := map[string]bool{}
	for _, entry := range entries {
		connected[entry.ID] = h.hasCredential(saved, entry)
	}
	h.mu.Lock()
	rows := make([]any, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == "mail" {
			continue
		}
		rows = append(rows, h.rowLocked(saved, entry, connected[entry.ID]))
	}
	h.mu.Unlock()
	return object{"connectors": rows, "mail": mailView(saved)}
}

func (h *connectorHub) rowLocked(saved object, entry connectorEntry, connected bool) object {
	state := obj(saved[entry.ID])
	status, hasStatus := h.statuses[entry.ID]
	_, mounted := h.mounts[entry.ID]
	rowState := "off"
	switch {
	case hasStatus:
		rowState = status.state
	case connected && mounted:
		rowState = "ready"
	case connected:
		rowState = "connecting"
	}
	remote := !entry.isCustom() || str(entry.custom["url"]) != ""
	account := state["account"]
	if account == nil && entry.ID == "github" {
		account = state["login"]
	}
	offList := state["offFor"]
	if offList == nil {
		offList = []any{}
	}
	row := object{"id": entry.ID, "name": entry.Name, "category": entry.Category, "about": entry.About, "auth": authView(entry.Auth),
		"state": rowState, "account": account, "offFor": offList, "tools": 0}
	if hasStatus && status.err != "" {
		row["error"] = status.err
	}
	if remote && connected && entry.Auth.Kind != "none" {
		row["readOnly"] = yes(state["readOnly"])
	}
	if entry.isCustom() {
		row["custom"] = true
	}
	if pending := h.pendings[entry.ID]; pending != nil && pending.row != nil {
		row["pending"] = pending.row
	}
	return row
}

// mailView is the mailbox part of the view: the saved accounts, none running
// (the mailbox connector is not on this host yet).
func mailView(saved object) object {
	mail := obj(saved["mail"])
	accounts := []any{}
	for _, account := range objects(mail["accounts"]) {
		row := object{"state": "off"}
		for _, key := range []string{"id", "address", "provider", "auth", "error"} {
			if value, ok := account[key]; ok {
				row[key] = value
			}
		}
		accounts = append(accounts, row)
	}
	allowed := mail["allowedRecipients"]
	if allowed == nil {
		allowed = []any{}
	}
	noDraft := mail["noDraftFor"]
	if noDraft == nil {
		noDraft = []any{}
	}
	return object{"accounts": accounts, "google": false, "allowedRecipients": allowed, "noDraftFor": noDraft}
}
