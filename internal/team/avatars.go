package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/google/uuid"
)

// Keep the same index and image paths used by the JS host so existing imports
// still appear in the library after upgrading.
const avatarIndexPath = "avatars/index.json"
const avatarFiles = "avatars/files"
const avatarMaxPhotos = 500
const avatarMaxBytes = (160000 - len("data:image/jpeg;base64,")) / 4 * 3
const avatarHint = "Use a square image; 256x256 is recommended."

func avatarPhotoPath(entry object) string {
	return avatarFiles + "/" + str(entry["id"]) + "." + pictureExtension[str(entry["mime"])]
}

func avatarIndex(v *readView) ([]object, error) {
	data, err := v.file(avatarIndexPath, 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return []object{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc object
	if err := decodeStored(string(data), &doc); err != nil {
		return nil, err
	}
	rows := []object{}
	for _, entry := range objects(doc["items"]) {
		id := str(entry["id"])
		if id == strings.ToLower(id) && digestPattern.MatchString(id) && pictureExtension[str(entry["mime"])] != "" {
			rows = append(rows, entry)
		}
	}
	return rows, nil
}

func (s *Service) editAvatars(endpoint string, body object) Reply {
	s.avatarMu.Lock()
	defer s.avatarMu.Unlock()
	home := s.repo.home
	if home == nil {
		return Failure("bot/refused", "This host has no avatar library.")
	}
	for _, path := range []string{"avatars", avatarFiles} {
		info, err := home.Lstat(path)
		if err == nil && !info.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Failure("bot/refused", "The avatar library requires ordinary directories.")
		}
	}
	view := &readView{home: home}
	index, err := avatarIndex(view)
	if err != nil {
		return Failure("bot/internal", "Could not read the avatar library index.")
	}
	if endpoint == "avatar-delete" {
		return deleteAvatar(home, index, str(body["id"]))
	}
	imported, duplicates, failed := []object{}, []object{}, []object{}
	for _, raw := range array(body["items"]) {
		item := obj(raw)
		name := avatarName(str(item["name"]))
		entry, duplicate, err := s.importAvatar(view, index, name, str(item["image"]))
		switch {
		case err != nil:
			failed = append(failed, object{"name": name, "message": err.Error()})
		case duplicate:
			duplicates = append(duplicates, selectKeys(entry, "id", "name"))
		default:
			index = append(index, entry)
			imported = append(imported, entry)
		}
	}
	return Success(object{"imported": imported, "duplicates": duplicates, "failed": failed})
}

func avatarName(name string) string {
	const maxUnits = 120
	name = strings.TrimSpace(name)
	units := 0
	for offset, char := range name {
		units += utf16.RuneLen(char)
		if units > maxUnits {
			return name[:offset]
		}
	}
	return name
}

func decodeAvatarImage(value string) ([]byte, string, error) {
	header, encoded, ok := strings.Cut(value, ",")
	if !ok {
		return nil, "", errors.New("The avatar data URL has no comma before its image data. " + avatarHint)
	}
	header, isData := strings.CutPrefix(strings.ToLower(header), "data:")
	fields := strings.Split(header, ";")
	if !isData || pictureExtension[strings.TrimSpace(fields[0])] == "" {
		return nil, "", errors.New("The avatar data URL must hold a PNG, JPEG, WebP, or GIF image. " + avatarHint)
	}
	base64Encoded := false
	for _, field := range fields[1:] {
		base64Encoded = base64Encoded || strings.TrimSpace(field) == "base64"
	}
	if !base64Encoded {
		return nil, "", errors.New("The avatar data URL must be base64 encoded, as in data:image/png;base64,...")
	}
	encoded = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, encoded)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return nil, "", errors.New("The avatar data URL does not hold valid base64 image data.")
	}
	if len(data) > avatarMaxBytes {
		return nil, "", fmt.Errorf("The avatar image is too large: %d bytes, and the limit is %d bytes (about 120 KB). %s", len(data), avatarMaxBytes, avatarHint)
	}
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return data, "image/png", nil
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return data, "image/jpeg", nil
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return data, "image/gif", nil
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return data, "image/webp", nil
	default:
		return nil, "", errors.New("The avatar must be a PNG, JPEG, WebP, or GIF image. " + avatarHint)
	}
}

func (s *Service) importAvatar(v *readView, index []object, name string, input string) (object, bool, error) {
	data, mime, err := decodeAvatarImage(input)
	if err != nil {
		return nil, false, err
	}
	digest := sha256.Sum256(data)
	id := hex.EncodeToString(digest[:])
	var existing object
	for _, entry := range index {
		if entry["id"] == id {
			existing = entry
			break
		}
	}
	if existing != nil {
		path := avatarPhotoPath(existing)
		if previous, err := v.file(path, 1<<20); err == nil && sha256.Sum256(previous) == digest {
			return existing, true, nil
		}
		if err := storeAvatarPhoto(v.home, existing, data); err != nil {
			return nil, false, err
		}
		return existing, true, nil
	}
	if len(index) >= avatarMaxPhotos {
		return nil, false, fmt.Errorf("The avatar library holds at most %d photos.", avatarMaxPhotos)
	}
	entry := object{"id": id, "name": firstString(name, "photo"), "mime": mime, "bytes": len(data),
		"createdAt": s.config.Now().UnixMilli()}
	if err := storeAvatarPhoto(v.home, entry, data); err != nil {
		return nil, false, err
	}
	if err := storeAvatarIndex(v.home, append(index, entry)); err != nil {
		return nil, false, errors.New("could not save the avatar library index")
	}
	return entry, false, nil
}

func deleteAvatar(home *os.Root, index []object, id string) Reply {
	for i, entry := range index {
		if entry["id"] != id {
			continue
		}
		kept := make([]object, 0, len(index)-1)
		kept = append(kept, index[:i]...)
		kept = append(kept, index[i+1:]...)
		if err := storeAvatarIndex(home, kept); err != nil {
			return Failure("bot/internal", "Could not save the avatar library index.")
		}
		if err := home.Remove(avatarPhotoPath(entry)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if err := storeAvatarIndex(home, index); err != nil {
				return Failure("bot/internal", "Could not restore the avatar library index after a failed deletion.")
			}
			return Failure("bot/internal", "Could not delete the avatar image.")
		}
		return Success(true)
	}
	return Success(false)
}

func storeAvatarPhoto(home *os.Root, entry object, data []byte) error {
	if err := home.MkdirAll(avatarFiles, 0o700); err != nil {
		return errors.New("could not create the avatar library")
	}
	if err := replaceAvatarFile(home, avatarPhotoPath(entry), data); err != nil {
		return errors.New("could not save the avatar image")
	}
	return nil
}

func storeAvatarIndex(home *os.Root, index []object) error {
	data, err := json.Marshal(object{"version": 1, "items": index})
	if err != nil {
		return err
	}
	return replaceAvatarFile(home, avatarIndexPath, data)
}

func replaceAvatarFile(home *os.Root, path string, data []byte) error {
	temp := path + "." + uuid.NewString() + ".tmp"
	f, err := home.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer home.Remove(temp)
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return err
	}
	return home.Rename(temp, path)
}
