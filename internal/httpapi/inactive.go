package httpapi

import (
	"net/http"
	"strings"

	"github.com/renjiegod/godbot/internal/team"
)

// InactiveService reserves a separate API listener before its runtime is
// available. These ports never use the browser owner's login or session.
func InactiveService(address string, paths []string) http.Handler {
	mux := http.NewServeMux()
	for _, path := range paths {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			writeReply(w, http.StatusServiceUnavailable, team.Failure("bot/unavailable", "This service is unavailable on the read-only host."))
		})
	}
	// A fallback prevents ServeMux from redirecting paths between API trees.
	mux.HandleFunc("/", http.NotFound)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !strings.EqualFold(r.Host, address) {
			writeReply(w, http.StatusForbidden, team.Failure("bot/forbidden", "This listener is local to Godbot."))
			return
		}
		mux.ServeHTTP(w, r)
	})
}
