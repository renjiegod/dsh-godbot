package team

import (
	"context"
	"regexp"
	"strings"
	"sync"
)

// Notices are what a client that was away (a phone in the background, a dropped link)
// reads back on its return (core/mobile.js). They live in memory: a client away longer
// than noticesKept notices, or across a restart (a new boot), reads the team again.
var noticeKinds = map[string]bool{"message": true, "group": true, "done": true, "question": true, "view": true, "approval": true}

const (
	noticesKept   = 200
	noticeTextMax = 300
)

var whitespace = regexp.MustCompile(`[\s\x{0B}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}]+`)

// PhoneLink is the phone link as the team channel sees it (internal/link).
type PhoneLink interface {
	// View is state.phone.
	View() map[string]any
	// Endpoint answers phone-set, phone-pair, phone-pair-cancel and phone-remove.
	Endpoint(ctx context.Context, endpoint string, body map[string]any) (map[string]any, *Fault)
	// Push seals a notice for paired phones that are not connected.
	Push(notice map[string]any)
}

type noticeRing struct {
	mu   sync.Mutex
	seq  int64
	kept []object
}

func (r *noticeRing) cursor() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

// Notify records a notice, tells feed listeners and the phone link, and returns it; a
// kind clients do not know is dropped (nil). The entry's fields follow seq and time,
// and its text is flattened to one line of at most 300 characters.
func (s *Service) Notify(entry map[string]any) map[string]any {
	if !noticeKinds[str(entry["kind"])] {
		return nil
	}
	r := &s.notices
	r.mu.Lock()
	r.seq++
	notice := object{"seq": r.seq, "time": s.config.Now().UnixMilli()}
	for key, value := range entry {
		notice[key] = value
	}
	notice["text"] = noticeText(entry["text"])
	r.kept = append(r.kept, notice)
	if len(r.kept) > noticesKept {
		r.kept = append([]object(nil), r.kept[len(r.kept)-noticesKept:]...)
	}
	r.mu.Unlock()
	if s.config.Publish != nil {
		_ = s.config.Publish("notice", notice)
	}
	if s.config.Phone != nil {
		s.config.Phone.Push(notice)
	}
	return notice
}

func noticeText(value any) string {
	text := ""
	if value != nil {
		text = jsText(value) // String(text ?? '')
	}
	line := FlattenNoticeText(text)
	if utf16Length(line) > noticeTextMax {
		return cutUTF16(line, noticeTextMax) + "…"
	}
	return line
}

// FlattenNoticeText folds JavaScript whitespace before a caller limits the text.
func FlattenNoticeText(text string) string {
	return strings.Trim(whitespace.ReplaceAllString(text, " "), " ")
}

// notices answers a client's cursor: the notices after it, or reset when the host
// restarted (another boot) or notices past the ring were dropped.
func (s *Service) noticesSince(body object) object {
	r := &s.notices
	r.mu.Lock()
	defer r.mu.Unlock()
	fresh := str(body["boot"]) != s.boot
	since := int64(0)
	if !fresh {
		if n, ok := integer(body["since"]); ok {
			since = n
		}
	}
	oldest := r.seq + 1
	if len(r.kept) > 0 {
		oldest, _ = integer(r.kept[0]["seq"])
	}
	gap := !fresh && since < oldest-1
	list := []any{}
	for _, notice := range r.kept {
		if seq, _ := integer(notice["seq"]); seq > since {
			list = append(list, notice)
		}
	}
	return object{"boot": s.boot, "seq": r.seq, "reset": fresh || gap, "notices": list}
}

func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func cutUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if units+width > n {
			return s[:i]
		}
		units += width
	}
	return s
}
