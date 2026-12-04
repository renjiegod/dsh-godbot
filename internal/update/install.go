package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const legacyRepo = "renjiegod/godbot-host-releases"

// ErrInstallExists means an install already owns the target path.
var ErrInstallExists = errors.New("the target already contains a Godbot installation")

// Install fetches and verifies a stable release before publishing its executable
// at the configured path. An existing executable is never replaced.
func (c Config) Install(ctx context.Context, want string) (string, error) {
	if _, err := os.Lstat(c.Bin); err == nil {
		return "", fmt.Errorf("%w: %s", ErrInstallExists, c.Bin)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if len(c.Keys) == 0 {
		return "", fmt.Errorf("%w: this installer trusts no publisher key", ErrRefused)
	}
	var cand *Candidate
	var err error
	if want == "" {
		c.Prerelease = false
		cand, err = c.Find(ctx, "")
	} else {
		cand, err = c.installVersion(ctx, want)
	}
	if err != nil {
		return "", err
	}
	if cand == nil {
		return "", fmt.Errorf("no stable signed Godbot release found for %s/%s", c.GOOS, c.GOARCH)
	}
	binary, err := c.fetchBinary(ctx, *cand)
	if err != nil {
		return "", fmt.Errorf("verify Godbot %s: %w", cand.Version, err)
	}
	dir := filepath.Dir(c.Bin)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(dir, ".godbot-install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, "godbot")
	if err := writeExecutable(path, binary); err != nil {
		return "", err
	}
	if err := checkVersion(ctx, path, cand.Version); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Publish the checked inode without replacing an existing path. Both files
	// are on the same filesystem, and readers never see a partially written CLI.
	if err := os.Link(path, c.Bin); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%w: %s", ErrInstallExists, c.Bin)
		}
		return "", fmt.Errorf("install %s: %w", c.Bin, err)
	}
	return cand.Version, nil
}

func (c Config) installVersion(ctx context.Context, want string) (*Candidate, error) {
	version := CleanVersion(want)
	if version == "" {
		return nil, fmt.Errorf("GODBOT_VERSION must name a release version, got %q", want)
	}
	tag := "v" + version
	path := "/releases/tags/" + tag
	body, err := c.get(ctx, c.API+"/repos/"+Repo+path, maxSmallAsset*8)
	var status *httpStatusError
	if errors.As(err, &status) && status.code == http.StatusNotFound {
		body, err = c.get(ctx, c.API+"/repos/"+legacyRepo+path, maxSmallAsset*8)
	}
	if err != nil {
		return nil, err
	}
	var r release
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("read release %s: %w", tag, err)
	}
	if r.Tag != tag {
		return nil, fmt.Errorf("release feed returned %q for %s", r.Tag, tag)
	}
	// A prerelease is available only when requested by its exact tag.
	c.Prerelease = strings.Contains(version, "-")
	cand, ok := c.releaseCandidate(r)
	if !ok {
		return nil, fmt.Errorf("release %s has no signed Godbot archive for %s/%s", tag, c.GOOS, c.GOARCH)
	}
	return &cand, nil
}
