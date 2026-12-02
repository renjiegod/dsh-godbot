package workspacechanges

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const maxOutput = 8 << 20
const maxIndex = 32 << 20
const maxBlob = 2 << 20
const maxWorkspace = 128 << 20
const maxPaths = 10_000

// Git writes snapshots through a private repository and a private copy of the
// index. None of the original repository's hooks, filters, or config are used
// for these writes. The original object store is a read-only alternate.
type workspace struct {
	cwd, canonicalCwd, root, temp, git string
	env                                []string
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(raw []byte) (int, error) {
	if len(raw) > b.limit-b.Len() {
		return 0, errors.New("git output exceeded the collection limit")
	}
	return b.Buffer.Write(raw)
}

func (w workspace) run(ctx context.Context, cwd string, env []string, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, w.git, args...)
	command.Dir, command.Env, command.WaitDelay = cwd, env, time.Second
	out := limitedBuffer{limit: limit}
	command.Stdout = &out
	err := command.Run()
	return out.Bytes(), err
}

func (w workspace) local() []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "LC_ALL=C", "HOME=" + w.temp,
		"XDG_CONFIG_HOME=" + w.temp, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1",
	}
}

// The nearest canonical directory with a real .git marker is the maximum
// work tree the configured working directory can discover. In particular, a
// repository's core.worktree cannot redirect the recorder to another directory.
func repositoryRoot(cwd string) string {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			if info.IsDir() || info.Mode().IsRegular() {
				return dir
			}
			return ""
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return ""
		}
	}
}

func openWorkspace(ctx context.Context, cwd, canonicalCwd, root, git string) (_ *workspace, err error) {
	if git == "" {
		return nil, errors.New("git or working directory unavailable")
	}
	w := workspace{cwd: cwd, canonicalCwd: canonicalCwd, root: root, git: git}
	// Before creating scratch space, use only the read-only path lookup command.
	// The environment deliberately does not inherit git overrides or credentials.
	path, err := w.run(ctx, cwd, w.local(), 16<<10, "rev-parse", "--is-inside-work-tree", "--show-toplevel", "--path-format=absolute", "--git-path", "index", "--git-path", "objects", "--show-object-format")
	parts := strings.Split(strings.TrimSuffix(string(path), "\n"), "\n")
	if err != nil || len(parts) != 5 || parts[0] != "true" || parts[1] != root || !filepath.IsAbs(parts[2]) || !filepath.IsAbs(parts[3]) {
		return nil, errors.New("no suitable git working tree")
	}
	format := parts[4]
	if format != "sha1" && format != "sha256" {
		return nil, errors.New("unrecognized git object format")
	}
	if strings.ContainsRune(parts[3], os.PathListSeparator) {
		return nil, errors.New("unsupported git object directory")
	}
	w.temp, err = os.MkdirTemp("", "godbot-changes-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	safeTemp, err := filepath.EvalSymlinks(w.temp)
	if err != nil {
		return nil, err
	}
	w.temp = safeTemp
	if _, inside := within(w.root, w.temp); inside {
		return nil, errors.New("scratch directory overlaps the work tree")
	}
	dir := filepath.Join(w.temp, "repo")
	if _, err = w.run(ctx, w.temp, w.local(), 8192, "init", "--quiet", "--bare", "--template=", "--object-format="+format, dir); err != nil {
		return nil, err
	}
	if err = copyRegular(parts[2], filepath.Join(dir, "index"), maxIndex); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(dir, "info"), 0o700); err != nil {
		return nil, err
	}
	if err = copyRegular(filepath.Join(filepath.Dir(parts[3]), "info", "exclude"), filepath.Join(dir, "info", "exclude"), maxIndex); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	w.env = append(w.local(), "GIT_DIR="+dir, "GIT_WORK_TREE="+w.root, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+parts[3])
	return &w, nil
}

func copyRegular(from, to string, max int64) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > max {
		return errors.New("git index or excludes file is not a bounded regular file")
	}
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	actual, err := in.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return errors.New("git index or excludes file changed while opening")
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, max+1))
	closeErr := out.Close()
	if n > max {
		return errors.New("git index or excludes file exceeded the limit")
	}
	return errors.Join(err, closeErr)
}

func (w *workspace) close() {
	if w.temp != "" {
		_ = os.RemoveAll(w.temp)
	}
}

func within(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (w workspace) command(ctx context.Context, limit int, args ...string) ([]byte, error) {
	base := []string{"-c", "core.bare=false", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "gc.auto=0"}
	return w.run(ctx, w.root, w.env, limit, append(base, args...)...)
}

func validOID(oid string) bool {
	return (len(oid) == 40 || len(oid) == 64) && strings.Trim(oid, "0123456789abcdef") == ""
}

// Refuse work trees whose input cannot fit the recorder's time and disk bounds.
func (w workspace) bounded(ctx context.Context) error {
	raw, err := w.command(ctx, maxOutput, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(w.root)
	if err != nil {
		return err
	}
	defer root.Close()
	var count int
	var size int64
	for path := range strings.SplitSeq(string(raw), "\x00") {
		if path == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(filepath.FromSlash(path)) {
			return errors.New("git listed a path outside the work tree")
		}
		count++
		info, err := root.Lstat(filepath.FromSlash(path))
		if err == nil && info.Mode().IsRegular() {
			size += info.Size()
		}
		if count > maxPaths || size > maxWorkspace {
			return errors.New("git work tree exceeded the collection limit")
		}
	}
	return nil
}

func (w workspace) snapshot(ctx context.Context) (string, error) {
	if err := w.bounded(ctx); err != nil {
		return "", err
	}
	if _, err := w.command(ctx, 8192, "add", "--all", "--ignore-errors", "--", "."); err != nil {
		return "", err
	}
	raw, err := w.command(ctx, 1024, "write-tree")
	oid := strings.TrimSpace(string(raw))
	if err != nil || !validOID(oid) {
		return "", errors.New("could not write the private git tree")
	}
	return oid, nil
}

func (w workspace) blob(ctx context.Context, tree, path string) ([]byte, bool, error) {
	raw, err := w.command(ctx, 8192, "--literal-pathspecs", "ls-tree", "-z", "-l", tree, "--", path)
	if err != nil || len(raw) == 0 {
		return nil, false, err
	}
	line, _, ok := strings.Cut(string(raw), "\t")
	fields := strings.Fields(line)
	if !ok || len(fields) != 4 || fields[1] != "blob" || !validOID(fields[2]) {
		return nil, false, nil
	}
	var size int64
	if _, err := fmt.Sscan(fields[3], &size); err != nil || size < 0 {
		return nil, false, errors.New("invalid git snapshot blob size")
	}
	if size > maxBlob {
		return nil, true, nil
	}
	text, err := w.command(ctx, maxBlob, "cat-file", "blob", fields[2])
	if err == nil && text == nil {
		text = []byte{}
	}
	return text, false, err
}
