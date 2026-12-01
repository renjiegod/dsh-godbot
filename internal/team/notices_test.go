package team

import (
	"context"
	"strings"
	"testing"
)

type recordedPhone struct{ pushed []map[string]any }

func (r *recordedPhone) View() map[string]any { return map[string]any{"status": "test"} }
func (r *recordedPhone) Endpoint(_ context.Context, endpoint string, _ map[string]any) (map[string]any, *Fault) {
	if endpoint == "phone-pair" {
		return nil, &Fault{Code: "bot/invalid", Message: "Turn on phone access first", Details: map[string]any{}}
	}
	return map[string]any{"endpoint": endpoint}, nil
}
func (r *recordedPhone) Push(notice map[string]any) { r.pushed = append(r.pushed, notice) }

func TestNoticesRingAndCursor(t *testing.T) {
	phone := &recordedPhone{}
	var published []string
	s := NewService(NewRepository(nil, nil), Config{Phone: phone, Publish: func(event string, _ any) error {
		published = append(published, event)
		return nil
	}})
	if s.Notify(map[string]any{"kind": "nope"}) != nil {
		t.Fatal("an unknown kind was recorded")
	}
	first := s.Notify(map[string]any{"kind": "message", "botId": "b", "text": "  two\n\tlines  "})
	if first["seq"] != int64(1) || first["text"] != "two lines" || first["botId"] != "b" {
		t.Fatalf("notice %v", first)
	}
	long := s.Notify(map[string]any{"kind": "done", "text": strings.Repeat("长", 301)})
	if long["text"] != strings.Repeat("长", 300)+"…" {
		t.Fatal("a long notice was not cut at 300 characters")
	}
	if len(published) != 2 || published[0] != "notice" || len(phone.pushed) != 2 {
		t.Fatalf("published %v, pushed %d", published, len(phone.pushed))
	}
	boot := s.boot
	got := s.noticesSince(object{"boot": boot, "since": int64(1)})
	if got["reset"] != false || got["seq"] != int64(2) || len(got["notices"].([]any)) != 1 {
		t.Fatalf("since 1: %v", got)
	}
	if got := s.noticesSince(object{"boot": "other", "since": int64(2)}); got["reset"] != true || len(got["notices"].([]any)) != 2 {
		t.Fatalf("another boot: %v", got)
	}
	for i := 0; i < 250; i++ {
		s.Notify(map[string]any{"kind": "group", "text": "x"})
	}
	got = s.noticesSince(object{"boot": boot, "since": int64(1)})
	if got["reset"] != true || len(got["notices"].([]any)) != 200 {
		t.Fatalf("a client past the ring: reset=%v, %d notices", got["reset"], len(got["notices"].([]any)))
	}
	if got := s.noticesSince(object{"boot": boot, "since": int64(251)}); got["reset"] != false || len(got["notices"].([]any)) != 1 {
		t.Fatalf("a client inside the ring: %v", got["reset"])
	}
	cursor, err := s.FeedHello(context.Background())
	if err != nil || cursor.Seq != 252 || cursor.Boot != boot {
		t.Fatalf("feed hello %+v %v", cursor, err)
	}
	hello := s.Call(context.Background(), PhoneOwner, Request{Endpoint: "hello", Payload: []byte(`{"api":[1]}`)})
	if v := (*hello.Value).(object); v["seq"] != int64(252) || v["boot"] != boot || v["api"] != 1 {
		t.Fatalf("hello %v", v)
	}
}

func TestPhoneEndpointsGoToTheLink(t *testing.T) {
	phone := &recordedPhone{}
	s := NewService(NewRepository(nil, nil), Config{Phone: phone})
	ctx := context.Background()
	reply := s.Call(ctx, BrowserOwner, Request{Endpoint: "phone-set", Payload: []byte(`{"on":true}`)})
	if !reply.OK || (*reply.Value).(map[string]any)["endpoint"] != "phone-set" {
		t.Fatalf("phone-set %+v", reply)
	}
	if reply := s.Call(ctx, BrowserOwner, Request{Endpoint: "phone-pair"}); reply.Error == nil || reply.Error.Code != "bot/invalid" {
		t.Fatalf("a link fault %+v", reply)
	}
	if reply := s.Call(ctx, PhoneOwner, Request{Endpoint: "phone-pair"}); reply.Error == nil || reply.Error.Code != "bot/refused" {
		t.Fatalf("phone-pair from a phone %+v", reply)
	}
	// test-notice exists only with GODBOT_TEST=1.
	if reply := s.Call(ctx, BrowserOwner, Request{Endpoint: "test-notice", Payload: []byte(`{"kind":"message"}`)}); reply.Error == nil || reply.Error.Code != "bot/read-only" {
		t.Fatalf("test-notice without hooks %+v", reply)
	}
	hooked := NewService(NewRepository(nil, nil), Config{Phone: phone, TestHooks: true})
	if reply := hooked.Call(ctx, PhoneOwner, Request{Endpoint: "test-notice", Payload: []byte(`{"kind":"message"}`)}); reply.Error == nil {
		t.Fatal("a phone recorded a test notice")
	}
	if reply := hooked.Call(ctx, BrowserOwner, Request{Endpoint: "test-notice", Payload: []byte(`{"kind":"message","text":"hi"}`)}); !reply.OK || len(phone.pushed) != 1 {
		t.Fatalf("test-notice %+v", reply)
	}
}
