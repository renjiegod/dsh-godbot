package tools

// The file tools (dsh-tool-fs, dsh-tool-fs-search): read, read_image, write,
// edit, glob and grep. Paths resolve against the session's working directory.
// write and edit check the sandbox's writable roots in process (the fs fence)
// and may ask once for a wider mode.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// Read limits (read-render.ts).
const (
	ReadMaxLineLength = 2000
	ReadMaxBytes      = 50 * 1024
	ReadDefaultLimit  = 2000
	GlobMaxResults    = 100
	GrepMaxMatches    = 250
)

// Images keeps the images read_image returns (session.Attachments).
type Images interface {
	SaveImage(ctx context.Context, data []byte, mediaType, name string) (session.ImageRef, error)
}

func (s *Set) resolve(ctx context.Context, call agent.ToolCall, path string) (string, SessionInfo, error) {
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return "", info, err
	}
	if path == "" {
		return "", info, argsError([]string{`missing required property "file_path"`})
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.cwdOf(call.SessionID, info), path)
	}
	return filepath.Clean(path), info, nil
}

type readArgs struct {
	FilePath string   `json:"file_path"`
	Offset   *float64 `json:"offset"`
	Limit    *float64 `json:"limit"`
}

func (s *Set) read(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args readArgs
	if err := decode(mustSchema("read"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	path, _, err := s.resolve(ctx, call, args.FilePath)
	if err != nil {
		return agent.ToolResult{}, err
	}
	offset, limit := 1, ReadDefaultLimit
	if args.Offset != nil {
		offset = int(*args.Offset)
	}
	if args.Limit != nil {
		limit = int(*args.Limit)
	}
	if offset < 1 || limit < 1 {
		return agent.ToolResult{}, argsError([]string{"offset and limit must be positive"})
	}
	file, err := os.Open(path)
	if err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	defer file.Close()
	if stat, err := file.Stat(); err == nil && stat.IsDir() {
		return agent.ToolResult{}, toolError("FsError", "EISDIR", path+" is a directory; use glob to list it")
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	var lines []string
	total, bytesOut, capped := 0, 0, false
	for scanner.Scan() {
		total++
		if total < offset || len(lines) >= limit || capped {
			continue
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if utf8.RuneCountInString(line) > ReadMaxLineLength {
			line = string([]rune(line)[:ReadMaxLineLength]) + fmt.Sprintf("... (line truncated to %d chars)", ReadMaxLineLength)
		}
		entry := fmt.Sprintf("%d: %s", total, line)
		if bytesOut+len(entry)+1 > ReadMaxBytes {
			capped = true
			continue
		}
		bytesOut += len(entry) + 1
		lines = append(lines, entry)
	}
	if err := scanner.Err(); err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	end := offset - 1 + len(lines)
	var footer string
	switch {
	case capped:
		footer = fmt.Sprintf("(Output capped. Showing lines %d-%d. Use offset=%d to continue.)", offset, end, end+1)
	case end < total:
		footer = fmt.Sprintf("(Showing lines %d-%d of %d. Use offset=%d to continue.)", offset, end, total, end+1)
	default:
		footer = fmt.Sprintf("(End of file - total %d lines)", total)
	}
	body := footer
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n\n" + footer
	}
	text := "<path>" + path + "</path>\n<type>file</type>\n<content>\n" + body + "\n</content>"
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"path": path, "totalLines": total})}, nil
}

func fsError(err error, path string) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return toolError("FsError", "ENOENT", "file not found: "+path)
	case errors.Is(err, fs.ErrPermission):
		return toolError("FsError", "EACCES", "permission denied: "+path)
	}
	return toolError("FsError", "EIO", err.Error())
}

func (s *Set) readImage(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	if err := decode(mustSchema("read_image"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	path, _, err := s.resolve(ctx, call, args.FilePath)
	if err != nil {
		return agent.ToolResult{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	mediaType, size, err := session.DetectImage(data)
	if err != nil {
		return agent.ToolResult{}, toolError("ImageError", "UNSUPPORTED_IMAGE", "not a PNG, JPEG, WebP or GIF image: "+path)
	}
	text := fmt.Sprintf("<path>%s</path>\n<type>image</type>\n<content>\n%s image, %dx%d px, %d bytes\n</content>", path, mediaType, size.Width, size.Height, len(data))
	if s.cfg.Images == nil {
		return agent.ToolResult{}, toolError("ToolContextUnavailableError", CodeUnavailable, "images cannot be attached in this host")
	}
	ref, err := s.cfg.Images.SaveImage(ctx, data, mediaType, filepath.Base(path))
	if err != nil {
		return agent.ToolResult{}, toolError("ImageError", "IMAGE_REJECTED", err.Error())
	}
	return agent.ToolResult{Content: []llm.Block{llm.Text(text), {Type: llm.BlockImage, Attachment: mustJSON(ref)}}}, nil
}

type writeArgs struct {
	FilePath           string `json:"file_path"`
	Content            string `json:"content"`
	OldString          string `json:"old_string"`
	NewString          string `json:"new_string"`
	ReplaceAll         bool   `json:"replace_all"`
	SandboxPermissions string `json:"sandbox_permissions"`
	Justification      string `json:"justification"`
}

// fence checks a write against the sandbox, escalating once when asked.
func (s *Set) fence(ctx context.Context, call agent.ToolCall, info SessionInfo, path string, args writeArgs) error {
	if err := validateEscalation(args.SandboxPermissions, args.Justification); err != nil {
		return err
	}
	policy, err := s.policyOf(ctx, call.SessionID, info)
	if err != nil {
		return err
	}
	if args.SandboxPermissions != "" {
		approve := func(ctx context.Context, reason string) (Outcome, error) { return s.ask(ctx, call, reason) }
		mode, err := Escalate(ctx, SandboxMode(args.SandboxPermissions), policy.Mode, args.Justification, "operation", approve)
		if err != nil {
			return err
		}
		policy.Mode = mode
	}
	if !policy.Writable(path) {
		return toolError("SandboxDeniedError", CodeSandboxDenied, sandboxDenialMarker(policy.Mode)+" "+path+"\n"+escalationHint("operation"))
	}
	return nil
}

func (s *Set) write(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args writeArgs
	if err := decode(mustSchema("write"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	path, info, err := s.resolve(ctx, call, args.FilePath)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if err := s.fence(ctx, call, info, path, args); err != nil {
		return agent.ToolResult{}, err
	}
	verb := "Updated"
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		verb = "Created"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	if err := os.WriteFile(path, []byte(args.Content), 0o644); err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	text := "<path>" + path + "</path>\n<type>file</type>\n<content>\n" + verb + " file\n</content>"
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]string{"path": path, "operation": strings.ToLower(verb)})}, nil
}

func (s *Set) edit(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args writeArgs
	if err := decode(mustSchema("edit"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	path, info, err := s.resolve(ctx, call, args.FilePath)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if err := s.fence(ctx, call, info, path, args); err != nil {
		return agent.ToolResult{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	text := string(raw)
	if args.OldString == "" {
		return agent.ToolResult{}, toolError("FsError", "EDIT_NO_MATCH", "old_string must not be empty")
	}
	count := strings.Count(text, args.OldString)
	switch {
	case count == 0:
		return agent.ToolResult{}, toolError("FsError", "EDIT_NO_MATCH", "old_string was not found in "+path)
	case count > 1 && !args.ReplaceAll:
		return agent.ToolResult{}, toolError("FsError", "EDIT_AMBIGUOUS",
			fmt.Sprintf("old_string appears %d times in %s; add context to make it unique or set replace_all", count, path))
	}
	if args.ReplaceAll {
		text = strings.ReplaceAll(text, args.OldString, args.NewString)
	} else {
		text = strings.Replace(text, args.OldString, args.NewString, 1)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return agent.ToolResult{}, fsError(err, path)
	}
	message := "The file " + path + " has been updated successfully."
	if args.ReplaceAll {
		message = "The file " + path + " has been updated. All occurrences were successfully replaced."
	}
	return agent.ToolResult{Content: textBlocks(message), Meta: mustJSON(map[string]any{"path": path, "replacements": count})}, nil
}

// globPattern compiles a glob with ** for any depth.
func globPattern(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '*' && i+1 < len(pattern) && pattern[i+1] == '*':
			i++
			if i+1 < len(pattern) && pattern[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			end := strings.IndexByte(pattern[i:], '}')
			if end < 0 {
				b.WriteString(regexp.QuoteMeta(string(c)))
				continue
			}
			alternatives := strings.Split(pattern[i+1:i+end], ",")
			for j, alt := range alternatives {
				alternatives[j] = regexp.QuoteMeta(alt)
			}
			b.WriteString("(?:" + strings.Join(alternatives, "|") + ")")
			i += end
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

var skippedDirs = map[string]bool{".git": true, ".hg": true, ".svn": true, ".jj": true, ".sl": true}

// walk lists the files under root, relative to it, newest first then by name.
func walk(ctx context.Context, root string, keep func(rel string) bool) ([]string, error) {
	type found struct {
		rel string
		mod int64
	}
	var out []found
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if d.IsDir() {
			if path != root && skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if keep(rel) {
			var mod int64
			if fi, err := d.Info(); err == nil {
				mod = fi.ModTime().UnixNano()
			}
			out = append(out, found{rel, mod})
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].mod != out[j].mod {
			return out[i].mod > out[j].mod
		}
		return out[i].rel < out[j].rel
	})
	paths := make([]string, len(out))
	for i, f := range out {
		paths[i] = f.rel
	}
	return paths, err
}

func (s *Set) searchRoot(ctx context.Context, call agent.ToolCall, path string) (string, error) {
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return "", err
	}
	root := s.cwdOf(call.SessionID, info)
	if path != "" {
		if filepath.IsAbs(path) {
			root = path
		} else {
			root = filepath.Join(root, path)
		}
	}
	if root == "" {
		return "", toolError("FsError", "ENOENT", "no directory to search")
	}
	return filepath.Clean(root), nil
}

func (s *Set) glob(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := decode(mustSchema("glob"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	root, err := s.searchRoot(ctx, call, args.Path)
	if err != nil {
		return agent.ToolResult{}, err
	}
	re, err := globPattern(args.Pattern)
	if err != nil {
		return agent.ToolResult{}, argsError([]string{"invalid pattern: " + err.Error()})
	}
	// A pattern without a separator matches the basename at any depth.
	match := re.MatchString
	if !strings.Contains(args.Pattern, "/") {
		match = func(rel string) bool { return re.MatchString(pathBase(rel)) }
	}
	paths, err := walk(ctx, root, match)
	if err != nil {
		return agent.ToolResult{}, err
	}
	total := len(paths)
	text := "No files found"
	switch {
	case total > GlobMaxResults:
		text = strings.Join(paths[:GlobMaxResults], "\n") + fmt.Sprintf("\n\n(Showing %d of %d paths. The complete result could not be saved; narrow pattern or path to see more.)", GlobMaxResults, total)
	case total > 0:
		text = strings.Join(paths, "\n")
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"root": root, "total": total})}, nil
}

func pathBase(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[i+1:]
	}
	return rel
}

func (s *Set) grep(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Include string `json:"include"`
	}
	if err := decode(mustSchema("grep"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	root, err := s.searchRoot(ctx, call, args.Path)
	if err != nil {
		return agent.ToolResult{}, err
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return agent.ToolResult{}, argsError([]string{"invalid pattern: " + err.Error()})
	}
	keep := func(string) bool { return true }
	if args.Include != "" {
		includeRe, err := globPattern(args.Include)
		if err != nil {
			return agent.ToolResult{}, argsError([]string{"invalid include: " + err.Error()})
		}
		keep = func(rel string) bool { return includeRe.MatchString(rel) || includeRe.MatchString(pathBase(rel)) }
	}
	if fi, err := os.Stat(root); err == nil && !fi.IsDir() {
		single := filepath.Base(root)
		root = filepath.Dir(root)
		keep = func(rel string) bool { return rel == single }
	}
	files, err := walk(ctx, root, keep)
	if err != nil {
		return agent.ToolResult{}, err
	}
	var sections []string
	seen, kept := 0, 0
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		var lines []string
		for i, line := range strings.Split(string(data), "\n") {
			if !re.MatchString(line) {
				continue
			}
			seen++
			if kept < GrepMaxMatches {
				kept++
				lines = append(lines, fmt.Sprintf("Line %d: %s", i+1, clip(strings.TrimSuffix(line, "\r"), ReadMaxLineLength)))
			}
		}
		if len(lines) > 0 {
			sections = append(sections, rel+"\n"+strings.Join(lines, "\n"))
		}
	}
	text := "No matches found"
	switch {
	case seen > kept:
		text = fmt.Sprintf("Found %d of %d matches\n\n%s\n\n(The complete result could not be saved; narrow pattern, path, or include to see more.)", kept, seen, strings.Join(sections, "\n\n"))
	case seen == 1:
		text = "Found 1 match\n\n" + sections[0]
	case seen > 1:
		text = fmt.Sprintf("Found %d matches\n\n%s", seen, strings.Join(sections, "\n\n"))
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"root": root, "matches": seen})}, nil
}
