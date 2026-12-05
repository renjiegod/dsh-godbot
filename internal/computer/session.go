package computer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/link"
)

const (
	lease        = 5 * time.Second
	approval     = time.Minute
	retain       = 2 * time.Minute
	terminalSize = 32 * 1024
)

type session struct {
	peer        link.Request
	id          string
	requestID   string
	state       string
	reason      string
	expires     time.Time
	ended       time.Time
	terminal    *cli.NativeTerminal
	lifetime    context.Context
	cancel      context.CancelFunc
	closed      <-chan struct{}
	inputs      sync.Mutex
	acknowledge int64
}

func (s *session) live() bool { return s.state == "pending" || s.state == "approved" }

func (s *session) view() map[string]any {
	out := map[string]any{"sessionId": s.id, "mode": "terminal", "state": s.state, "control": false, "expiresAt": s.expires.UnixMilli()}
	if s.reason != "" {
		out["reason"] = s.reason
	}
	return out
}

func (h *Host) end(s *session, reason string) <-chan struct{} {
	if !s.live() {
		return s.closed
	}
	s.state, s.reason, s.ended = "closed", reason, time.Now()
	s.cancel()
	if s.terminal != nil {
		closed := make(chan struct{})
		s.closed = closed
		h.terminalClosures.Go(func() {
			defer close(closed)
			s.terminal.Close()
		})
	}
	h.record(s, reason)
	return s.closed
}

func (h *Host) collect(now time.Time) {
	for id, s := range h.sessions {
		if s.live() && !now.Before(s.expires) {
			h.end(s, "expired")
		}
		if !s.live() && !now.Before(s.ended.Add(retain)) {
			delete(h.sessions, id)
		}
	}
}

func (h *Host) expireSessions(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			h.mu.Lock()
			h.collect(now)
			h.mu.Unlock()
		}
	}
}

func (h *Host) disconnected(device, tunnel string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sessions {
		if s.peer.DeviceID == device && s.peer.TunnelID == tunnel {
			h.end(s, "tunnel_closed")
		}
	}
}

type remoteRequest struct {
	RequestID string  `json:"requestId"`
	SessionID string  `json:"sessionId"`
	Mode      string  `json:"mode"`
	Cols      int     `json:"cols"`
	Rows      int     `json:"rows"`
	Cursor    *int    `json:"cursor"`
	WaitMS    int     `json:"waitMs"`
	Seq       int64   `json:"seq"`
	Data      *string `json:"data"`
}

func bad(code, message string) error { return &link.CallError{Code: code, Message: message} }

var requestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (h *Host) open(p remoteRequest, peer link.Request, now time.Time) (any, error) {
	if h.stopPending(now) {
		return nil, bad("HOST_STOPPING", "The owner is disabling remote access")
	}
	if !requestID.MatchString(p.RequestID) {
		return nil, bad("INVALID_PARAMS", "Invalid identifier")
	}
	switch p.Mode {
	case "desktop":
		return nil, bad("DESKTOP_UNAVAILABLE", "No graphical session")
	case "terminal":
	default:
		return nil, bad("INVALID_PARAMS", "Unknown machine mode")
	}
	for _, s := range h.sessions {
		if s.peer == peer && s.requestID == p.RequestID {
			return s.view(), nil
		}
	}
	if len(h.sessions) >= 256 {
		return nil, bad("RATE_LIMITED", "Too many recent session requests")
	}
	for _, s := range h.sessions {
		if s.live() && s.peer == peer {
			return nil, bad("BUSY", "Another session already uses this mode")
		}
	}
	lifetime, cancel := context.WithCancel(context.Background())
	s := &session{peer: peer, id: uuid.NewString(), requestID: p.RequestID, state: "pending",
		expires: now.Add(approval), lifetime: lifetime, cancel: cancel}
	if peer.AccountKind == "" && slices.Contains(h.config.grants[peer.DeviceID], "terminal") {
		s.state, s.expires = "approved", now.Add(lease)
	}
	h.sessions[s.id] = s
	h.record(s, "open")
	return s.view(), nil
}

func (h *Host) remote(ctx context.Context, method string, raw json.RawMessage, peer link.Request) (any, error) {
	if method == "computer.hello" {
		return h.hello(), nil
	}
	var p remoteRequest
	if len(raw) != 0 && json.Unmarshal(raw, &p) != nil {
		return nil, bad("INVALID_PARAMS", "Invalid computer parameters")
	}
	h.mu.Lock()
	now := time.Now()
	h.collect(now)
	if ctx.Err() != nil || h.closed {
		h.mu.Unlock()
		return nil, bad("SESSION_CLOSED", "The connection closed")
	}
	if method == "session.open" {
		defer h.mu.Unlock()
		return h.open(p, peer, now)
	}
	s := h.sessions[p.SessionID]
	if !requestID.MatchString(p.SessionID) {
		h.mu.Unlock()
		return nil, bad("INVALID_PARAMS", "Invalid identifier")
	}
	if s == nil || s.peer != peer {
		h.mu.Unlock()
		return nil, bad("SESSION_NOT_FOUND", "Unknown session")
	}
	switch method {
	case "session.close", "terminal.close":
		closed := h.end(s, "closed")
		h.mu.Unlock()
		if closed != nil {
			select {
			case <-closed:
			case <-ctx.Done():
				return nil, bad("SESSION_CLOSED", "The connection closed")
			}
		}
		return map[string]any{"ok": true}, nil
	case "session.renew", "session.status":
		if method == "session.renew" && s.state == "approved" {
			s.expires = now.Add(lease)
		}
		view := s.view()
		h.mu.Unlock()
		return view, nil
	}
	if s.state != "approved" {
		h.mu.Unlock()
		return nil, bad("SESSION_CLOSED", "This session is no longer active")
	}
	if !strings.HasPrefix(method, "terminal.") {
		h.mu.Unlock()
		return nil, bad("SCOPE_DENIED", "This operation requires another session mode")
	}
	if method == "terminal.open" {
		defer h.mu.Unlock()
		if s.terminal == nil {
			if !validSize(p) {
				return nil, bad("INVALID_PARAMS", "Invalid terminal dimensions")
			}
			term, err := h.startTerminal(p)
			if err != nil {
				h.end(s, "pty_failed")
				return nil, bad("PTY_CLOSED", "Could not start the terminal")
			}
			s.terminal = term
		}
		return map[string]any{"ok": true}, nil
	}
	term := s.terminal
	h.mu.Unlock()
	if term == nil {
		return nil, bad("PTY_CLOSED", "Open the terminal first")
	}
	return terminalCall(ctx, s, term, method, p)
}

func validSize(p remoteRequest) bool {
	return p.Cols >= 1 && p.Cols <= 512 && p.Rows >= 1 && p.Rows <= 256
}

func (h *Host) startTerminal(p remoteRequest) (*cli.NativeTerminal, error) {
	shell := os.Getenv("SHELL")
	if !filepath.IsAbs(shell) {
		shell = "/bin/sh"
	}
	env := []string{"HOME=" + h.account.HomeDir, "USER=" + h.account.Username, "LOGNAME=" + h.account.Username, "SHELL=" + shell, "TERM=xterm-256color"}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "PATH" || key == "LANG" || key == "TZ" || key == "TMPDIR" || strings.HasPrefix(key, "LC_") {
			env = append(env, entry)
		}
	}
	return cli.StartNativeTerminal(cli.NativeTerminalOptions{Path: shell, Dir: h.account.HomeDir, Env: env, Cols: p.Cols, Rows: p.Rows})
}

func terminalCall(ctx context.Context, s *session, term *cli.NativeTerminal, method string, p remoteRequest) (any, error) {
	if s.lifetime.Err() != nil {
		return nil, bad("SESSION_CLOSED", "This session is no longer active")
	}
	switch method {
	case "terminal.read":
		if p.Cursor == nil || *p.Cursor < 0 || *p.Cursor > term.Info().Cursor || p.WaitMS < 0 || p.WaitMS > 2000 {
			return nil, bad("INVALID_PARAMS", "Invalid terminal cursor or wait duration")
		}
		readCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(s.lifetime, cancel)
		defer cancel()
		defer stop()
		out, err := term.ReadMachine(readCtx, *p.Cursor, time.Duration(p.WaitMS)*time.Millisecond)
		if err != nil {
			return nil, bad("SESSION_CLOSED", "The connection closed")
		}
		reply := map[string]any{"cursor": out.Cursor, "data": out.Data}
		if out.Reset {
			reply["truncated"] = true
		}
		if out.Exit != nil {
			reply["exited"], reply["exitCode"] = true, nil
			if out.Exit.ExitCode != nil {
				reply["exitCode"] = *out.Exit.ExitCode
			}
		}
		return reply, nil
	case "terminal.write":
		if p.Data == nil || len(*p.Data) > base64.StdEncoding.EncodedLen(terminalSize) || p.Seq < 1 || p.Seq > 9007199254740991 {
			return nil, bad("INVALID_PARAMS", "Invalid terminal bytes or input sequence")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(*p.Data)
		if err != nil || len(data) > terminalSize || base64.StdEncoding.EncodeToString(data) != *p.Data {
			return nil, bad("INVALID_PARAMS", "Invalid terminal bytes")
		}
		s.inputs.Lock()
		defer s.inputs.Unlock()
		if ctx.Err() != nil || s.lifetime.Err() != nil {
			return nil, bad("SESSION_CLOSED", "The connection closed")
		}
		if p.Seq <= s.acknowledge {
			return map[string]any{"ack": s.acknowledge}, nil
		}
		if p.Seq != s.acknowledge+1 {
			return nil, bad("INPUT_GAP", "Missing terminal input")
		}
		if err := term.Write(string(data)); err != nil {
			return nil, bad("PTY_CLOSED", "The terminal has closed")
		}
		s.acknowledge = p.Seq
		return map[string]any{"ack": s.acknowledge}, nil
	case "terminal.resize":
		if !validSize(p) {
			return nil, bad("INVALID_PARAMS", "Invalid terminal dimensions")
		}
		if term.Resize(p.Cols, p.Rows) != nil {
			return nil, bad("PTY_CLOSED", "The terminal has closed")
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, bad("METHOD_NOT_FOUND", "Unknown terminal operation")
	}
}
