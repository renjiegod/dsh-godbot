package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestAvatarLibraryImportPickAndDelete(t *testing.T) {
	h := newG2Host(t)
	h.start()
	photo := image.NewRGBA(image.Rect(0, 0, 1, 1))
	photo.Set(0, 0, color.RGBA{R: 25, G: 80, B: 180, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, photo); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(encoded.Bytes())
	id := hex.EncodeToString(digest[:])
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes())
	photoPath := filepath.Join(h.home, "avatars", "files", id+".png")
	type photoEntry struct {
		ID, Name, Mime, Image string
		Bytes                 int
	}
	type importResult struct{ Imported, Duplicates, Failed []photoEntry }
	var imported importResult
	item := map[string]any{"name": "  Sample  ", "image": dataURL}
	payload := map[string]any{"items": []any{item, map[string]any{"name": "Unusable", "image": "not an image"}, item}}
	h.call("avatar-import", payload, &imported)
	if len(imported.Imported) != 1 || imported.Imported[0].ID != id ||
		imported.Imported[0].Name != "Sample" || imported.Imported[0].Mime != "image/png" ||
		imported.Imported[0].Bytes != encoded.Len() || len(imported.Duplicates) != 1 ||
		imported.Duplicates[0].ID != id || imported.Duplicates[0].Name != "Sample" ||
		len(imported.Failed) != 1 || imported.Failed[0].Name != "Unusable" {
		t.Fatalf("import result: %+v", imported)
	}
	var library struct {
		Items       []photoEntry
		Next, Total int
	}
	h.restart()
	h.call("avatar-library", map[string]any{"limit": 1}, &library)
	if len(library.Items) != 1 || library.Items[0].Image != dataURL || library.Total != 1 || library.Next != 1 {
		t.Fatalf("restarted library: %+v", library)
	}
	h.call("avatar-library", map[string]any{"offset": 1}, &library)
	if len(library.Items) != 0 || library.Total != 1 || library.Next != 1 {
		t.Fatalf("avatar page after the last item: %+v", library)
	}
	if err := os.Remove(photoPath); err != nil {
		t.Fatal(err)
	}
	h.call("avatar-import", map[string]any{"items": []any{item}}, &imported)
	if len(imported.Imported) != 0 || len(imported.Duplicates) != 1 || len(imported.Failed) != 0 {
		t.Fatalf("retry repaired original image: %+v", imported)
	}
	if data, err := os.ReadFile(photoPath); err != nil || !bytes.Equal(data, encoded.Bytes()) {
		t.Fatalf("duplicate did not restore the original bytes: %v", err)
	}
	h.call("update-bot", map[string]any{"id": lead.id, "avatar": map[string]any{
		"shape": "godbot", "image": dataURL,
	}}, nil)
	var removed bool
	h.call("avatar-delete", map[string]any{"id": id}, &removed)
	if !removed {
		t.Fatal("avatar-delete did not report the removal")
	}
	if _, err := os.Stat(photoPath); !os.IsNotExist(err) {
		t.Fatalf("library image remains on disk: %v", err)
	}
	h.call("avatar-delete", map[string]any{"id": id}, &removed)
	if removed {
		t.Fatal("avatar-delete reported removal of a missing entry")
	}
	h.restart()
	h.call("avatar-library", nil, &library)
	if len(library.Items) != 0 || library.Total != 0 {
		t.Fatalf("restart restored a deleted avatar: %+v", library)
	}
	var botAvatar struct{ Image string }
	h.call("avatar", map[string]any{"botId": lead.id}, &botAvatar)
	if botAvatar.Image != dataURL {
		t.Fatal("deleting a library photo changed the Bot's own avatar")
	}
	h.call("update-bot", map[string]any{"id": lead.id, "avatar": nil}, nil)
	botAvatar.Image = ""
	h.call("avatar", map[string]any{"botId": lead.id}, &botAvatar)
	if botAvatar.Image != "" {
		t.Fatal("clearing the Bot's avatar left its photo")
	}
}
