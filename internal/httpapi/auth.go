package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
)

type sessions struct {
	mu      sync.Mutex
	login   [sha256.Size]byte
	session [sha256.Size]byte
	issued  bool
	cookie  string
	managed string
}

func randomToken() string {
	var data [32]byte
	rand.Read(data[:])
	return base64.RawURLEncoding.EncodeToString(data[:])
}

func newSessions(address string, ownerSession []byte) (*sessions, string, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, "", err
	}
	token := randomToken()
	s := &sessions{login: sha256.Sum256([]byte(token)), cookie: "godbot_session_" + port}
	if len(ownerSession) != 0 {
		if len(ownerSession) != 32 {
			return nil, "", errors.New("invalid managed browser session")
		}
		s.managed = base64.RawURLEncoding.EncodeToString(ownerSession)
		s.session = sha256.Sum256([]byte(s.managed))
	}
	return s, token, nil
}

func (s *sessions) redeem(token string) (string, bool) {
	if len(token) != base64.RawURLEncoding.EncodedLen(32) {
		return "", false
	}
	digest := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issued || subtle.ConstantTimeCompare(digest[:], s.login[:]) != 1 {
		return "", false
	}

	secret := s.managed
	if secret == "" {
		secret = randomToken()
		s.session = sha256.Sum256([]byte(secret))
	}
	s.login = [sha256.Size]byte{}
	s.issued = true
	return secret, true
}

func (s *sessions) authenticated(r *http.Request) bool {
	cookie, err := r.Cookie(s.cookie)
	if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	digest := sha256.Sum256([]byte(cookie.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	return (s.issued || s.managed != "") && subtle.ConstantTimeCompare(digest[:], s.session[:]) == 1
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tokens := r.URL.Query()["token"]
	if len(tokens) != 1 {
		http.Error(w, "Invalid login link.", http.StatusUnauthorized)
		return
	}
	token, ok := s.sessions.redeem(tokens[0])
	if !ok {
		http.Error(w, "This login link is invalid or already used.", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.sessions.cookie, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) checkOrigin(r *http.Request) bool {
	// Binding a host to loopback does not validate the HTTP Host header.
	if !strings.EqualFold(r.Host, s.address) {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 0 {
		return len(origins) == 1 && origins[0] == s.origin
	}
	// Same-origin GETs, including EventSource, often have no Origin header.
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}
