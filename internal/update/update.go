// Package update installs a newer Godbot release in place of the running binary.
//
// A release is installed only when its SHA256SUMS file carries a valid ed25519
// signature from a key built into this binary and the platform archive matches the
// SHA-256 that file states. Each version is unpacked into GODBOT_HOME/versions/<v>/
// first; activation then copies it over the fixed executable path with one rename,
// so the path (and the macOS permissions recorded for it) stays the same. The version
// it replaced is kept for rollback.
package update

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is the repository whose GitHub Releases the updater reads.
const Repo = "renjiegod/godbot"

// DefaultAPI is the GitHub API; GODBOT_UPDATE_API points the updater elsewhere.
const DefaultAPI = "https://api.github.com"

// publisherKeys holds the trusted ed25519 public keys, standard base64, separated by
// commas. Release builds set it with -ldflags "-X .../internal/update.publisherKeys=...".
var publisherKeys string

const (
	sumsName      = "SHA256SUMS"
	sigName       = "SHA256SUMS.sig"
	maxArchive    = 512 << 20
	maxBinary     = 256 << 20
	maxSmallAsset = 1 << 20
)

// ErrRefused marks a release the updater will not install: no trusted key, a bad
// signature, or bytes that do not match what the signed list states.
var ErrRefused = errors.New("release refused")

// Config describes one installation.
type Config struct {
	API     string // GitHub API base URL
	Home    string // GODBOT_HOME
	Bin     string // the fixed executable path that activation replaces
	Current string // the version this binary reports
	// Prerelease admits prerelease versions, as a host running one does.
	Prerelease bool
	GOOS       string
	GOARCH     string
	Keys       []ed25519.PublicKey
	Client     *http.Client
}

// Defaults fills unset fields from the environment and this build.
func (c Config) Defaults(version string) (Config, error) {
	if c.API == "" {
		c.API = APIFromEnv()
	}
	if c.Current == "" {
		c.Current = version
	}
	if c.GOOS == "" {
		c.GOOS = runtime.GOOS
	}
	if c.GOARCH == "" {
		c.GOARCH = runtime.GOARCH
	}
	if c.Keys == nil {
		keys, err := ParseKeys(publisherKeys)
		if err != nil {
			return c, err
		}
		c.Keys = keys
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 10 * time.Minute}
	}
	if c.Bin == "" {
		bin, err := os.Executable()
		if err != nil {
			return c, err
		}
		if bin, err = filepath.EvalSymlinks(bin); err != nil {
			return c, err
		}
		c.Bin = bin
	}
	if c.Home == "" {
		c.Home = os.Getenv("GODBOT_HOME")
		if c.Home == "" {
			root, err := os.UserHomeDir()
			if err != nil {
				return c, err
			}
			c.Home = filepath.Join(root, ".godbot")
		}
	}
	return c, nil
}

// APIFromEnv is GODBOT_UPDATE_API when it is an http(s) URL, else the GitHub API.
func APIFromEnv() string {
	value := strings.TrimSpace(os.Getenv("GODBOT_UPDATE_API"))
	if regexp.MustCompile(`^https?://\S+$`).MatchString(value) {
		return strings.TrimRight(value, "/")
	}
	return DefaultAPI
}

// ParseKeys reads comma-separated base64 ed25519 public keys.
func ParseKeys(list string) ([]ed25519.PublicKey, error) {
	keys := []ed25519.PublicKey{}
	for _, field := range strings.Split(list, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(field)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid publisher key %q", field)
		}
		keys = append(keys, ed25519.PublicKey(raw))
	}
	return keys, nil
}

// ArchiveName is the release asset that holds one platform's build.
func ArchiveName(version, goos, goarch string) string {
	return "godbot-" + version + "-" + goos + "-" + goarch + ".tar.gz"
}

var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$`)

// CleanVersion strips a leading "v" and answers "" for anything that is not semver.
func CleanVersion(tag string) string {
	if !versionPattern.MatchString(tag) {
		return ""
	}
	return strings.TrimPrefix(tag, "v")
}

// Newer reports whether a is a later version than b, prereleases before their release.
func Newer(a, b string) bool {
	pa, pb := versionPattern.FindStringSubmatch(a), versionPattern.FindStringSubmatch(b)
	if pa == nil {
		return false
	}
	if pb == nil {
		return true
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x > y
		}
	}
	if pa[4] == pb[4] {
		return false
	}
	if pa[4] == "" {
		return true
	}
	if pb[4] == "" {
		return false
	}
	return comparePre(pa[4], pb[4]) > 0
}

// comparePre orders prerelease identifiers as semver does: numeric parts numerically.
func comparePre(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, xerr := strconv.Atoi(as[i])
		y, yerr := strconv.Atoi(bs[i])
		switch {
		case xerr == nil && yerr == nil && x != y:
			if x > y {
				return 1
			}
			return -1
		case xerr == nil && yerr != nil:
			return -1
		case xerr != nil && yerr == nil:
			return 1
		case as[i] != bs[i]:
			return strings.Compare(as[i], bs[i])
		}
	}
	return len(as) - len(bs)
}

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type release struct {
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []asset `json:"assets"`
}

// Candidate is a published release with this platform's archive and a signed list.
type Candidate struct {
	Version string
	Tag     string
	archive asset
	sums    asset
	sig     asset
}

func (c Candidate) Archive() string { return c.archive.Name }

// Releases lists the published Godbot releases this platform can install, newest first.
func (c Config) Releases(ctx context.Context) ([]Candidate, error) {
	body, err := c.get(ctx, c.API+"/repos/"+Repo+"/releases?per_page=30", maxSmallAsset*8)
	if err != nil {
		return nil, err
	}
	var list []release
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("the release feed is not a list of releases: %w", err)
	}
	out := []Candidate{}
	for _, r := range list {
		version := CleanVersion(r.Tag)
		if r.Draft || version == "" || ((r.Prerelease || strings.Contains(version, "-")) && !c.Prerelease) {
			continue
		}
		cand := Candidate{Version: version, Tag: r.Tag}
		for _, a := range r.Assets {
			switch a.Name {
			case ArchiveName(version, c.GOOS, c.GOARCH):
				cand.archive = a
			case sumsName:
				cand.sums = a
			case sigName:
				cand.sig = a
			}
		}
		// A JS release (dsh-godbot-<v>.tgz) has no platform archive and is never offered.
		if cand.archive.URL == "" || cand.sums.URL == "" || cand.sig.URL == "" {
			continue
		}
		out = append(out, cand)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && Newer(out[j].Version, out[j-1].Version); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// Find answers the named version, or the newest when version is "".
func (c Config) Find(ctx context.Context, version string) (*Candidate, error) {
	list, err := c.Releases(ctx)
	if err != nil {
		return nil, err
	}
	for _, cand := range list {
		if version == "" || cand.Version == CleanVersion(version) {
			return &cand, nil
		}
	}
	return nil, nil
}

// VerifySums checks the signature over a SHA256SUMS file and answers the digest it
// states for name.
func VerifySums(keys []ed25519.PublicKey, sums, sig []byte, name string) (string, error) {
	if len(keys) == 0 {
		return "", fmt.Errorf("%w: this build trusts no publisher key", ErrRefused)
	}
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || len(signature) != ed25519.SignatureSize {
		return "", fmt.Errorf("%w: %s is not an ed25519 signature", ErrRefused, sigName)
	}
	trusted := false
	for _, key := range keys {
		if ed25519.Verify(key, sums, signature) {
			trusted = true
			break
		}
	}
	if !trusted {
		return "", fmt.Errorf("%w: no trusted key signed %s", ErrRefused, sumsName)
	}
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(fields[0]) {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("%w: %s lists no SHA-256 for %s", ErrRefused, sumsName, name)
}

// Fetch downloads, verifies and unpacks a release into versions/<v>/godbot.
func (c Config) Fetch(ctx context.Context, cand Candidate) (string, error) {
	sums, err := c.get(ctx, cand.sums.URL, maxSmallAsset)
	if err != nil {
		return "", err
	}
	sig, err := c.get(ctx, cand.sig.URL, maxSmallAsset)
	if err != nil {
		return "", err
	}
	want, err := VerifySums(c.Keys, sums, sig, cand.archive.Name)
	if err != nil {
		return "", err
	}
	if d := strings.TrimPrefix(strings.ToLower(cand.archive.Digest), "sha256:"); d != "" && d != want {
		return "", fmt.Errorf("%w: GitHub's digest for %s differs from the signed list", ErrRefused, cand.archive.Name)
	}
	archive, err := c.get(ctx, cand.archive.URL, maxArchive)
	if err != nil {
		return "", err
	}
	if cand.archive.Size > 0 && int64(len(archive)) != cand.archive.Size {
		return "", fmt.Errorf("%w: %s has %d bytes, the release states %d", ErrRefused, cand.archive.Name, len(archive), cand.archive.Size)
	}
	if got := sha256.Sum256(archive); hex.EncodeToString(got[:]) != want {
		return "", fmt.Errorf("%w: %s does not match its signed SHA-256", ErrRefused, cand.archive.Name)
	}
	binary, err := binaryFrom(archive)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(c.versions(), cand.Version)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "godbot")
	if err := writeExecutable(path, binary); err != nil {
		return "", err
	}
	if err := checkVersion(ctx, path, cand.Version); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// binaryFrom takes the single regular file "godbot" from a release archive.
func binaryFrom(archive []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("%w: the archive is not gzip", ErrRefused)
	}
	tr := tar.NewReader(gz)
	for {
		head, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: the archive holds no godbot executable", ErrRefused)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: unreadable archive: %v", ErrRefused, err)
		}
		if strings.TrimPrefix(head.Name, "./") != "godbot" {
			continue
		}
		if head.Typeflag != tar.TypeReg || head.Size <= 0 || head.Size > maxBinary {
			return nil, fmt.Errorf("%w: godbot in the archive is not a regular executable", ErrRefused)
		}
		return io.ReadAll(io.LimitReader(tr, maxBinary))
	}
}

func checkVersion(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return fmt.Errorf("%w: the downloaded godbot does not run: %v", ErrRefused, err)
	}
	if got := strings.TrimSpace(string(out)); got != "godbot "+version {
		return fmt.Errorf("%w: the downloaded godbot reports %q, the release is %s", ErrRefused, got, version)
	}
	return nil
}

// State records which installed versions activation moved between.
type State struct {
	Current  string `json:"current"`
	Previous string `json:"previous,omitempty"`
	Bin      string `json:"bin"`
}

func (c Config) versions() string { return filepath.Join(c.Home, "versions") }

// ReadState answers the recorded state, or one built from the running binary.
func (c Config) ReadState() State {
	var s State
	if data, err := os.ReadFile(filepath.Join(c.versions(), "state.json")); err == nil && json.Unmarshal(data, &s) == nil && s.Current != "" {
		return s
	}
	return State{Current: c.Current, Bin: c.Bin}
}

// Activate puts versions/<version>/godbot at the fixed path. The binary it replaces is
// kept as versions/<its version>/godbot for rollback.
func (c Config) Activate(ctx context.Context, version string) (State, error) {
	state := c.ReadState()
	src := filepath.Join(c.versions(), version, "godbot")
	if err := checkVersion(ctx, src, version); err != nil {
		return state, err
	}
	if state.Current != "" && state.Current != version {
		keep := filepath.Join(c.versions(), state.Current, "godbot")
		if _, err := os.Stat(keep); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
				return state, err
			}
			data, err := os.ReadFile(c.Bin)
			if err != nil {
				return state, err
			}
			if err := writeExecutable(keep, data); err != nil {
				return state, err
			}
		}
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return state, err
	}
	if err := writeExecutable(c.Bin, data); err != nil {
		return state, err
	}
	next := State{Current: version, Bin: c.Bin}
	if state.Current != version {
		next.Previous = state.Current
	} else {
		next.Previous = state.Previous
	}
	return next, c.writeState(next)
}

// Rollback activates the version the last activation replaced.
func (c Config) Rollback(ctx context.Context) (State, error) {
	state := c.ReadState()
	if state.Previous == "" {
		return state, fmt.Errorf("%w: no earlier version is kept", ErrRefused)
	}
	return c.Activate(ctx, state.Previous)
}

func (c Config) writeState(s State) error {
	if err := os.MkdirAll(c.versions(), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(s, "", "  ")
	tmp := filepath.Join(c.versions(), fmt.Sprintf(".state-%d.json", os.Getpid()))
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.versions(), "state.json"))
}

// writeExecutable replaces path with one rename, so a reader sees the old or the new file.
func writeExecutable(path string, data []byte) error {
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.new-%d", filepath.Base(path), os.Getpid()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (c Config) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")
	req.Header.Set("User-Agent", "godbot-updater")
	res, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: more than %d bytes", url, limit)
	}
	return data, nil
}
