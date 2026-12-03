package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

const maxArtifactUpload = 48 << 10
const maxArtifactHash = 64 << 20

type artifact struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Data   string `json:"data"`
}

func validArtifactName(name string) bool {
	return name != "." && len(name) <= 180 && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:") && strings.IndexFunc(name, unicode.IsControl) < 0
}

// Report a SHA from the opened file and inline only the small artifacts named
// by this machine's operator. os.Root rejects symlink escapes during open.
func artifactEvidence(ctx context.Context, dir string, names []string) ([]string, []artifact, error) {
	if len(names) == 0 {
		return nil, nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	var manifest []string
	var inline []artifact
	remaining := int64(maxArtifactUpload)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		item, err := readArtifact(root, name, remaining)
		if err != nil {
			return nil, nil, fmt.Errorf("artifact %q: %w", name, err)
		}
		manifest = append(manifest, fmt.Sprintf("%s (%d bytes, SHA-256 %s)", name, item.Size, item.SHA256))
		if item.Size <= remaining {
			inline = append(inline, item)
			remaining -= item.Size
		}
	}
	return manifest, inline, nil
}

func readArtifact(root *os.Root, name string, remaining int64) (artifact, error) {
	var item artifact
	if !validArtifactName(name) {
		return item, errors.New("invalid relative artifact path")
	}
	path := filepath.FromSlash(name)
	info, err := root.Stat(path)
	if err != nil {
		return item, err
	}
	if !info.Mode().IsRegular() {
		return item, errors.New("expected a regular file")
	}
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return item, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return item, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArtifactHash {
		return item, errors.New("expected a regular file up to 64 MiB")
	}
	item.Name, item.Size = name, info.Size()
	h := sha256.New()
	var n int64
	if item.Size <= remaining {
		data, err := io.ReadAll(io.LimitReader(f, item.Size+1))
		if err != nil {
			return item, err
		}
		n = int64(len(data))
		h.Write(data)
		item.Data = base64.StdEncoding.EncodeToString(data)
	} else {
		n, err = io.Copy(h, io.LimitReader(f, item.Size+1))
		if err != nil {
			return item, err
		}
	}
	after, err := f.Stat()
	if err != nil {
		return item, err
	}
	if n != item.Size || after.Size() != item.Size || !after.ModTime().Equal(info.ModTime()) {
		return item, errors.New("file changed while reading")
	}
	item.SHA256 = hex.EncodeToString(h.Sum(nil))
	return item, nil
}

// The starting HEAD only describes committed content. Include the observed
// tracked/untracked status; hashes of explicitly declared outputs are separate.
func gitSource(ctx context.Context, dir string) (string, error) {
	git := func(args ...string) (string, error) {
		args = append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", dir}, args...)
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = localEnvironment()
		var out outputBuffer
		cmd.Stdout = &out
		err := cmd.Run()
		return strings.TrimSpace(out.buf.String()), err
	}
	head, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	raw, err := hex.DecodeString(head)
	if err != nil || len(raw) != 20 && len(raw) != 32 {
		return "", errors.New("invalid Git HEAD")
	}
	status, err := git("status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return "", err
	}
	state := "clean tracked and untracked status"
	if status != "" {
		state = "dirty checkout; local changes are outside the commit"
	}
	return fmt.Sprintf("Starting Git HEAD %s (%s).", head, state), nil
}
