package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const wholeFileLimit = 16 << 20
const chunkSize = 512 << 10
const markdownLimit = 8 << 20

var digestPattern = regexp.MustCompile(`^[[:xdigit:]]{64}$`)
var pictureExtension = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}
var imageMIME = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".bmp": "image/bmp", ".svg": "image/svg+xml"}
var otherMIME = map[string]string{".pdf": "application/pdf", ".txt": "text/plain", ".md": "text/markdown", ".csv": "text/csv",
	".json": "application/json", ".zip": "application/zip", ".mp3": "audio/mpeg", ".mp4": "video/mp4"}

func fileMIME(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	return firstString(imageMIME[ext], otherMIME[ext], "application/octet-stream")
}

func fileName(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	name := filepath.Base(path)
	if name == "." || name == "/" || name == "" {
		return "file"
	}
	return name
}

func attachmentDigest(id string) string {
	part := filepath.Base(id)
	part = strings.TrimPrefix(part, "sha256:")
	if digestPattern.MatchString(part) {
		return strings.ToLower(part)
	}
	return ""
}

func (v *readView) attachmentRef(id string, file bool) string {
	if digest := attachmentDigest(id); digest != "" {
		want := "objects"
		if file {
			want = "file-objects"
		}
		for _, row := range v.rowMap(v.db, "SELECT path FROM files WHERE sha256 = ? AND path LIKE ? ORDER BY path",
			digest, "%"+want+"/%") {
			path := str(row["path"])
			if !strings.HasPrefix(path, "files/") || !fs.ValidPath(path) {
				continue
			}
			return path
		}
		stored := "files/" + want + "/" + digest[:2] + "/" + digest
		if v.home != nil {
			if _, err := v.home.Stat(stored); err == nil {
				return stored
			}
		}
	}
	return ""
}

func fileText(v *readView, file object) Reply {
	id, ok := file["attachmentId"].(string)
	if !ok {
		return Failure("bot/invalid", "No file named")
	}
	path := v.attachmentRef(id, true)
	if path == "" {
		return Failure("bot/unavailable", "This file cannot be read here")
	}
	content, err := v.file(path, wholeFileLimit)
	if err != nil {
		return Failure("bot/unavailable", "This file cannot be read here")
	}
	text := []rune(strings.ToValidUTF8(string(content), "�"))
	size := min(len(text), 200_000)
	return Success(object{"text": string(text[:size]), "whole": len(text) == size})
}

// allowedParts gives attachment lookups the same conversation scope as the
// selected Bot, group or group member. A historical seq always belongs to one part.
func (w *workspace) allowedParts(id string) []string {
	if room := w.roomOf(id); room != nil {
		return append(partIDs(objects(room["parts"])), roomPart(room))
	}
	for _, room := range w.all("rooms") {
		for _, member := range stringsOf(room["members"]) {
			current := str(obj(room["sessions"])[member])
			older := partIDs(objects(obj(room["segments"])[member]))
			if current == id || slices.Contains(older, id) {
				return append(older, current)
			}
		}
	}
	if bot := w.entity("bots", firstString(w.ownerOf(id), id)); bot != nil {
		return allPartIDs(bot)
	}
	return nil
}

func (v *readView) findAttachment(parts []string, kind, want string) object {
	if want == "" {
		return nil
	}
	for i := len(parts) - 1; i >= 0; i-- {
		events := v.jsonRows(`SELECT DISTINCT e.line FROM session_events e, json_tree(e.line) t
			WHERE e.session_id = ? AND e.type = 'user/message' AND t.key='attachmentId' AND t.value=? ORDER BY e.seq DESC`,
			parts[i], want)
		for _, event := range events {
			for _, block := range objects(obj(event["data"])["content"]) {
				ref := obj(block["attachment"])
				if str(block["type"]) == kind && str(ref["attachmentId"]) == want {
					return ref
				}
			}
		}
	}
	return nil
}

func imageRead(v *readView, body object) Reply {
	parts := v.workspace().allowedParts(str(body["sessionId"]))
	if len(parts) == 0 {
		return Failure("bot/not-found", "Unknown session")
	}
	ref := v.findAttachment(parts, "image", str(body["attachmentId"]))
	if ref == nil {
		return Failure("bot/not-found", "Unknown attachment")
	}
	path := v.attachmentRef(str(ref["attachmentId"]), false)
	data, err := v.file(path, wholeFileLimit)
	if err != nil {
		return Failure("bot/not-found", "Unknown attachment")
	}
	mime := firstString(ref["mediaType"], ref["mime"], ref["mimeType"], "image/png")
	if yes(body["preview"]) {
		if preview := thumbnail(data); preview != nil {
			return Success(object{"mime": "image/jpeg", "data": base64.StdEncoding.EncodeToString(preview), "preview": true})
		}
	}
	return Success(object{"mime": mime, "data": base64.StdEncoding.EncodeToString(data)})
}

func thumbnail(data []byte) []byte {
	const edge = 512
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || max(cfg.Width, cfg.Height) <= edge || max(cfg.Width, cfg.Height) > 8192 ||
		int64(cfg.Width)*int64(cfg.Height) > 32_000_000 {
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	longest := max(cfg.Width, cfg.Height)
	width, height := max(1, cfg.Width*edge/longest), max(1, cfg.Height*edge/longest)
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	bounds := src.Bounds()
	for y := range height {
		for x := range width {
			dst.Set(x, y, src.At(bounds.Min.X+x*cfg.Width/width, bounds.Min.Y+y*cfg.Height/height))
		}
	}
	var encoded bytes.Buffer
	if jpeg.Encode(&encoded, dst, &jpeg.Options{Quality: 75}) != nil {
		return nil
	}
	return encoded.Bytes()
}

func download(v *readView, body object) Reply {
	_, chunked := body["offset"]
	offset, ok := integer(nonNull(body["offset"], 0))
	if !ok || offset < 0 || (chunked && body["offset"] == nil) {
		return Failure("bot/invalid", "Invalid file offset")
	}
	id := str(body["attachmentId"])
	seq, presented := integer(body["seq"])
	if id == "" && !presented {
		return Failure("bot/invalid", "No file named")
	}
	sessionID := str(body["sessionId"])
	parts := v.workspace().allowedParts(sessionID)
	if len(parts) == 0 {
		return Failure("bot/not-found", "Unknown session")
	}
	if presented {
		if !slices.Contains(parts, sessionID) {
			return missingDownload()
		}
		event := first(v.jsonRows("SELECT line FROM session_events WHERE session_id = ? AND seq = ? AND type = 'deliverables/presented'",
			sessionID, seq))
		files := objects(obj(event["data"])["files"])
		index := number(body["index"])
		if index < 0 || index >= int64(len(files)) {
			return missingDownload()
		}
		file := files[index]
		path := str(file["path"])
		f, err := v.openWorkspaceFile(sessionID, path)
		if err != nil {
			return missingDownload()
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return missingDownload()
		}
		version := fileVersion(info)
		return fileReply(f, info.Size(), offset, chunked, body["version"], version,
			firstString(file["name"], fileName(path)), fileMIME(path))
	}
	ref := v.findAttachment(parts, "file", id)
	path := v.attachmentRef(id, true)
	if ref == nil || path == "" || v.home == nil {
		return missingDownload()
	}
	f, err := v.home.Open(path)
	if err != nil {
		return missingDownload()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return missingDownload()
	}
	name := fileName(str(ref["name"]))
	return fileReply(f, info.Size(), offset, chunked, body["version"], id, name,
		firstString(ref["mediaType"], ref["mime"], ref["mimeType"], fileMIME(name)))
}

func fileVersion(info fs.FileInfo) string {
	ms := strconv.FormatFloat(float64(info.ModTime().UnixNano())/1e6, 'f', -1, 64)
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d:%d:%s", stat.Dev, stat.Ino, info.Size(), ms)
	}
	return fmt.Sprintf("0:0:%d:%s", info.Size(), ms)
}

func fileReply(f *os.File, size, offset int64, chunked bool, expected any, version, name, mime string) Reply {
	result := object{"name": name, "mime": mime, "size": size}
	if !chunked {
		if size > wholeFileLimit {
			return Failure("bot/refused", "This file is too large to save here (over 16 MB)")
		}
		data, err := readLimited(f, wholeFileLimit)
		if err != nil || int64(len(data)) != size {
			return missingDownload()
		}
		result["bytes"] = base64.StdEncoding.EncodeToString(data)
		return Success(result)
	}
	if offset > size || (expected != nil && str(expected) != version) {
		return missingDownload()
	}
	buf := make([]byte, min(chunkSize, size-offset))
	if len(buf) != 0 {
		if n, err := f.ReadAt(buf, offset); len(buf) != n || (err != nil && !errors.Is(err, io.EOF)) {
			return missingDownload()
		}
	}
	next := offset + int64(len(buf))
	result["bytes"] = base64.StdEncoding.EncodeToString(buf)
	result["version"], result["nextOffset"], result["done"] = version, next, next >= size
	return Success(result)
}

func missingDownload() Reply { return Failure("bot/not-found", "This file is no longer available") }

func (v *readView) workspaceFolders(sessionID string) []string {
	ws := v.workspace()
	bot := ws.entity("bots", firstString(ws.ownerOf(sessionID), sessionID))
	room := ws.roomOf(sessionID)
	if room == nil {
		id, _ := ws.roomMembership(sessionID)
		room = ws.entity("rooms", id)
	}
	primary := sessionID
	if sessionID == str(room["id"]) {
		primary = roomPart(room)
	} else if sessionID == str(bot["id"]) && !slices.Contains(allPartIDs(bot), sessionID) {
		primary = currentPart(bot)
	}
	db := first(v.rowMap(v.db, "SELECT cwd FROM sessions WHERE id=?", primary))
	return []string{str(db["cwd"]), str(bot["workDir"]), str(room["workDir"]),
		str(obj(ws.fields["prefs"])["workDir"]), str(v.record("teams", str(ws.fields["workspaceId"]))["workspace"])}
}

func (v *readView) openWorkspaceFile(sessionID, path string) (*os.File, error) {
	if path == "" {
		return nil, fs.ErrNotExist
	}
	isAbsolute := filepath.IsAbs(path)
	if isAbsolute && v.resolvePath != nil {
		path = v.resolvePath(path)
	}
	var foundFolder bool
	for _, folder := range v.workspaceFolders(sessionID) {
		if v.resolvePath != nil {
			folder = v.resolvePath(folder)
		}
		if !filepath.IsAbs(folder) {
			continue
		}
		folder, err := filepath.EvalSymlinks(folder)
		if err != nil {
			continue
		}
		foundFolder = true
		candidate := path
		if !isAbsolute {
			candidate = filepath.Join(folder, path)
		}
		relative, err := filepath.Rel(folder, candidate)
		if err != nil || relative == "." || !filepath.IsLocal(relative) {
			if !isAbsolute {
				return nil, fs.ErrPermission
			}
			continue
		}
		// Deny direct or symlinked access to the Go data directory even when a
		// workspace encloses it. OpenRoot also prevents escaping the workspace.
		expanded, err := filepath.EvalSymlinks(candidate)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrPermission
		}
		if expanded == "" {
			expanded = candidate
		}
		if v.home != nil {
			realHome, err := filepath.EvalSymlinks(v.home.Name())
			if err != nil {
				return nil, fs.ErrPermission
			}
			fromHome, err := filepath.Rel(realHome, expanded)
			if err == nil && filepath.IsLocal(fromHome) {
				return nil, fs.ErrPermission
			}
		}
		root, err := os.OpenRoot(folder)
		if err != nil {
			return nil, err
		}
		clean, err := filepath.Rel(folder, expanded)
		if err != nil || !filepath.IsLocal(clean) {
			root.Close()
			return nil, fs.ErrPermission
		}
		f, err := root.Open(clean)
		root.Close()
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return nil, fs.ErrNotExist
		}
		return f, nil
	}
	if !foundFolder {
		return nil, fs.ErrNotExist
	}
	return nil, fs.ErrPermission
}

func markdownImage(v *readView, body object) Reply {
	path := strings.TrimSpace(str(body["path"]))
	if path == "" {
		return Failure("bot/invalid", "No image named")
	}
	path, _, _ = strings.Cut(path, "#")
	path, _, _ = strings.Cut(path, "?")
	u, err := url.Parse(path)
	if err == nil && u.Scheme != "" {
		if u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.User != nil {
			return Failure("bot/invalid", "Unsupported image scheme")
		}
		path = u.Path
	} else if decoded, err := url.PathUnescape(path); err == nil {
		path = decoded
	}
	sid := str(body["sessionId"])
	if len(v.workspace().allowedParts(sid)) == 0 {
		return Failure("bot/not-found", "Unknown session")
	}
	f, err := v.openWorkspaceFile(sid, path)
	if errors.Is(err, fs.ErrPermission) {
		return Failure("bot/forbidden", "Image outside workspace")
	}
	if err != nil {
		return Failure("bot/not-found", "Image not found")
	}
	defer f.Close()
	mime := imageMIME[strings.ToLower(filepath.Ext(path))]
	if mime == "" {
		return Failure("bot/invalid", "Unsupported image format")
	}
	data, err := readLimited(f, markdownLimit)
	if errors.Is(err, errTooLarge) {
		return Failure("bot/refused", "Image too large")
	}
	if err != nil {
		return Failure("bot/not-found", "Image not found")
	}
	hash := sha256.Sum256(data)
	rev := fmt.Sprintf("%d:%s", len(data), hex.EncodeToString(hash[:8]))
	answer := object{"mime": mime, "size": len(data), "rev": rev}
	if str(body["knownRev"]) == rev {
		answer["unchanged"] = true
	} else {
		answer["bytes"] = base64.StdEncoding.EncodeToString(data)
	}
	return Success(answer)
}

func avatarLibrary(v *readView, body object) Reply {
	content, err := v.file("avatars/index.json", 1<<20)
	var doc object
	if err == nil {
		_ = decodeStored(string(content), &doc)
	}
	ordered := []object{}
	for _, entry := range objects(doc["items"]) {
		if digestPattern.MatchString(str(entry["id"])) && pictureExtension[str(entry["mime"])] != "" {
			ordered = append(ordered, entry)
		}
	}
	slices.Reverse(ordered)
	sort.SliceStable(ordered, func(i, j int) bool { return number(ordered[i]["createdAt"]) > number(ordered[j]["createdAt"]) })
	offset, _ := coercedInteger(body["offset"])
	offset = max(0, offset)
	limit, _ := coercedInteger(body["limit"])
	if limit == 0 {
		limit = 48
	}
	limit = min(48, max(1, limit))
	begin := min(int64(len(ordered)), offset)
	page := ordered[begin:min(int64(len(ordered)), begin+limit)]
	items := []object{}
	for _, row := range page {
		mime := str(row["mime"])
		id := str(row["id"])
		file, err := v.file("avatars/files/"+id+"."+pictureExtension[mime], 1<<20)
		if err == nil {
			if sha256.Sum256(file) != mustDigest(id) {
				continue
			}
			item := selectKeys(row, "id", "mime", "name", "bytes", "createdAt")
			item["image"] = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(file)
			items = append(items, item)
		}
	}
	return Success(object{"items": items, "next": offset + int64(len(page)), "total": len(ordered)})
}

func mustDigest(value string) (digest [32]byte) {
	_, _ = hex.Decode(digest[:], []byte(value))
	return digest
}
