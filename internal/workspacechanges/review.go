package workspacechanges

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const maxFiles = 500

type file struct {
	path, oldPath, display, durable string
	added, deleted                  int
	binary                          bool
}

// Review holds private Git objects for one changed turn. The host keeps these
// only in memory and discards the objects when the owning review is evicted.
type Review struct {
	workspace     *workspace
	turn          int64
	before, after string
	files         []file
	total         int
	added         int
	deleted       int
}

// Baseline is a turn's first snapshot, rooted in its configured working tree.
type Baseline struct {
	workspace *workspace
	before    string
}

func Open(ctx context.Context, dir string, git func(context.Context) string) *Baseline {
	if !filepath.IsAbs(dir) {
		return nil
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil
	}
	root := repositoryRoot(canonical)
	if root == "" {
		return nil
	}
	w, err := openWorkspace(ctx, dir, canonical, root, git(ctx))
	if err != nil {
		return nil
	}
	before, err := w.snapshot(ctx)
	if err != nil {
		w.close()
		return nil
	}
	return &Baseline{workspace: w, before: before}
}

func (b *Baseline) Close() { b.workspace.close() }
func (r *Review) Close()   { r.workspace.close() }

// Finish transfers ownership of the workspace to the review when it has changes.
// Otherwise it closes the temporary workspace.
func (b *Baseline) Finish(ctx context.Context, turn int64) *Review {
	after, err := b.workspace.snapshot(ctx)
	if err != nil || after == b.before {
		b.Close()
		return nil
	}
	changes, err := b.workspace.command(ctx, maxOutput, "diff-tree", "--no-ext-diff", "--no-textconv", "-r", "-M", "-z", "--numstat", b.before, after)
	if err != nil {
		b.Close()
		return nil
	}
	files, err := b.workspace.parseFiles(changes)
	if err != nil || len(files) == 0 {
		b.Close()
		return nil
	}
	r := &Review{workspace: b.workspace, turn: turn, before: b.before, after: after, total: len(files)}
	for _, f := range files {
		r.added += f.added
		r.deleted += f.deleted
	}
	r.files = files[:min(maxFiles, len(files))]
	return r
}

func (w workspace) parseFiles(raw []byte) ([]file, error) {
	entries := strings.Split(string(raw), "\x00")
	files := make([]file, 0, min(maxFiles, len(entries)))
	for i := 0; i < len(entries)-1; i++ {
		fields := strings.SplitN(entries[i], "\t", 3)
		if len(fields) != 3 {
			return nil, errors.New("invalid git diff listing")
		}
		f := file{path: fields[2], binary: fields[0] == "-" && fields[1] == "-"}
		if f.path == "" {
			if i+2 >= len(entries)-1 {
				return nil, errors.New("invalid renamed git entry")
			}
			f.oldPath, f.path = entries[i+1], entries[i+2]
			i += 2
		}
		if f.oldPath == "" {
			f.oldPath = f.path
		}
		if f.path == "" || filepath.IsAbs(f.path) || !filepath.IsLocal(filepath.FromSlash(f.path)) {
			return nil, errors.New("git listed a path outside the repository")
		}
		if !f.binary {
			var err error
			f.added, err = strconv.Atoi(fields[0])
			if err != nil || f.added < 0 {
				return nil, errors.New("invalid git added count")
			}
			f.deleted, err = strconv.Atoi(fields[1])
			if err != nil || f.deleted < 0 {
				return nil, errors.New("invalid git deleted count")
			}
		}
		absolute := filepath.Join(w.root, filepath.FromSlash(f.path))
		f.durable = absolute
		if rel, ok := within(w.canonicalCwd, absolute); ok {
			f.display = filepath.ToSlash(rel)
			f.durable = f.display
		} else {
			f.display = f.path
		}
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].display < files[j].display })
	return files, nil
}

func fileRows(files []file, forGroup bool) []any {
	rows := make([]any, 0, len(files))
	for _, f := range files {
		item := map[string]any{"path": f.durable, "display": f.display, "added": f.added, "deleted": f.deleted}
		if forGroup {
			item["path"] = f.display
			delete(item, "display")
		}
		if f.binary {
			item["binary"] = true
		}
		rows = append(rows, item)
	}
	return rows
}

func (r *Review) Summary() map[string]any {
	return map[string]any{"turn": r.turn, "cwd": r.workspace.cwd, "total": r.total, "added": r.added, "deleted": r.deleted,
		"files": fileRows(r.files, false), "snapshot": map[string]string{"before": r.before, "after": r.after}}
}

func (r *Review) GroupLine(id string, seq, turn int64) map[string]any {
	if r.turn != turn {
		return nil
	}
	return map[string]any{"sessionId": id, "seq": seq, "turn": turn, "files": fileRows(r.files[:min(len(r.files), 8)], true),
		"total": r.total, "added": r.added, "deleted": r.deleted}
}

func (r *Review) Diff(ctx context.Context, index int) (map[string]any, bool) {
	if index < 0 || index >= len(r.files) {
		return nil, false
	}
	f := r.files[index]
	result := map[string]any{"path": f.durable, "display": f.display}
	if f.binary {
		result["kind"] = "binary"
		return result, true
	}
	before, beforeBig, err := r.workspace.blob(ctx, r.before, f.oldPath)
	if err != nil {
		return nil, false
	}
	after, afterBig, err := r.workspace.blob(ctx, r.after, f.path)
	if err != nil {
		return nil, false
	}
	if beforeBig || afterBig {
		result["kind"] = "oversized"
		return result, true
	}
	hunks, err := r.workspace.compare(ctx, before, after)
	if err != nil {
		return nil, false
	}
	result["kind"], result["before"], result["after"], result["hunks"], result["coarse"] = "text", before != nil, after != nil, hunks, false
	return result, true
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type hunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}

func (w workspace) compare(ctx context.Context, before, after []byte) ([]hunk, error) {
	out := []hunk{}
	if bytes.Equal(before, after) {
		return out, nil
	}
	dir, err := os.MkdirTemp(w.temp, "compare-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for path, body := range map[string][]byte{"before": before, "after": after} {
		if len(body) > 0 && body[len(body)-1] != '\n' {
			body = append(append([]byte(nil), body...), '\n')
		}
		if err := os.WriteFile(filepath.Join(dir, path), body, 0o600); err != nil {
			return nil, err
		}
	}
	raw, err := w.run(ctx, dir, w.local(), maxOutput, "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color", "--no-indent-heuristic", "--diff-algorithm=myers", "--text", "--unified=3", "--", "before", "after")
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return nil, err
		}
	}
	var current *hunk
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if fields := hunkHeader.FindStringSubmatch(line); fields != nil {
			value := func(index, fallback int) int {
				if number, err := strconv.Atoi(fields[index]); err == nil {
					return number
				}
				return fallback
			}
			oldStart, oldLines, newStart, newLines := value(1, 1), value(2, 1), value(3, 1), value(4, 1)
			if oldLines == 0 {
				oldStart++
			}
			if newLines == 0 {
				newStart++
			}
			out = append(out, hunk{oldStart, oldLines, newStart, newLines, []string{}})
			current = &out[len(out)-1]
		} else if current != nil && len(line) > 0 && strings.ContainsRune(" +-", rune(line[0])) {
			current.Lines = append(current.Lines, line)
		}
	}
	return out, nil
}
