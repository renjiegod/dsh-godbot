package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

type sseHub struct {
	mu      sync.Mutex
	clients map[chan string]struct{}
}

func newSSEHub() *sseHub {
	return &sseHub{clients: map[chan string]struct{}{}}
}

func (h *sseHub) subscribe() (chan string, func()) {
	ch := make(chan string, 16)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.clients, ch)
		close(ch)
		h.mu.Unlock()
	}
}

func (h *sseHub) broadcast(event string, data any) {
	body, err := json.Marshal(data)
	if err != nil {
		return
	}
	frame := fmt.Sprintf("event: %s\ndata: %s\n\n", event, body)
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- frame:
		default:
		}
	}
}

type authState struct {
	mu      sync.Mutex
	login   [sha256.Size]byte
	session [sha256.Size]byte
	issued  bool
	cookie  string
}

func randomToken() string {
	var buf [32]byte
	_, _ = rand.Read(buf[:])
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

func newAuthState(addr string) (*authState, string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", err
	}
	tok := randomToken()
	return &authState{
		login:  sha256.Sum256([]byte(tok)),
		cookie: "godbot_session_" + port,
	}, tok, nil
}

func (a *authState) redeem(tok string) (string, bool) {
	if len(tok) != base64.RawURLEncoding.EncodedLen(32) {
		return "", false
	}
	digest := sha256.Sum256([]byte(tok))
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.issued || subtle.ConstantTimeCompare(digest[:], a.login[:]) != 1 {
		return "", false
	}
	secret := randomToken()
	a.session = sha256.Sum256([]byte(secret))
	a.login = [sha256.Size]byte{}
	a.issued = true
	return secret, true
}

func (a *authState) ok(r *http.Request) bool {
	c, err := r.Cookie(a.cookie)
	if err != nil || len(c.Value) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	digest := sha256.Sum256([]byte(c.Value))
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.issued && subtle.ConstantTimeCompare(digest[:], a.session[:]) == 1
}

func assetsHash(dir string) (string, error) {
	fsys := os.DirFS(dir)
	hash := sha256.New()
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		hash.Write([]byte(p))
		hash.Write([]byte{0})
		sum := sha256.Sum256(b)
		hash.Write(sum[:])
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func replyOK(w http.ResponseWriter, val any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "value": val})
}

func replyErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":    false,
		"error": map[string]any{"code": code, "message": msg},
	})
}

func main() {
	webDir := flag.String("web-dir", "", "Path to built internal/httpapi/web directory")
	godbotHome := flag.String("godbot-home", "", "Isolated GODBOT_HOME fixture directory")
	version := flag.String("version", "1.0.0-p1.6-e2e", "Host version")
	buildID := flag.String("build-id", "go-e2e-build", "Host buildId")
	flag.Parse()

	if *webDir == "" {
		log.Fatal("--web-dir is required")
	}
	absWebDir, err := filepath.Abs(*webDir)
	if err != nil {
		log.Fatal(err)
	}
	clientSHA, err := assetsHash(absWebDir)
	if err != nil {
		log.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	addr := ln.Addr().String()
	origin := "http://" + addr
	auth, token, err := newAuthState(addr)
	if err != nil {
		log.Fatal(err)
	}
	hub := newSSEHub()
	var liveMu sync.Mutex
	extraMainMsgs := []map[string]any{}
	liveToolStatus := ""
	replyStatus := ""

	statePayload := func() map[string]any {
		emptyObjs := map[string]any{}
		partsRunning, turns := map[string]any{}, map[string]any{}
		replyWaits := map[string]string{}
		liveMu.Lock()
		if liveToolStatus == "running" || replyStatus == "waiting" || replyStatus == "retrying" {
			partsRunning["part-main-2"] = true
			turns["part-main-2"] = map[string]any{"turn": 3}
		}
		if replyStatus == "waiting" || replyStatus == "retrying" {
			replyWaits["part-main-2"] = replyStatus
		}
		liveKey := "e2e:" + liveToolStatus + ":" + replyStatus
		liveMu.Unlock()
		return map[string]any{
			"revision":            7,
			"workspaceId":         "ws-e2e",
			"mainBotId":           "bot-main",
			"mainBotIds":          []string{"bot-main"},
			"readOnly":            "Read-only Go host preview (P1.6 E2E)",
			"liveKey":             liveKey,
			"modelsKey":           "openai/gpt-5",
			"defaultModel":        "openai/gpt-5",
			"profileDefaultModel": "openai/gpt-5",
			"models": []map[string]any{
				{"id": "openai/gpt-5", "name": "GPT-5"},
				{"id": "anthropic/claude-4", "name": "Claude 4"},
			},
			"colors":          []string{"deepseek", "blue", "cyan", "green", "violet"},
			"sections":        []map[string]any{{"id": "sec-core", "name": "Core Team", "order": 1}},
			"privateArchives": []any{},
			"agents":          []any{},
			"capabilities":    []any{},
			"secrets":         []any{},
			"secretStore":     map[string]any{"locked": false, "hasPassword": false},
			"prefs":           map[string]any{},
			"permissions":     map[string]any{"mode": "default"},
			"browser":         false,
			"memory":          true,
			"learningAvailable": map[string]any{
				"skills":   false,
				"agentsMd": false,
			},
			"botGoals":           map[string]any{},
			"im":                 map[string]any{"connections": []any{}, "platforms": []string{"telegram", "weixin", "feishu"}},
			"computer":           map[string]any{"enabled": false},
			"phone":              map[string]any{"on": false, "pairing": nil, "phones": []any{}, "status": "off"},
			"exchangeTurns":      map[string]any{},
			"questions":          map[string]any{},
			"views":              map[string]any{},
			"closedCards":        map[string]any{},
			"secretRequests":     map[string]any{},
			"connectorRequests":  map[string]any{},
			"mailRequests":       map[string]any{},
			"activity":           map[string]any{},
			"partsRunning":       partsRunning,
			"nativeTerminals":    map[string]any{},
			"newSessions":        map[string]any{},
			"emptyParts":         map[string]any{},
			"partTitles":         map[string]any{},
			"partActivity":       map[string]any{},
			"memoryNews":         map[string]any{},
			"memoryReviews":      map[string]any{},
			"learning":           map[string]any{},
			"learningSettled":    map[string]any{},
			"connectors":         map[string]any{},
			"capabilityStatuses": emptyObjs,
			"botGoalWaits":       map[string]any{},
			"imStatus":           map[string]any{},
			"imVia":              map[string]any{},
			"computerLive":       map[string]any{},
			"browserHolds":       map[string]any{},
			"btwCards":           map[string]any{},
			"sideChats":          map[string]any{},
			"work": map[string]any{
				"approvals":  []any{},
				"background": map[string]any{},
				"bots":       map[string]any{},
				"delegated":  map[string]any{},
				"replyWaits": replyWaits,
				"rooms":      map[string]any{},
				"steered":    map[string]any{},
				"turns":      turns,
				"waiting":    map[string]any{},
			},
			"bots": []map[string]any{
				{
					"id":        "bot-main",
					"name":      "Main",
					"role":      "coordinator",
					"isMain":    true,
					"main":      true,
					"sessionId": "part-main-2",
					"sectionId": "sec-core",
					"color":     "deepseek",
					"avatar":    map[string]any{"shape": "blob"},
					"model":     "openai/gpt-5",
					"segments": []map[string]any{
						{"sessionId": "part-main-1", "startedAt": 1733000000000, "endedAt": 1733001000000},
					},
					"parts": []string{"part-main-1"},
					"conversations": []map[string]any{
						{"id": "conv-arch", "head": "part-main-1", "title": "Initial bootstrap session", "parts": []string{"part-main-1"}, "endedAt": 1733001000000},
					},
					"status":    "idle",
					"createdAt": 1733000000000,
				},
				{
					"id":        "bot-worker",
					"name":      "Worker",
					"role":      "worker",
					"sessionId": "part-worker-1",
					"sectionId": "sec-core",
					"color":     "blue",
					"avatar":    map[string]any{"shape": "round"},
					"model":     "anthropic/claude-4",
					"status":    "idle",
					"createdAt": 1733000100000,
				},
			},
			"rooms": []map[string]any{
				{
					"id":        "room-dev",
					"name":      "Go Rewrite Group",
					"sessionId": "room-dev",
					"members":   []string{"bot-main", "bot-worker"},
					"sectionId": "sec-core",
					"lastAt":    1733002500000,
					"createdAt": 1733000200000,
				},
			},
			"workBoard":  map[string]any{"items": []any{}},
			"godbotHome": *godbotHome,
		}
	}

	mux := http.NewServeMux()
	withOrigin := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			if reqOrigin := r.Header.Get("Origin"); reqOrigin != "" && reqOrigin != origin {
				replyErr(w, http.StatusForbidden, "bot/forbidden", "Cross-origin request rejected")
				return
			}
			next(w, r)
		}
	}
	withSession := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if !auth.ok(r) {
				replyErr(w, http.StatusUnauthorized, "bot/forbidden", "Sign in to Godbot.")
				return
			}
			next(w, r)
		}
	}

	mux.HandleFunc("GET /api/godbot/session", withSession(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	mux.HandleFunc("POST /api/godbot/snapshot", withSession(func(w http.ResponseWriter, _ *http.Request) {
		replyOK(w, map[string]any{
			"version":          *version,
			"buildId":          *buildID,
			"clientSha256":     clientSHA,
			"workspaceRuntime": map[string]any{"mode": "standalone"},
		})
	}))

	mux.HandleFunc("POST /api/godbot/dispatch", withSession(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Args struct {
				Request struct {
					Action    string `json:"action"`
					OnlyTools bool   `json:"onlyTools"`
					SessionID string `json:"sessionId"`
					Turn      int    `json:"turn"`
					Turns     []int  `json:"turns"`
				} `json:"request"`
			} `json:"args"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyErr(w, http.StatusBadRequest, "bot/invalid", "Invalid JSON")
			return
		}
		req := body.Args.Request
		if req.Action != "execution.history" || !req.OnlyTools {
			replyErr(w, http.StatusOK, "bot/read-only", "Read-only Go host preview")
			return
		}
		liveMu.Lock()
		status := liveToolStatus
		liveMu.Unlock()
		forTurn := func(turn int) map[string]any {
			events := []map[string]any{}
			if turn == 3 && req.SessionID == "part-main-2" && status != "" {
				events = append(events,
					map[string]any{"type": "tool", "id": "tool-live-1", "status": status},
					map[string]any{"type": "tool", "id": "tool-live-2", "status": "completed"},
				)
			}
			return map[string]any{"events": events, "running": len(events) > 0 && status == "running"}
		}
		if len(req.Turns) == 0 {
			replyOK(w, forTurn(req.Turn))
			return
		}
		byTurn := map[int]any{}
		for _, turn := range req.Turns {
			byTurn[turn] = forTurn(turn)
		}
		replyOK(w, map[string]any{"byTurn": byTurn})
	}))

	mux.HandleFunc("POST /api/godbot/rpc/{method...}", withSession(func(w http.ResponseWriter, r *http.Request) {
		method := r.PathValue("method")
		switch method {
		case "godbot/slashCommands":
			replyOK(w, []any{})
		case "godbot/connect", "godbot/panel":
			replyOK(w, map[string]any{"connected": true})
		default:
			replyErr(w, http.StatusOK, "bot/read-only", "Read-only Go host preview")
		}
	}))

	mux.HandleFunc("POST /api/godbot/team", withSession(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Endpoint string         `json:"endpoint"`
			Payload  map[string]any `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			replyErr(w, http.StatusBadRequest, "bot/invalid", "Invalid JSON")
			return
		}
		switch req.Endpoint {
		case "hello":
			replyOK(w, map[string]any{
				"api":          1,
				"apiMin":       1,
				"apiMax":       1,
				"boot":         "e2e",
				"seq":          0,
				"revision":     7,
				"readOnly":     "Read-only Go host preview (P1.6 E2E)",
				"memory":       true,
				"capabilities": []string{"state", "chat", "room-chat", "feed", "notices", "chat-inline-tools", "chat-steps"},
			})
		case "notices":
			replyOK(w, map[string]any{"boot": "e2e", "seq": 0, "reset": false, "notices": []any{}})
		case "state":
			replyOK(w, statePayload())
		case "chat":
			partID, _ := req.Payload["partId"].(string)
			cursorMap, _ := req.Payload["cursor"].(map[string]any)
			if partID == "part-main-1" {
				replyOK(w, map[string]any{
					"sessionId": "part-main-1",
					"items": []map[string]any{
						{"kind": "user", "timelineId": "arch-1", "seq": 1, "turn": 1, "text": "Archived prompt from part 1", "time": 1733000100000},
						{"kind": "bot", "timelineId": "arch-2", "seq": 2, "turn": 1, "text": "Archived reply in **part-main-1**.", "time": 1733000200000},
					},
					"cursor": nil,
				})
				return
			}
			if cursorMap != nil && cursorMap["beforeSeq"] != nil {
				replyOK(w, map[string]any{
					"sessionId": "part-main-2",
					"items": []map[string]any{
						{"kind": "user", "timelineId": "old-1", "seq": 5, "turn": 1, "text": "Earlier user prompt in current part", "time": 1733001100000},
						{"kind": "bot", "timelineId": "old-2", "seq": 6, "turn": 1, "text": "Earlier assistant reply in current part", "time": 1733001200000},
					},
					"cursor": map[string]any{"part": 0},
				})
				return
			}
			liveMu.Lock()
			appended := append([]map[string]any{}, extraMainMsgs...)
			status := liveToolStatus
			reply := replyStatus
			liveMu.Unlock()
			items := []map[string]any{
				{"kind": "user", "timelineId": "m-u10", "seq": 10, "turn": 2, "text": "Step 1: Verify cookie session security", "time": 1733001600000},
				{"kind": "bot", "timelineId": "m-b10", "seq": 11, "turn": 2, "text": "HttpOnly cookie and Origin checks confirmed on loopback server.", "time": 1733001650000},
				{"kind": "user", "timelineId": "m-u11", "seq": 12, "turn": 2, "text": "Step 2: Verify embedded web asset hashing", "time": 1733001700000},
				{"kind": "bot", "timelineId": "m-b11", "seq": 13, "turn": 2, "text": "AssetsHash computes SHA-256 across index.html, app.js, app.css, and icons.", "time": 1733001750000},
				{"kind": "user", "timelineId": "m-u12", "seq": 14, "turn": 2, "text": "Step 3: Check markdown rendering & table overflow", "time": 1733001800000},
				{"kind": "bot", "timelineId": "m-b12", "seq": 15, "turn": 2, "text": "```go\npackage httpapi\n// go:embed web\n```", "time": 1733001850000},
				{"kind": "user", "timelineId": "m-u13", "seq": 16, "turn": 2, "text": "Step 4: Confirm SSE feed subscription & reconnection", "time": 1733001900000},
				{"kind": "bot", "timelineId": "m-b13", "seq": 17, "turn": 2, "text": "SSE stream stays open on `/api/godbot/team/feed` with `withCredentials: true`.", "time": 1733001950000},
				{"kind": "tool", "timelineId": "m-list-1", "seq": 18, "turn": 2, "toolId": "tool-list-1", "name": "ListFiles", "text": "internal/httpapi", "status": "completed"},
				{"kind": "tool", "timelineId": "m-list-2", "seq": 19, "turn": 2, "toolId": "tool-list-2", "name": "ListFiles", "text": "web/src", "status": "completed"},
				{"kind": "user", "timelineId": "m-1", "seq": 20, "turn": 2, "text": "Inspect the Go host contract", "time": 1733002000000},
				{"kind": "tool", "timelineId": "m-t1", "seq": 21, "turn": 2, "toolId": "tool-read-1", "name": "ReadFile", "text": "internal/httpapi/server.go", "status": "completed"},
				{"kind": "bot", "timelineId": "m-2", "seq": 22, "turn": 2, "text": "# Summary\n\nVerified [safe link](https://example.com) and inline `go:embed`.\n\n[bad](javascript:alert(1))", "time": 1733002100000},
				{"kind": "turn-status", "timelineId": "m-ts1", "seq": 23, "turn": 2, "status": "interrupted", "code": "LOCAL_AGENT_INTERRUPTED", "time": 1733002150000},
			}
			items = append(items, appended...)
			if status != "" {
				items = append(items,
					map[string]any{"kind": "tool", "timelineId": "m-live-tool-1", "seq": 25, "sessionId": "part-main-2", "turn": 3, "toolId": "tool-live-1", "name": "ReadFile", "text": "web/src/main.js", "status": status},
					map[string]any{"kind": "tool", "timelineId": "m-live-tool-2", "seq": 26, "sessionId": "part-main-2", "turn": 3, "toolId": "tool-live-2", "name": "ListFiles", "text": "web/src", "status": "completed"},
				)
			}
			if reply == "failed" {
				items = append(items, map[string]any{"kind": "turn-status", "timelineId": "m-reply-timeout", "seq": 30,
					"turn": 4, "status": "failed", "code": "TIMEOUT", "time": 1733003000000})
			}
			replyOK(w, map[string]any{
				"sessionId": "part-main-2",
				"items":     items,
				"cursor":    map[string]any{"part": 1, "beforeSeq": 20},
			})
		case "earlier":
			replyOK(w, map[string]any{
				"sessionId": "part-main-1",
				"items": []map[string]any{
					{"kind": "user", "timelineId": "part1-u1", "seq": 1, "turn": 1, "text": "Cross-part message from earlier endpoint", "time": 1733000500000},
				},
				"cursor": nil,
			})
		case "room-chat":
			replyOK(w, map[string]any{
				"sessionId": "room-dev",
				"items": []map[string]any{
					{"kind": "user", "timelineId": "r-1", "seq": 1, "text": "@Main coordinate Go rewrite status", "time": 1733002300000},
					{"kind": "post", "timelineId": "r-2", "seq": 2, "botId": "bot-main", "name": "Main", "text": "Group reply synced via Go HTTP room-chat", "time": 1733002400000},
				},
				"cursor": nil,
			})
		case "turn-process":
			replyOK(w, map[string]any{
				"running": false,
				"events": []map[string]any{
					{"type": "tool", "toolId": "tool-read-1", "name": "ReadFile", "target": "internal/httpapi/server.go", "status": "completed", "output": "package httpapi"},
				},
			})
		case "chat-tool":
			replyOK(w, map[string]any{
				"toolId": "tool-read-1",
				"name":   "ReadFile",
				"cwd":    "/workspace/godbot",
				"input":  map[string]any{"path": "internal/httpapi/server.go"},
				"output": "Full tool output from Go chat-tool endpoint",
			})
		case "bot-open-part":
			replyErr(w, http.StatusOK, "bot/read-only", "Read-only in P1")
		case "memory-list", "work-board", "work-board-list":
			replyOK(w, map[string]any{"items": []any{}, "entries": []any{}})
		case "group-rows", "delivery-list", "usage", "host-info":
			replyOK(w, map[string]any{"items": []any{}, "ok": true})
		default:
			replyErr(w, http.StatusOK, "bot/read-only", "Read-only preview")
		}
	}))

	mux.HandleFunc("GET /api/godbot/team/feed", withSession(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "event: hello\ndata: {\"revision\":7}\n\n")
		flusher.Flush()

		ch, unsub := hub.subscribe()
		defer unsub()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				_, _ = w.Write([]byte(msg))
				flusher.Flush()
			}
		}
	}))

	// Test helper route (loopback only) to emit a real SSE event during browser verification.
	mux.HandleFunc("POST /__test/emit-sse", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		text, _ := body["text"].(string)
		if text == "" {
			text = "Live pushed message via Go SSE"
		}
		liveMu.Lock()
		extraMainMsgs = append(extraMainMsgs, map[string]any{
			"kind":       "bot",
			"timelineId": "m-live-1",
			"seq":        24,
			"turn":       3,
			"text":       text,
			"time":       1733002900000,
		})
		liveMu.Unlock()
		hub.broadcast("message", map[string]any{
			"sessionId": "part-main-2",
			"botId":     "bot-main",
		})
		replyOK(w, true)
	})

	mux.HandleFunc("POST /__test/live-tools", withSession(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.Status != "running" && body.Status != "completed") {
			replyErr(w, http.StatusBadRequest, "bot/invalid", "Expected a running or completed fixture status")
			return
		}
		liveMu.Lock()
		liveToolStatus = body.Status
		liveMu.Unlock()
		hub.broadcast("chat-timeline", map[string]any{"sessionId": "part-main-2"})
		replyOK(w, true)
	}))

	mux.HandleFunc("POST /__test/reply-status", withSession(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyErr(w, http.StatusBadRequest, "bot/invalid", "Expected a fixture status")
			return
		}
		liveMu.Lock()
		replyStatus = body.Status
		liveMu.Unlock()
		hub.broadcast("live", map[string]any{})
		hub.broadcast("chat-timeline", map[string]any{"sessionId": "part-main-2"})
		replyOK(w, true)
	}))

	webFS := os.DirFS(absWebDir)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if (r.URL.Path == "/" || r.URL.Path == "/login") && r.URL.Query().Has("token") {
			w.Header().Set("Cache-Control", "no-store")
			secret, ok := auth.redeem(r.URL.Query().Get("token"))
			if !ok {
				http.Error(w, "This login link is invalid or already used.", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name:     auth.cookie,
				Value:    secret,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" || name == "login" {
			name = "index.html"
		}
		if !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(webFS, name)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, webFS, name)
	})

	srv := &http.Server{Handler: withOrigin(mux.ServeHTTP)}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		_ = srv.Close()
	}()

	readyInfo := map[string]any{
		"address":      addr,
		"origin":       origin,
		"loginUrl":     origin + "/?token=" + url.QueryEscape(token),
		"token":        token,
		"version":      *version,
		"buildId":      *buildID,
		"clientSha256": clientSHA,
	}
	encoded, _ := json.Marshal(readyInfo)
	fmt.Println(string(encoded))

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
