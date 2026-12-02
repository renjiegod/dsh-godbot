package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/team"
)

const (
	maxQueued = 512
	keepalive = 20 * time.Second
)

type Event struct {
	Name string          `json:"event"`
	Data json.RawMessage `json:"data"`
}

type subscription struct {
	events     chan Event
	done       chan struct{}
	standalone bool
}

// Hub is the common event fanout for web and the paired link. Slow readers
// reconnect after overflow and refresh from the feed cursor.
type Hub struct {
	mu      sync.Mutex
	readers map[*subscription]struct{}
}

func NewHub() *Hub {
	return &Hub{readers: make(map[*subscription]struct{})}
}

func (h *Hub) Subscribe() (events <-chan Event, done <-chan struct{}, unsubscribe func()) {
	return h.subscribe(false)
}

func (h *Hub) subscribe(standalone bool) (events <-chan Event, done <-chan struct{}, unsubscribe func()) {
	r := &subscription{events: make(chan Event, maxQueued), done: make(chan struct{}), standalone: standalone}
	h.mu.Lock()
	h.readers[r] = struct{}{}
	h.mu.Unlock()
	return r.events, r.done, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.drop(r)
	}
}

func (h *Hub) drop(r *subscription) {
	if _, present := h.readers[r]; present {
		delete(h.readers, r)
		close(r.done)
	}
}

func (h *Hub) Publish(name string, value any) error {
	if name == "" || strings.ContainsAny(name, ":\r\n") {
		return fmt.Errorf("invalid event name")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for r := range h.readers {
		// This event refreshes the standalone Web panel. Existing SSE consumers
		// and paired phones keep the event names in the frozen contract.
		if name == "turn-end" && !r.standalone {
			continue
		}
		select {
		case r.events <- Event{Name: name, Data: data}:
		default:
			h.drop(r)
		}
	}
	return nil
}

func (s *Server) serveFeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	events, stopped, unsubscribe := s.hub.subscribe(r.URL.Query().Get("view") == "standalone")
	defer unsubscribe()
	cursor, err := s.backend.FeedHello(r.Context())
	if err != nil {
		writeReply(w, http.StatusInternalServerError, team.Failure("bot/internal", "Could not read the team cursor."))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	ctrl := http.NewResponseController(w)
	send := func(frame []byte) error {
		_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := w.Write(frame); err != nil {
			return err
		}
		return ctrl.Flush()
	}
	start, _ := json.Marshal(cursor)
	if send(sseFrame(Event{Name: "hello", Data: start})) != nil {
		return
	}
	timer := time.NewTicker(keepalive)
	defer timer.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-stopped:
			return
		case ev := <-events:
			select {
			case <-stopped:
				return
			default:
			}
			if send(sseFrame(ev)) != nil {
				return
			}
		case <-timer.C:
			if send([]byte(": keepalive\n\n")) != nil {
				return
			}
		}
	}
}

func sseFrame(ev Event) []byte {
	var frame bytes.Buffer
	fmt.Fprintf(&frame, "event: %s\ndata: ", ev.Name)
	frame.Write(ev.Data)
	frame.WriteString("\n\n")
	return frame.Bytes()
}
