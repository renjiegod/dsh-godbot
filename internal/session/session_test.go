package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

func TestSemantics(t *testing.T) {
	// P2 step 1 adds an implementation per case as it lands.
	semspec.Run(t, "internal/session", map[string]func(*testing.T){})
}

// Every unwritten part fails with ErrNotImplemented and names its cases, so a
// caller wired up early gets a clear error instead of a zero value.
func TestPendingPartsFailClearly(t *testing.T) {
	ctx := context.Background()
	store := NewStore()
	for _, test := range []struct {
		name  string
		cases string
		call  func() error
	}{
		{"Store.Create", "SEM-LOG-001", func() error { return store.Create(ctx, Header{ID: "s"}) }},
		{"Store.Append", "SEM-LOG-001", func() error { _, err := store.Append(ctx, "s", Draft{Type: TypeTurnStart}); return err }},
		{"Store.Read", "SEM-LOG-008", func() error { _, err := store.Read(ctx, "s", 0); return err }},
		{"Store.Open", "SEM-LOG-007", func() error { _, err := store.Open(ctx, "s"); return err }},
		{"Validate", "SEM-LOG-002", func() error { return Validate(nil, Draft{Type: TypeUserMessage}) }},
		{"Repair", "SEM-LOG-007", func() error { _, err := Repair(nil); return err }},
		{"State", "SEM-TURN-018", func() error { _, err := State(nil); return err }},
		{"ModelView", "SEM-LOG-004", func() error { _, err := ModelView(nil); return err }},
		{"Transcript", "SEM-LOG-005", func() error { _, err := Transcript(nil); return err }},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.call()
			if !errors.Is(err, ErrNotImplemented) || !strings.Contains(err.Error(), test.name) || !strings.Contains(err.Error(), test.cases) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestSurfaceOpJSON(t *testing.T) {
	for _, test := range []struct {
		line string
		want *SurfaceOp
	}{
		{`{"type":"user/message","seq":3,"time":1,"data":{},"surfaceOp":"append"}`, &SurfaceOp{}},
		{`{"type":"user/message","seq":9,"time":1,"data":{},"sourceEventSeqs":[2,3],"surfaceOp":{"op":"replace","startSeq":2,"endSeq":3}}`, &SurfaceOp{Replace: true, StartSeq: 2, EndSeq: 3}},
		{`{"type":"turn/start","seq":0,"time":1,"data":{"turn":1}}`, nil},
	} {
		var event Event
		if err := json.Unmarshal([]byte(test.line), &event); err != nil {
			t.Fatalf("%s: %v", test.line, err)
		}
		if (event.SurfaceOp == nil) != (test.want == nil) || (test.want != nil && *event.SurfaceOp != *test.want) {
			t.Fatalf("%s: surfaceOp %+v", test.line, event.SurfaceOp)
		}
		again, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var a, b map[string]any
		_ = json.Unmarshal([]byte(test.line), &a)
		_ = json.Unmarshal(again, &b)
		if ja, jb := mustJSON(a), mustJSON(b); ja != jb {
			t.Fatalf("round trip\n got %s\nwant %s", jb, ja)
		}
	}
	for _, bad := range []string{`"prepend"`, `{"op":"replace","startSeq":1}`, `{"op":"replace","startSeq":1,"endSeq":2,"x":1}`, `{"op":"move","startSeq":1,"endSeq":2}`, `{"op":"replace","startSeq":-1,"endSeq":2}`, `3`} {
		var op SurfaceOp
		if err := json.Unmarshal([]byte(bad), &op); err == nil {
			t.Errorf("surfaceOp %s was accepted", bad)
		}
	}
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestVocabulary(t *testing.T) {
	if len(KnownTypes) != 63 {
		t.Fatalf("dsh 0.2.2-rc.5 knows 63 event types, the table has %d", len(KnownTypes))
	}
	for name := range SurfaceTypes {
		if !KnownTypes[name] {
			t.Errorf("surface type %s is not a known type", name)
		}
	}
}
