package team

import (
	"encoding/json"
	"testing"

	"github.com/renjiegod/godbot/internal/turns"
)

func TestNewSessionPartStartIgnoresLeadingRuntimeContext(t *testing.T) {
	for _, test := range []struct {
		name    string
		sources []object
		want    int64
		opening bool
	}{
		{name: "manual after runtime context", sources: []object{
			{"kind": turns.KindRuntimeContext}, {"kind": turns.KindRuntimeContext}, {"kind": turns.KindBot, "handoff": true, "manual": true},
		}, want: 102},
		{name: "background opening after runtime context", sources: []object{
			{"kind": turns.KindRuntimeContext}, {"kind": turns.KindBot, "handoff": true, "opening": true},
		}, want: 101, opening: true},
		{name: "automatic handoff is not a new session", sources: []object{
			{"kind": turns.KindRuntimeContext}, {"kind": turns.KindBot, "handoff": true},
		}},
		{name: "real user precedes manual handoff", sources: []object{
			{"kind": turns.KindRuntimeContext}, {"kind": turns.KindUser}, {"kind": turns.KindBot, "handoff": true, "manual": true},
		}},
		{name: "original user lacks source metadata", sources: []object{
			nil, {"kind": turns.KindBot, "handoff": true, "manual": true},
		}},
		{name: "runtime context alone", sources: []object{{"kind": turns.KindRuntimeContext}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, root := storeFixture(t)
			seed(t, home, `INSERT INTO entities(kind,id,position,data) VALUES ('bots','one',0,'{"id":"one","sessionId":"part"}')`)
			for seq, source := range test.sources {
				at := int64(100 + seq)
				line, err := json.Marshal(object{"type": "user/message", "seq": seq, "time": at, "surfaceOp": "append",
					"data": object{"source": source, "content": []object{{"type": "text", "text": "fixture"}}}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := home.Main.ExecContext(t.Context(),
					`INSERT INTO session_events(session_id,seq,type,time,line) VALUES ('part',?,'user/message',?,?)`, seq, at, string(line)); err != nil {
					t.Fatal(err)
				}
			}
			s := NewService(NewRepository(home, root), Config{})
			chat := obj(value(t, call(t, s, BrowserOwner, "chat", object{"botId": "one", "includePartStart": true})))
			got := obj(chat["partStart"])
			if test.want == 0 && got != nil || test.want != 0 && (number(got["time"]) != test.want || got["opening"] != test.opening) {
				t.Fatalf("part start = %+v, want time %d opening %v", got, test.want, test.opening)
			}
		})
	}
}
