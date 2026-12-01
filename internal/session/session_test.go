package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
)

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
		if string(again) != test.line {
			t.Fatalf("round trip\n got %s\nwant %s", again, test.line)
		}
	}
	for _, bad := range []string{`"prepend"`, `{"op":"replace","startSeq":1}`, `{"op":"replace","startSeq":1,"endSeq":2,"x":1}`, `{"op":"move","startSeq":1,"endSeq":2}`, `{"op":"replace","startSeq":-1,"endSeq":2}`, `{"op":"replace","startSeq":1.5,"endSeq":2}`, `3`} {
		var op SurfaceOp
		if err := json.Unmarshal([]byte(bad), &op); err == nil {
			t.Errorf("surfaceOp %s was accepted", bad)
		}
	}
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
	for name := range projectionTypes {
		if !KnownTypes[name] || SurfaceTypes[name] {
			t.Errorf("projection type %s must be a known, non-surface type", name)
		}
	}
}

// The line format is dsh's v4 codec: required keys, no others, ignorable only as
// true, sourceEventSeqs as seq ranges.
func TestLineCodec(t *testing.T) {
	for _, test := range []struct {
		seqs []int64
		want string
	}{
		{[]int64{4}, `[4]`},
		{[]int64{1, 2}, `[1,2]`},
		{[]int64{1, 2, 3}, `[[1,3]]`},
		{[]int64{0, 1, 2, 3, 7, 9, 10, 11, 12}, `[[0,3],7,[9,12]]`},
		{[]int64{5, 3, 4}, `[5,3,4]`}, // not increasing: written as given
	} {
		got, _ := json.Marshal(encodeSeqRanges(test.seqs))
		if string(got) != test.want {
			t.Errorf("%v: got %s, want %s", test.seqs, got, test.want)
		}
		back, err := decodeSeqRanges(got, 100)
		if err != nil || !slices.Equal(back, test.seqs) {
			t.Errorf("%s decodes to %v %v", got, back, err)
		}
	}
	for _, bad := range []string{`[[3,1]]`, `[[1,2,3]]`, `[1,1]`, `[100]`, `[[0,2],1]`, `[-1]`, `{}`, `["1"]`, `[[0,200]]`} {
		if _, err := decodeSeqRanges(json.RawMessage(bad), 100); err == nil {
			t.Errorf("sourceEventSeqs %s was accepted", bad)
		}
	}
	for _, bad := range []string{
		`[]`,
		`{"type":"turn/start","seq":0,"time":1}`,
		`{"type":"turn/start","seq":0,"time":1,"data":{},"extra":1}`,
		`{"type":"turn/start","seq":-1,"time":1,"data":{}}`,
		`{"type":"turn/start","seq":0,"time":1.5,"data":{}}`,
		`{"type":3,"seq":0,"time":1,"data":{}}`,
		`{"type":"plugin:x","seq":0,"time":1,"data":{},"ignorable":false}`,
		`{"type":"user/message","seq":2,"time":1,"data":{},"surfaceOp":{"op":"replace","startSeq":0,"endSeq":1,"x":2}}`,
	} {
		if _, err := decodeLine([]byte(bad)); err == nil {
			t.Errorf("line %s was accepted", bad)
		}
	}
	// An unknown ignorable record keeps any marker unread.
	line := `{"type":"plugin:x/y","seq":2,"time":1,"data":{"a":1},"ignorable":true,"surfaceOp":"sideways"}`
	event, err := decodeLine([]byte(line))
	if err != nil || event.SurfaceOp != nil || string(event.Raw) != line {
		t.Fatalf("ignorable record: %+v %v", event, err)
	}
}

// Lines are written the way JSON.stringify writes them.
func TestLinesAreWrittenLikeJavaScript(t *testing.T) {
	data := map[string]any{"text": "a <b> & \"c\"\u2028\u2029\n\b\f\x01 é 好 \\u2028"}
	event, err := draftEvent(Draft{Type: "user/message", Data: data, SurfaceOp: Append}, 3, 42)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"type\":\"user/message\",\"seq\":3,\"time\":42,\"data\":{\"text\":\"a <b> & \\\"c\\\"\u2028\u2029\\n\\b\\f\\u0001 é 好 \\\\u2028\"},\"surfaceOp\":\"append\"}"
	if string(event.Raw) != want {
		t.Fatalf("line\n got %s\nwant %s", event.Raw, want)
	}
	// Raw JSON is kept as given, compacted.
	event, err = draftEvent(Draft{Type: "turn/start", Data: json.RawMessage(`{ "turn" : 1 }`)}, 0, 5)
	if err != nil || string(event.Raw) != `{"type":"turn/start","seq":0,"time":5,"data":{"turn":1}}` {
		t.Fatalf("raw data: %s %v", event.Raw, err)
	}
	for _, missing := range []any{nil, json.RawMessage(nil), json.RawMessage(`{`)} {
		if _, err := draftEvent(Draft{Type: "turn/start", Data: missing}, 0, 5); !errors.Is(err, ErrInvalid) {
			t.Errorf("data %v: %v", missing, err)
		}
	}
	event, err = draftEvent(Draft{Type: "plugin:x/y", Data: json.RawMessage(`{}`), Ignorable: true, SourceEventSeqs: []int64{0, 1, 2}}, 4, 5)
	if err != nil || string(event.Raw) != `{"type":"plugin:x/y","seq":4,"time":5,"data":{},"ignorable":true,"sourceEventSeqs":[[0,2]]}` {
		t.Fatalf("metadata: %s %v", event.Raw, err)
	}
}

func testHome(t *testing.T) *store.Home {
	t.Helper()
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	return home
}

func pngBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.NRGBA{R: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Attachments land under files/ in dsh's attachments/v1 layout, addressed by
// SHA-256, recorded in the files table, immutable, and verified when read.
func TestAttachments(t *testing.T) {
	home := testHome(t)
	files := NewAttachments(home)
	ctx := t.Context()

	data := []byte("REPORT\n")
	ref, err := files.SaveFile(ctx, data, `C:\Users\me\Desktop\re:port?.md `)
	if err != nil {
		t.Fatal(err)
	}
	sum := digest(data)
	if ref != (FileRef{AttachmentID: "sha256:" + sum, Name: "re_port_.md", Bytes: 7}) {
		t.Fatalf("file ref %+v", ref)
	}
	raw, _ := json.Marshal(ref)
	if string(raw) != `{"attachmentId":"sha256:`+sum+`","name":"re_port_.md","bytes":7}` {
		t.Fatalf("file ref JSON %s", raw)
	}
	object := filepath.Join(home.Dir, "files", "file-objects", sum[:2], sum)
	alias := filepath.Join(home.Dir, "files", "files", sum[:2], sum, "re_port_.md")
	for _, path := range []string{object, alias} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o400 {
			t.Fatalf("%s: %v %v", path, info, err)
		}
	}
	if got, err := files.ReadFile(ref); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back %q %v", got, err)
	}
	// The same bytes under another name share the object.
	again, err := files.SaveFile(ctx, data, "other.md")
	if err != nil || again.AttachmentID != ref.AttachmentID {
		t.Fatalf("second save %+v %v", again, err)
	}
	var rows int
	home.Main.QueryRow("SELECT count(*) FROM files WHERE sha256 = ?", sum).Scan(&rows)
	if rows != 3 {
		t.Fatalf("files table rows %d, want object and two names", rows)
	}

	picture := pngBytes(t, 3, 2)
	image, err := files.SaveImage(ctx, picture, "image/png", "/tmp/shot\x01.png")
	if err != nil {
		t.Fatal(err)
	}
	isum := digest(picture)
	raw, _ = json.Marshal(image)
	want := `{"attachmentId":"sha256:` + isum + `","mediaType":"image/png","width":3,"height":2,"bytes":` + jsonNumber(len(picture)) + `,"name":"shot.png"}`
	if string(raw) != want {
		t.Fatalf("image ref\n got %s\nwant %s", raw, want)
	}
	if got, err := files.ReadImage(image); err != nil || !bytes.Equal(got, picture) {
		t.Fatalf("image read back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home.Dir, "files", "objects", isum[:2], isum)); err != nil {
		t.Fatal(err)
	}
	if _, err := files.SaveImage(ctx, picture, "image/jpeg", ""); !errors.Is(err, ErrAttachment) {
		t.Fatalf("mismatched type accepted: %v", err)
	}
	if _, err := files.SaveImage(ctx, []byte("not an image"), "image/png", ""); !errors.Is(err, ErrAttachment) {
		t.Fatalf("garbage accepted: %v", err)
	}

	// A corrupted object fails verification.
	os.Chmod(object, 0o600)
	os.WriteFile(object, []byte("REPORX\n"), 0o600)
	if _, err := files.ReadFile(ref); !errors.Is(err, ErrAttachment) {
		t.Fatalf("corrupt file read: %v", err)
	}
	if _, err := files.ReadFile(FileRef{AttachmentID: "sha256:" + sum, Name: "../escape", Bytes: 7}); !errors.Is(err, ErrAttachment) {
		t.Fatalf("unsafe name accepted: %v", err)
	}
}

func jsonNumber(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func TestLeafNamesAndImageTypes(t *testing.T) {
	for in, want := range map[string]string{
		"":                "file",
		"a/b/c.txt":       "c.txt",
		`dir\con.txt`:     "_con.txt",
		"name. . ":        "name",
		"..":              "file",
		"tab\there.md":    "tabhere.md",
		"<x>:\"y\"|?*.md": "_x___y____.md",
	} {
		if got := FileLeafName(in); got != want {
			t.Errorf("FileLeafName(%q) = %q, want %q", in, got, want)
		}
	}
	webp := func(chunk string, body []byte) []byte {
		out := []byte("RIFF\x00\x00\x00\x00WEBP" + chunk + "\x00\x00\x00\x00")
		return append(out, append(body, make([]byte, 20)...)...)
	}
	for _, test := range []struct {
		data          []byte
		media         string
		width, height int
	}{
		{pngBytes(t, 5, 4), "image/png", 5, 4},
		{webp("VP8 ", []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 7, 0, 9, 0}), "image/webp", 7, 9},
		{webp("VP8L", []byte{0x2f, 0x06, 0x80, 0x01, 0}), "image/webp", 7, 7},
		{webp("VP8X", []byte{0, 0, 0, 0, 99, 0, 0, 49, 0, 0}), "image/webp", 100, 50},
	} {
		media, size, err := DetectImage(test.data)
		if err != nil || media != test.media || size != (Dimensions{test.width, test.height}) {
			t.Errorf("%s: %s %+v %v", test.media, media, size, err)
		}
	}
}
