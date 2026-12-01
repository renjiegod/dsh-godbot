package migrate

//lint:file-ignore ST1005 workspace archive errors keep the JS command's messages (src/host/backup-files.js)

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	"golang.org/x/crypto/scrypt"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/session/v4log"
)

// The workspace archive: Godbot 0.2.71's `godbot workspace backup` bundle
// (src/host/workspace-archive.js, src/host/backup-files.js), read and written
// with the same format so a JS backup restores into a Go home and a Go backup
// into a JS profile. The helpers here port backup-files.js.

// ArchiveFormat is the bundle's format field.
const ArchiveFormat = "dsh-godbot-workspace/v2"

var archiveMagic = []byte("GODBOT1\n")

// seal encrypts a bundle: magic, 16 bytes of scrypt salt, a 12-byte nonce, the
// AES-256-GCM tag, then the gzipped JSON (AAD: the magic).
func seal(value any, password string) ([]byte, error) {
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	// Node's scryptSync defaults: N=16384, r=8, p=1.
	key, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	var plain bytes.Buffer
	zw := gzip.NewWriter(&plain)
	if _, err := zw.Write(jsvalue.Stringify(value)); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, plain.Bytes(), archiveMagic)
	body, tag := sealed[:len(sealed)-16], sealed[len(sealed)-16:]
	out := make([]byte, 0, 52+len(body))
	out = append(out, archiveMagic...)
	out = append(out, salt...)
	out = append(out, nonce...)
	out = append(out, tag...)
	return append(out, body...), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// unseal decrypts a bundle with backup-files.js unseal's checks and messages.
func unseal(input []byte, password string) (any, error) {
	if len(input) < 53 || !bytes.Equal(input[:8], archiveMagic) {
		return nil, errors.New("Invalid Godbot backup")
	}
	key, err := scrypt.Key([]byte(password), input[8:24], 16384, 8, 1, 32)
	if err != nil {
		return nil, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	sealed := append(append([]byte(nil), input[52:]...), input[36:52]...)
	plain, err := gcm.Open(nil, input[24:36], sealed, archiveMagic)
	if err != nil {
		return nil, errors.New("Backup password or authentication tag is invalid")
	}
	zr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return nil, errors.New("incorrect header check")
	}
	text, err := io.ReadAll(zr)
	if err != nil {
		return nil, errors.New("unexpected end of file")
	}
	return jsvalue.Parse(text)
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// decodeFile reads an entry's bytes and checks their digest.
func decodeFile(file *jsvalue.Object) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(file.GetString("data"))
	if err != nil {
		// Buffer.from(…, 'base64') ignores what is not base64; a digest check follows.
		data, _ = base64.RawStdEncoding.DecodeString(strings.TrimRight(file.GetString("data"), "="))
	}
	if sha(data) != file.GetString("sha256") {
		return nil, errors.New("Backup object digest mismatch")
	}
	return data, nil
}

// inside is backup-files.js inside(root, path).
func inside(root, path string) bool {
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == ".." {
			return false
		}
	}
	return true
}

// child joins a relative archive path under root, refusing anything that could
// leave it.
func child(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || strings.ContainsAny(rel, "\\\x00") {
		return "", errors.New("Invalid relative backup path")
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("Invalid relative backup path")
		}
	}
	return filepath.Join(root, filepath.FromSlash(rel)), nil
}

// tree lists a directory as archive entries (backup-files.js tree): the root, then
// each directory, file (with its bytes) and relative symbolic link inside it.
// With allow, only those names are taken from the root.
func tree(root string, allow map[string]bool) ([]any, error) {
	var files []any
	var visit func(rel string) error
	visit = func(rel string) error {
		p := root
		if rel != "" {
			var err error
			if p, err = child(root, rel); err != nil {
				return err
			}
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			resolved, rerr := filepath.EvalSymlinks(p)
			realRoot, _ := filepath.EvalSymlinks(root)
			if rel == "" || filepath.IsAbs(link) || !inside(root, filepath.Join(filepath.Dir(p), link)) || rerr != nil || !inside(realRoot, resolved) {
				return fmt.Errorf("Managed workspace link points outside the archive: %s", p)
			}
			files = append(files, jsvalue.Obj("path", rel, "link", link))
		case info.IsDir():
			files = append(files, jsvalue.Obj("path", rel, "directory", true))
			entries, err := os.ReadDir(p)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				name := entry.Name()
				if rel != "" || allow == nil || allow[name] {
					next := name
					if rel != "" {
						next = rel + "/" + name
					}
					if err := visit(next); err != nil {
						return err
					}
				}
			}
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files = append(files, jsvalue.Obj("path", rel, "data", base64.StdEncoding.EncodeToString(data), "sha256", sha(data),
				"executable", info.Mode()&0o100 != 0))
		default:
			return fmt.Errorf("Unsupported file in managed workspace: %s", p)
		}
		return nil
	}
	if _, err := os.Lstat(root); err == nil {
		if err := visit(""); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// unpackTree writes archive entries under staging (backup-files.js unpackTree):
// directories and files first, symbolic links last, and none may leave staging.
func unpackTree(staging string, files []any, allow map[string]bool) error {
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return err
	}
	for _, item := range files {
		f, _ := item.(*jsvalue.Object)
		if f == nil {
			return errors.New("Invalid workspace member")
		}
		rel := f.GetString("path")
		if rel == "" && f.Has("directory") {
			continue
		}
		if allow != nil && !allow[strings.Split(rel, "/")[0]] {
			return errors.New("Invalid workspace member")
		}
		path, err := child(staging, rel)
		if err != nil {
			return err
		}
		if f.Has("link") {
			continue
		}
		if dir, _ := f.Get("directory"); dir == true {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return err
			}
			continue
		}
		data, err := decodeFile(f)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if exec, _ := f.Get("executable"); exec == true {
			mode = 0o700
		}
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, werr := out.Write(data)
		if cerr := out.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return werr
		}
	}
	// Links last: no regular entry may ever be written through one.
	for _, item := range files {
		f := item.(*jsvalue.Object)
		if !f.Has("link") {
			continue
		}
		path, err := child(staging, f.GetString("path"))
		if err != nil {
			return err
		}
		link, isString := jsvalue.String(jsvalue.Val(f.Get("link")))
		if !isString || filepath.IsAbs(link) || !inside(staging, filepath.Join(filepath.Dir(path), link)) {
			return errors.New("Invalid managed workspace link")
		}
		for parent := filepath.Dir(path); parent != staging; parent = filepath.Dir(parent) {
			info, err := os.Lstat(parent)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return errors.New("A symlink cannot be an archive entry parent")
			}
		}
		if err := os.Symlink(link, path); err != nil {
			return err
		}
	}
	realStaging, err := filepath.EvalSymlinks(staging)
	if err != nil {
		return err
	}
	for _, item := range files {
		f := item.(*jsvalue.Object)
		if !f.Has("link") {
			continue
		}
		path, _ := child(staging, f.GetString("path"))
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || !inside(realStaging, resolved) {
			return errors.New("The restored symbolic link escapes the managed directory")
		}
	}
	return nil
}

// archiveSessionRefs is backup-files.js sessionRefs: the sessions a team state names.
func archiveSessionRefs(state *jsvalue.Object) map[string]bool {
	known := map[string]bool{}
	add := func(v any) {
		if s, ok := v.(string); ok && s != "" {
			known[s] = true
		}
	}
	addParts := func(list []any) {
		for _, p := range list {
			if obj, ok := p.(*jsvalue.Object); ok {
				add(jsvalue.Val(obj.Get("sessionId")))
			}
		}
	}
	if bots := state.GetObject("bots"); bots != nil {
		for _, id := range bots.Keys() {
			known[id] = true
			bot, _ := jsvalue.Val(bots.Get(id)).(*jsvalue.Object)
			if bot == nil {
				continue
			}
			add(jsvalue.Val(bot.Get("sessionId")))
			addParts(bot.GetArray("segments"))
			open := bot.GetArray("openParts")
			addParts(open)
			for _, p := range open {
				if obj, ok := p.(*jsvalue.Object); ok {
					addParts(obj.GetArray("segments"))
				}
			}
		}
	}
	if rooms := state.GetObject("rooms"); rooms != nil {
		for _, id := range rooms.Keys() {
			known[id] = true
			room, _ := jsvalue.Val(rooms.Get(id)).(*jsvalue.Object)
			if room == nil {
				continue
			}
			add(jsvalue.Val(room.Get("sessionId")))
			if sessions := room.GetObject("sessions"); sessions != nil {
				for _, key := range sessions.Keys() {
					add(jsvalue.Val(sessions.Get(key)))
				}
			}
			addParts(room.GetArray("parts"))
			if segments := room.GetObject("segments"); segments != nil {
				for _, key := range segments.Keys() {
					if list, ok := jsvalue.Val(segments.Get(key)).([]any); ok {
						addParts(list)
					}
				}
			}
		}
	}
	for _, entry := range state.GetArray("privateArchives") {
		if obj, ok := entry.(*jsvalue.Object); ok {
			add(jsvalue.Val(obj.Get("id")))
			for _, s := range obj.GetArray("sessionIds") {
				add(s)
			}
		}
	}
	if agents := state.GetObject("agents"); agents != nil {
		for _, id := range agents.Keys() {
			if agent, ok := jsvalue.Val(agents.Get(id)).(*jsvalue.Object); ok {
				for _, s := range agent.GetArray("sessions") {
					add(s)
				}
			}
		}
	}
	return known
}

// sessionHead is a session's identity and parent.
type sessionHead struct{ id, parent string }

// includeDescendants adds every descendant of roots through parentSession.
func includeDescendants(roots map[string]bool, heads []sessionHead) map[string]bool {
	children := map[string][]string{}
	for _, h := range heads {
		if h.parent != "" {
			children[h.parent] = append(children[h.parent], h.id)
		}
	}
	queue := make([]string, 0, len(roots))
	for id := range roots {
		queue = append(queue, id)
	}
	sort.Strings(queue)
	for i := 0; i < len(queue); i++ {
		for _, id := range children[queue[i]] {
			if !roots[id] {
				roots[id] = true
				queue = append(queue, id)
			}
		}
	}
	return roots
}

var attachmentID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// orderedSet keeps insertion order (a JavaScript Map's keys).
type orderedSet struct {
	keys []string
	vals map[string]string
}

func (s *orderedSet) set(key, value string) {
	if s.vals == nil {
		s.vals = map[string]string{}
	}
	if _, ok := s.vals[key]; !ok {
		s.keys = append(s.keys, key)
	}
	s.vals[key] = value
}

// collectAttachments finds the attachment objects a value refers to (paths under
// attachments/v1, and the digest each must have).
func collectAttachments(value any, objects *orderedSet) {
	switch t := value.(type) {
	case *jsvalue.Object:
		if id, ok := jsvalue.Val(t.Get("attachmentId")).(string); ok && attachmentID.MatchString(id) {
			digest := id[7:]
			if media, _ := t.Get("mediaType"); truthy(media) {
				objects.set("objects/"+digest[:2]+"/"+digest, digest)
			} else {
				name := "undefined"
				if v, ok := t.Get("name"); ok {
					name = jsText(v)
				}
				objects.set("file-objects/"+digest[:2]+"/"+digest, digest)
				objects.set("files/"+digest[:2]+"/"+digest+"/"+name, digest)
			}
		}
		for _, key := range t.Keys() {
			collectAttachments(jsvalue.Val(t.Get(key)), objects)
		}
	case []any:
		for _, item := range t {
			collectAttachments(item, objects)
		}
	}
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && t == t
	case string:
		return t != ""
	}
	return true
}

// jsText is String(value) for the values a name can hold.
func jsText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return jsvalue.FormatNumber(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	case *jsvalue.Object:
		return "[object Object]"
	}
	return ""
}

// pathKey names the fields mapFields remaps.
var pathKey = regexp.MustCompile(`^(?:cwd|path|root|workDir|workspaceRoot|sourceRoot|sourceCwd|sourceGitDir|realRoot|folder|workspace)$`)

// mapFields remaps the absolute paths of a value's path fields.
func mapFields(value any, mapper func(string) string, key string) any {
	switch t := value.(type) {
	case string:
		if pathKey.MatchString(key) {
			return mapper(t)
		}
		return t
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = mapFields(item, mapper, key)
		}
		return out
	case *jsvalue.Object:
		out := jsvalue.NewObject()
		for _, k := range t.Keys() {
			out.Set(k, mapFields(jsvalue.Val(t.Get(k)), mapper, k))
		}
		return out
	}
	return value
}

// pathPair maps one absolute root to another.
type pathPair struct{ from, to string }

// jsNormalize is path.normalize for an absolute POSIX path: a trailing slash stays.
func jsNormalize(p string) string {
	clean := filepath.Clean(p)
	if strings.HasSuffix(p, "/") && clean != "/" {
		return clean + "/"
	}
	return clean
}

// jsJoin is path.join.
func jsJoin(a, rel string) string {
	if rel == "" {
		return jsNormalize(a)
	}
	return jsNormalize(a + "/" + rel)
}

// jsRelative is path.relative for absolute paths.
func jsRelative(from, to string) string {
	rel, err := filepath.Rel(filepath.Clean(from), filepath.Clean(to))
	if err != nil || rel == "." {
		return ""
	}
	return rel
}

// remapper is backup-files.js remapper: the longest matching root wins; a path
// recorded through a system alias (/var on macOS) is matched by its real path.
func remapper(pairs []pathPair) func(string) string {
	var sorted []pathPair
	for _, p := range pairs {
		if filepath.IsAbs(p.from) && filepath.IsAbs(p.to) {
			sorted = append(sorted, p)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i].from) > len(sorted[j].from) })
	return func(path string) string {
		if !filepath.IsAbs(path) {
			return path
		}
		for _, p := range sorted {
			if inside(p.from, path) {
				return jsJoin(p.to, jsRelative(p.from, path))
			}
		}
		parent := jsNormalize(path)
		for {
			if _, err := os.Stat(parent); err == nil || filepath.Dir(parent) == parent {
				break
			}
			parent = filepath.Dir(parent)
		}
		if _, err := os.Stat(parent); err == nil {
			if real, err := filepath.EvalSymlinks(parent); err == nil {
				canonical := jsJoin(real, jsRelative(parent, path))
				for _, p := range sorted {
					if inside(p.from, canonical) {
						return jsJoin(p.to, jsRelative(p.from, canonical))
					}
				}
			}
		}
		return jsNormalize(path)
	}
}

// projectKey is the dsh sessions folder of a working directory.
func projectKey(cwd string) string {
	if cwd == "" {
		return "_no-cwd"
	}
	var b strings.Builder
	separator := false
	for _, r := range cwd {
		if r == '/' || r == '\\' || r == ':' {
			if !separator {
				b.WriteByte('-')
			}
			separator = true
			continue
		}
		separator = false
		switch {
		case r < 0x80 && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'):
			b.WriteRune(r)
		default:
			units := utf16.Encode([]rune{r})
			for _, u := range units {
				fmt.Fprintf(&b, "~%04X", u)
			}
		}
	}
	src := strings.TrimLeft(b.String(), "-")
	if src == "" {
		src = "root"
	}
	if len(src) > 251 {
		src = src[:251]
	}
	return "--" + src + "--"
}

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// logRelative is where a session's log lives under dsh's sessions folder.
func logRelative(id, cwd, name string) (string, error) {
	if !sessionIDPattern.MatchString(id) || (name != "session.v4.jsonl" && name != "session.v4.jsonl.zstd") {
		return "", errors.New("Invalid owned Session identity or filename")
	}
	return projectKey(cwd) + "/" + id + "/" + name, nil
}

// decodeLog reads an archived session log.
func decodeLog(name string, data []byte) (*v4log.Log, error) {
	log, err := v4log.Decode(name, data)
	if err != nil {
		return nil, err
	}
	if log.Header.Version != v4log.FormatVersion {
		return nil, errors.New("Unsupported DSH Session format")
	}
	return log, nil
}
