// Package httpapi implements the standalone host's loopback web transport.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/team"
)

const (
	teamPath = "/api/godbot/team"
	feedPath = teamPath + "/feed"
	rpcPath  = "/api/godbot/rpc/"
	maxBody  = 2 << 20

	// OwnerLoginLifetime covers the one-time link and its private desktop copy.
	OwnerLoginLifetime = 2 * time.Minute
)

// Backend is the team service. The paired phone transport uses the same Call
// and feed cursor after authenticating a device.
type Backend interface {
	Call(context.Context, team.Caller, team.Request) team.Reply
	RPC(context.Context, string, json.RawMessage) team.Reply
	FeedHello(context.Context) (team.FeedCursor, error)
}

type Server struct {
	address  string
	origin   string
	sessions *sessions
	backend  Backend
	hub      *Hub
	mux      *http.ServeMux
}

// New creates a transport and returns its one-time browser login URL. Address
// must be the actual address of the loopback listener, with the assigned port.
func New(address string, backend Backend, events *Hub) (*Server, string, error) {
	return NewWithOwnerSession(address, backend, events, nil)
}

// NewWithOwnerSession retains an authenticated browser's cookie across workers
// supervised at the same address by a live launcher. The zero value keeps a
// session scoped to this HTTP server's process.
func NewWithOwnerSession(address string, backend Backend, events *Hub, ownerSession []byte) (*Server, string, error) {
	session, login, err := newSessions(address, ownerSession)
	if err != nil {
		return nil, "", err
	}
	s := &Server{
		address: address, origin: "http://" + address, sessions: session, backend: backend,
		hub: events, mux: http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /api/godbot/session", s.withSession(s.sessionStatus))
	s.mux.HandleFunc("POST "+teamPath, s.withSession(s.call))
	s.mux.HandleFunc("GET "+feedPath, s.withSession(s.serveFeed))
	s.mux.HandleFunc("POST "+rpcPath+"{method...}", s.withSession(s.callRPC))
	s.mux.HandleFunc("POST /api/godbot/{method}", s.withSession(s.callPlugin))
	s.mux.HandleFunc("/", s.serveWeb)
	return s, s.ownerLoginURL(login), nil
}

// IssueOwnerLoginURL is for the OS-user authenticated local control socket.
// Each link expires after two minutes and may be redeemed only once.
func (s *Server) IssueOwnerLoginURL() string {
	return s.ownerLoginURL(s.sessions.issue(OwnerLoginLifetime))
}

func (s *Server) ownerLoginURL(token string) string {
	return s.origin + "/?token=" + url.QueryEscape(token)
}

func (s *Server) Events() *Hub { return s.hub }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	if !s.checkOrigin(r) {
		writeReply(w, http.StatusForbidden, team.Failure("bot/forbidden", "The request did not come from this host."))
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) withSession(handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !s.sessions.authenticated(r) {
			writeReply(w, http.StatusUnauthorized, team.Failure("bot/forbidden", "Sign in to Godbot."))
			return
		}
		handle(w, r)
	}
}

func (s *Server) sessionStatus(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) call(w http.ResponseWriter, r *http.Request) {
	var request team.Request
	if !decode(w, r, &request) {
		return
	}
	if request.Endpoint == "" || !objectPayload(request.Payload) {
		writeReply(w, http.StatusBadRequest, team.Failure("bot/invalid", "A team endpoint and an object payload are required."))
		return
	}
	writeReply(w, http.StatusOK, s.backend.Call(r.Context(), team.BrowserOwner, request))
}

func (s *Server) callRPC(w http.ResponseWriter, r *http.Request) {
	var args json.RawMessage
	if !decode(w, r, &args) {
		return
	}
	if !objectPayload(args) || r.PathValue("method") == "" {
		writeReply(w, http.StatusBadRequest, team.Failure("bot/invalid", "RPC requires a method and object parameters."))
		return
	}
	writeReply(w, http.StatusOK, s.backend.RPC(team.WithRPCCaller(r.Context(), team.BrowserOwner), r.PathValue("method"), args))
}

// pluginMethods are the godbot plugin's own methods (src/host/dsh-remote.js), which
// the DSH shell calls at /api/godbot/<method>: the Web shell calls them there too,
// so the shared client's requests read the same in both shells.
var pluginMethods = map[string]bool{"snapshot": true, "machine": true, "machineHost": true, "clusterManage": true, "slashCommands": true,
	"claudeStats": true, "claudeReportSession": true, "terminalStatus": true, "terminalOpen": true, "terminalRead": true,
	"terminalWrite": true, "terminalResize": true, "terminalClose": true, "dispatch": true}

func (s *Server) callPlugin(w http.ResponseWriter, r *http.Request) {
	method := r.PathValue("method")
	if !pluginMethods[method] {
		writeReply(w, http.StatusNotFound, team.Failure("bot/not-found", "Unknown Godbot RPC method."))
		return
	}
	var args json.RawMessage
	if !decode(w, r, &args) {
		return
	}
	if !objectPayload(args) {
		writeReply(w, http.StatusBadRequest, team.Failure("bot/invalid", "RPC requires object parameters."))
		return
	}
	writeReply(w, http.StatusOK, s.backend.RPC(team.WithRPCCaller(r.Context(), team.BrowserOwner), "godbot/"+method, args))
}

func objectPayload(data json.RawMessage) bool {
	v := strings.TrimSpace(string(data))
	return v == "" || v == "null" || strings.HasPrefix(v, "{")
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeReply(w, http.StatusUnsupportedMediaType, team.Failure("bot/invalid", "Send application/json."))
		return false
	}

	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	err = decoder.Decode(value)
	if err == nil {
		var extra json.RawMessage
		err = decoder.Decode(&extra)
		if errors.Is(err, io.EOF) {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeReply(w, http.StatusRequestEntityTooLarge, team.Failure("bot/invalid", "JSON request is too large."))
	} else {
		writeReply(w, http.StatusBadRequest, team.Failure("bot/invalid", "Invalid JSON request."))
	}
	return false
}

func writeReply(w http.ResponseWriter, status int, reply team.Reply) {
	// Encode before sending headers so that a backend error never produces a
	// truncated success frame.
	body, err := json.Marshal(reply)
	if err != nil {
		status = http.StatusInternalServerError
		body, _ = json.Marshal(team.Failure("bot/internal", "Could not encode the response."))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintln(w, string(body))
}
