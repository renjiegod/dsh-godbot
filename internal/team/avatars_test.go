package team

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"sync"
	"testing"
)

func TestAvatarLibraryRequiresOwnerAndSerializesImports(t *testing.T) {
	database, root := storeFixture(t)
	s := NewService(NewRepository(database, root), Config{Writer: &recordingWriter{}})
	total := func() int {
		reply := s.Call(t.Context(), BrowserOwner, Request{Endpoint: "avatar-library"})
		if !reply.OK {
			t.Fatalf("avatar-library: %+v", reply.Error)
		}
		return int(number(obj(*reply.Value)["total"]))
	}
	starting := total()
	if got := s.Call(t.Context(), RemotePeer, Request{Endpoint: "avatar-import"}); got.OK || got.Error.Code != "bot/refused" {
		t.Fatalf("remote peer was allowed to import: %+v", got)
	}
	if got := s.Call(t.Context(), RemotePeer, Request{Endpoint: "avatar-delete"}); got.OK || got.Error.Code != "bot/refused" {
		t.Fatalf("remote peer was allowed to delete: %+v", got)
	}

	var pending sync.WaitGroup
	const uploads = 8
	for i := range uploads {
		photo := image.NewRGBA(image.Rect(0, 0, 1, 1))
		photo.Set(0, 0, color.RGBA{R: 150 + uint8(i), A: 255})
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, photo); err != nil {
			t.Fatal(err)
		}
		url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes())
		payload, err := json.Marshal(object{"items": []object{{"name": "sample", "image": url}}})
		if err != nil {
			t.Fatal(err)
		}
		pending.Go(func() {
			if got := s.Call(t.Context(), BrowserOwner, Request{Endpoint: "avatar-import", Payload: payload}); !got.OK {
				t.Errorf("avatar-import: %+v", got.Error)
			} else if len(objects(obj(*got.Value)["imported"])) != 1 {
				t.Errorf("avatar-import did not add the photo: %+v", *got.Value)
			}
		})
	}
	pending.Wait()
	if got := total(); got != starting+uploads {
		t.Fatalf("library total = %d, want %d", got, starting+uploads)
	}
}
