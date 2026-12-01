// Attachment layout, publication and name rules adapted from
// @deepseek-ai/dsh-attachment-local 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/store"
)

// Attachments stores the bytes session events reference, under the home's files/
// directory in dsh's attachments/v1 layout (dsh-attachment-local store.ts,
// file-store.ts), so imported and new references resolve the same way:
//
//	files/objects/<2>/<sha256>               an image
//	files/file-objects/<2>/<sha256>          a file's bytes
//	files/files/<2>/<sha256>/<leaf name>     a file under its display name (hard link)
//
// An attachment ID is "sha256:" and the hex digest of the stored bytes. Objects are
// immutable: written to a staging file, synced, linked into place and made
// read-only; publishing the same bytes again verifies and reuses them. Every
// stored path is recorded in the files table, as the import records dsh's.
type Attachments struct {
	db  *sql.DB
	dir string // the home's files/ directory
}

// NewAttachments returns the attachment store of a home.
func NewAttachments(home *store.Home) *Attachments {
	return &Attachments{db: home.Main, dir: filepath.Join(home.Dir, store.FilesDir)}
}

// FileRef is a durable file reference (dsh-attachment FileAttachmentRef), as a
// file block's attachment stores it.
type FileRef struct {
	AttachmentID string `json:"attachmentId"`
	Name         string `json:"name"`
	Bytes        int64  `json:"bytes"`
}

// Dimensions are an image's pixel size.
type Dimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ImageRef is a durable image reference (dsh-attachment ImageAttachmentRef), in the
// key order dsh writes it.
type ImageRef struct {
	AttachmentID       string      `json:"attachmentId"`
	MediaType          string      `json:"mediaType"`
	Width              int         `json:"width"`
	Height             int         `json:"height"`
	Bytes              int64       `json:"bytes"`
	Name               string      `json:"name,omitempty"`
	OriginalDimensions *Dimensions `json:"originalDimensions,omitempty"`
}

// Image admission limits (dsh-attachment-local index.ts defaults).
const (
	MaxImageBytes     = 50 * 1024 * 1024
	MaxImagePixels    = 64_000_000
	MaxImageDimension = 65_535
)

// ErrAttachment marks an attachment refused or failing verification.
var ErrAttachment = errors.New("attachment")

func attachmentError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrAttachment, fmt.Sprintf(format, args...))
}

var digestID = regexp.MustCompile(`^sha256:([a-f0-9]{64})$`)

// SaveFile stores a file verbatim and returns its reference (file-store.ts
// saveFileVerbatim).
func (a *Attachments) SaveFile(ctx context.Context, data []byte, name string) (FileRef, error) {
	sum := digest(data)
	ref := FileRef{AttachmentID: "sha256:" + sum, Name: FileLeafName(name), Bytes: int64(len(data))}
	object := path.Join("file-objects", sum[:2], sum)
	if err := a.publish(ctx, object, data, sum); err != nil {
		return FileRef{}, err
	}
	if err := a.alias(ctx, object, path.Join("files", sum[:2], sum, ref.Name), sum, int64(len(data))); err != nil {
		return FileRef{}, err
	}
	return ref, nil
}

// ReadFile returns a stored file's bytes after checking their size and digest.
func (a *Attachments) ReadFile(ref FileRef) ([]byte, error) {
	match := digestID.FindStringSubmatch(ref.AttachmentID)
	if match == nil || ref.Name != FileLeafName(ref.Name) {
		return nil, attachmentError("file attachment reference is invalid")
	}
	return a.verified(path.Join("files", match[1][:2], match[1], ref.Name), match[1], ref.Bytes)
}

// FilePath is where a file attachment lives on this host.
func (a *Attachments) FilePath(ref FileRef) (string, error) {
	match := digestID.FindStringSubmatch(ref.AttachmentID)
	if match == nil || ref.Name != FileLeafName(ref.Name) {
		return "", attachmentError("file attachment reference is invalid")
	}
	return filepath.Join(a.dir, "files", match[1][:2], match[1], ref.Name), nil
}

// SaveImage validates an image (type matching its bytes, size and pixel limits)
// and stores it. dsh additionally normalizes images through sharp before storing
// them (orientation, metadata, downscaling, re-encoding); Godbot stores the
// validated bytes as they are, and the request assembly sizes images per model.
func (a *Attachments) SaveImage(ctx context.Context, data []byte, mediaType, name string) (ImageRef, error) {
	if len(data) == 0 {
		return ImageRef{}, attachmentError("image is empty")
	}
	if len(data) > MaxImageBytes {
		return ImageRef{}, attachmentError("image exceeds the configured byte limit")
	}
	detected, size, err := DetectImage(data)
	if err != nil {
		return ImageRef{}, err
	}
	if detected != mediaType {
		return ImageRef{}, attachmentError("declared image type does not match its bytes")
	}
	if size.Width <= 0 || size.Height <= 0 || size.Width > MaxImageDimension || size.Height > MaxImageDimension ||
		int64(size.Width)*int64(size.Height) > MaxImagePixels {
		return ImageRef{}, attachmentError("image dimensions exceed the configured limits")
	}
	sum := digest(data)
	ref := ImageRef{AttachmentID: "sha256:" + sum, MediaType: mediaType, Width: size.Width, Height: size.Height,
		Bytes: int64(len(data)), Name: imageDisplayName(name)}
	if err := a.publish(ctx, path.Join("objects", sum[:2], sum), data, sum); err != nil {
		return ImageRef{}, err
	}
	return ref, nil
}

// ReadImage returns a stored image's bytes after checking their size, digest and
// dimensions.
func (a *Attachments) ReadImage(ref ImageRef) ([]byte, error) {
	match := digestID.FindStringSubmatch(ref.AttachmentID)
	if match == nil {
		return nil, attachmentError("attachment reference is invalid")
	}
	data, err := a.verified(path.Join("objects", match[1][:2], match[1]), match[1], ref.Bytes)
	if err != nil {
		return nil, err
	}
	mediaType, size, err := DetectImage(data)
	if err != nil || mediaType != ref.MediaType || size.Width != ref.Width || size.Height != ref.Height {
		return nil, attachmentError("stored image does not match its reference")
	}
	return data, nil
}

// ImagePath is where an image attachment lives on this host.
func (a *Attachments) ImagePath(ref ImageRef) (string, error) {
	match := digestID.FindStringSubmatch(ref.AttachmentID)
	if match == nil {
		return "", attachmentError("attachment reference is invalid")
	}
	return filepath.Join(a.dir, "objects", match[1][:2], match[1]), nil
}

func (a *Attachments) verified(rel, sum string, size int64) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(a.dir, filepath.FromSlash(rel)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, attachmentError("attachment object is missing")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAttachment, err)
	}
	if int64(len(data)) != size || digest(data) != sum {
		return nil, attachmentError("stored attachment failed integrity verification")
	}
	return data, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// publish writes an immutable object at rel (relative to files/): staged, synced,
// linked into place; an existing object must hold the same bytes.
func (a *Attachments) publish(ctx context.Context, rel string, data []byte, sum string) error {
	target := filepath.Join(a.dir, filepath.FromSlash(rel))
	if err := durableDir(filepath.Dir(target)); err != nil {
		return err
	}
	staging := filepath.Join(a.dir, ".staging")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return err
	}
	var name [12]byte
	_, _ = rand.Read(name[:])
	temp := filepath.Join(staging, hex.EncodeToString(name[:]))
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Link(temp, target); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		existing, err := os.ReadFile(target)
		if err != nil || digest(existing) != sum {
			return attachmentError("stored attachment failed integrity verification")
		}
	}
	if err := os.Chmod(target, 0o400); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(target)); err != nil {
		return err
	}
	return a.record(ctx, rel, sum, int64(len(data)))
}

// alias links another name to an existing object.
func (a *Attachments) alias(ctx context.Context, objectRel, rel, sum string, size int64) error {
	target := filepath.Join(a.dir, filepath.FromSlash(rel))
	if err := durableDir(filepath.Dir(target)); err != nil {
		return err
	}
	if err := os.Link(filepath.Join(a.dir, filepath.FromSlash(objectRel)), target); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		existing, err := os.ReadFile(target)
		if err != nil || digest(existing) != sum {
			return attachmentError("stored attachment failed integrity verification")
		}
	}
	if err := os.Chmod(target, 0o400); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(target)); err != nil {
		return err
	}
	return a.record(ctx, rel, sum, size)
}

func (a *Attachments) record(ctx context.Context, rel, sum string, size int64) error {
	_, err := a.db.ExecContext(ctx, "INSERT INTO files(path, sha256, bytes) VALUES (?, ?, ?) ON CONFLICT(path) DO UPDATE SET sha256 = excluded.sha256, bytes = excluded.bytes", rel, sum, size)
	return err
}

func durableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

func syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

// FileLeafName turns a caller's display name into a safe stored leaf name
// (file-store.ts fileLeafName).
func FileLeafName(value string) string {
	if value == "" {
		return "file"
	}
	leaf := value[max(strings.LastIndex(value, "/"), strings.LastIndex(value, "\\"))+1:]
	leaf = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case strings.ContainsRune(`<>:"|?*`, r):
			return '_'
		}
		return r
	}, leaf)
	clean := strings.TrimRight(strings.TrimSpace(leaf), ". ")
	if windowsDevice(clean) {
		clean = "_" + clean
	}
	clean = strings.TrimRight(utf8Prefix(clean, 255), ". ")
	if clean == "" || clean == "." || clean == ".." {
		return "file"
	}
	return clean
}

var windowsDeviceName = regexp.MustCompile(`(?i)^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])$`)

func windowsDevice(name string) bool {
	stem := name
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		stem = name[:dot]
	}
	return windowsDeviceName.MatchString(strings.TrimRight(stem, ". "))
}

func utf8Prefix(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	cut := 0
	for i, r := range value {
		if i+utf8.RuneLen(r) > maxBytes {
			break
		}
		cut = i + utf8.RuneLen(r)
	}
	return value[:cut]
}

// imageDisplayName is store.ts displayName: the leaf, control characters removed,
// trimmed, at most 255 UTF-16 code units (a split surrogate pair is dropped).
func imageDisplayName(value string) string {
	leaf := value[max(strings.LastIndex(value, "/"), strings.LastIndex(value, "\\"))+1:]
	leaf = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, leaf))
	if units := utf16.Encode([]rune(leaf)); len(units) > 255 {
		units = units[:255]
		if utf16.IsSurrogate(rune(units[254])) && units[254] < 0xdc00 {
			units = units[:254]
		}
		leaf = string(utf16.Decode(units))
	}
	return leaf
}

// DetectImage reads an image's media type and pixel size from its bytes: PNG,
// JPEG, GIF and WebP, the types dsh accepts.
func DetectImage(data []byte) (string, Dimensions, error) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		config, err := png.DecodeConfig(bytes.NewReader(data))
		return "image/png", Dimensions{config.Width, config.Height}, imageError(err)
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		config, err := jpeg.DecodeConfig(bytes.NewReader(data))
		return "image/jpeg", Dimensions{config.Width, config.Height}, imageError(err)
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		config, err := gif.DecodeConfig(bytes.NewReader(data))
		return "image/gif", Dimensions{config.Width, config.Height}, imageError(err)
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		size, err := webpSize(data)
		return "image/webp", size, err
	}
	return "", Dimensions{}, attachmentError("image type is not supported")
}

func imageError(err error) error {
	if err != nil {
		return attachmentError("image cannot be decoded: %v", err)
	}
	return nil
}

// webpSize reads the canvas size from a WebP's first chunk (VP8, VP8L or VP8X).
func webpSize(data []byte) (Dimensions, error) {
	bad := attachmentError("image cannot be decoded: malformed WebP")
	if len(data) < 30 {
		return Dimensions{}, bad
	}
	chunk := data[12:]
	switch string(chunk[:4]) {
	case "VP8 ":
		frame := chunk[8:]
		if len(frame) < 10 || frame[3] != 0x9d || frame[4] != 0x01 || frame[5] != 0x2a {
			return Dimensions{}, bad
		}
		return Dimensions{int(binary.LittleEndian.Uint16(frame[6:]) & 0x3fff), int(binary.LittleEndian.Uint16(frame[8:]) & 0x3fff)}, nil
	case "VP8L":
		frame := chunk[8:]
		if len(frame) < 5 || frame[0] != 0x2f {
			return Dimensions{}, bad
		}
		bits := binary.LittleEndian.Uint32(frame[1:])
		return Dimensions{int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1}, nil
	case "VP8X":
		frame := chunk[8:]
		if len(frame) < 10 {
			return Dimensions{}, bad
		}
		width := int(frame[4]) | int(frame[5])<<8 | int(frame[6])<<16
		height := int(frame[7]) | int(frame[8])<<8 | int(frame[9])<<16
		return Dimensions{width + 1, height + 1}, nil
	}
	return Dimensions{}, bad
}
