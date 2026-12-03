package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewerOrdersSemver(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.0.1", "1.0.0", true}, {"1.0.0", "1.0.0", false}, {"1.0.0", "1.0.0-rc.9", true},
		{"1.0.0-rc.10", "1.0.0-rc.9", true}, {"1.0.0-rc.1", "1.0.0-beta.2", true}, {"0.9.9", "1.0.0", false},
		{"v1.2.0", "1.1.9", true}, {"1.0.0-rc.1.1", "1.0.0-rc.1", true}, {"bad", "1.0.0", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// feed serves a GitHub-shaped release list whose archives hold a script that
// answers `--version` as a Godbot of that version would.
type feed struct {
	t        *testing.T
	key      ed25519.PrivateKey
	releases []map[string]any
	files    map[string][]byte
	srv      *httptest.Server
}

func newFeed(t *testing.T) *feed {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	f := &feed{t: t, key: key, files: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+Repo+"/releases" {
			json.NewEncoder(w).Encode(f.releases)
			return
		}
		data, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func script(version string) []byte {
	return []byte("#!/bin/sh\necho \"godbot " + version + "\"\n")
}

func tarball(t *testing.T, entries map[string][]byte, link bool) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range entries {
		if link && name == "godbot" {
			tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: "/bin/sh"})
			continue
		}
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg})
		tw.Write(data)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

type releaseOpts struct {
	draft, prerelease, jsOnly, badSig, badHash, link, noSums bool
	reports                                                  string
	digest                                                   string
}

func (f *feed) add(version string, o releaseOpts) {
	tag := "v" + version
	base := "/dl/" + tag + "/"
	assets := []map[string]any{}
	put := func(name string, data []byte, extra map[string]any) {
		f.files[base+name] = data
		a := map[string]any{"name": name, "browser_download_url": f.srv.URL + base + name, "size": len(data)}
		for k, v := range extra {
			a[k] = v
		}
		assets = append(assets, a)
	}
	if o.jsOnly {
		put("dsh-godbot-"+version+".tgz", []byte("js"), nil)
	} else {
		reports := version
		if o.reports != "" {
			reports = o.reports
		}
		archive := tarball(f.t, map[string][]byte{"godbot": script(reports), "LICENSE": []byte("MIT")}, o.link)
		name := ArchiveName(version, "testos", "testarch")
		sum := sha256.Sum256(archive)
		listed := hex.EncodeToString(sum[:])
		if o.badHash {
			archive = append(archive, 0)
		}
		extra := map[string]any{}
		if o.digest != "" {
			extra["digest"] = o.digest
		}
		put(name, archive, extra)
		sums := []byte(listed + "  " + name + "\n" + strings.Repeat("0", 64) + "  other.tar.gz\n")
		if o.noSums {
			sums = []byte(strings.Repeat("0", 64) + "  other.tar.gz\n")
		}
		signer := f.key
		if o.badSig {
			_, signer, _ = ed25519.GenerateKey(rand.Reader)
		}
		put(sumsName, sums, nil)
		put(sigName, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(signer, sums))+"\n"), nil)
	}
	f.releases = append(f.releases, map[string]any{"tag_name": tag, "draft": o.draft, "prerelease": o.prerelease, "assets": assets})
}

func (f *feed) config(t *testing.T, current string) Config {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "godbot")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, script(current), 0o755)
	cfg, err := Config{API: f.srv.URL, Home: filepath.Join(dir, "home"), Bin: bin, GOOS: "testos", GOARCH: "testarch",
		Keys: []ed25519.PublicKey{f.key.Public().(ed25519.PublicKey)}}.Defaults(current)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func reportedVersion(t *testing.T, bin string) string {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestReleasesFollowTheChannel(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.1", releaseOpts{})
	f.add("1.1.0", releaseOpts{draft: true})
	f.add("1.2.0-rc.1", releaseOpts{prerelease: true})
	f.add("1.3.0", releaseOpts{jsOnly: true})
	f.add("1.0.2", releaseOpts{})
	stable := f.config(t, "1.0.0")
	list, err := stable.Releases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(versionsOf(list)); got != "[1.0.2 1.0.1]" {
		t.Fatalf("a stable host should see stable Go releases only, newest first: %s", got)
	}
	pre := stable
	pre.Prerelease = true
	list, _ = pre.Releases(context.Background())
	if got := fmt.Sprint(versionsOf(list)); got != "[1.2.0-rc.1 1.0.2 1.0.1]" {
		t.Fatalf("a prerelease host also sees prereleases: %s", got)
	}
}

func versionsOf(list []Candidate) []string {
	out := []string{}
	for _, c := range list {
		out = append(out, c.Version)
	}
	return out
}

type releaseFeedTransport func(*http.Request) (*http.Response, error)

func (fn releaseFeedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestManualCheckReportsProgressAfterUpgrade(t *testing.T) {
	requested := make(chan struct{}, 1)
	respond := make(chan struct{})
	transport := releaseFeedTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case requested <- struct{}{}:
		default:
		}
		select {
		case <-respond:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	key, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{API: DefaultAPI, Home: t.TempDir(), Current: "1.0.1",
		Keys: []ed25519.PublicKey{key}, Client: &http.Client{Transport: transport}}
	if err := cfg.writeState(State{Current: cfg.Current, Previous: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	controller := NewController(t.Context(), cfg, true, false, "off", 0, nil, nil)
	defer controller.Close()
	if view := controller.Check(false); view["phase"] != "updated" || view["checking"] != false || view["checkedAt"] != int64(0) {
		t.Fatalf("expected an upgraded host waiting for a manual check: %v", view)
	}
	if view := controller.Check(true); view["checking"] != true || view["checkedAt"] != int64(0) {
		t.Fatalf("manual check should report pending before the feed responds: %v", view)
	}
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("manual check did not reach the feed")
	}
	if view := controller.Check(false); view["checking"] != true {
		t.Fatalf("passive status should report the running check: %v", view)
	}
	close(respond)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		view := controller.Check(false)
		if view["checking"] == false {
			if view["checkedAt"] == int64(0) || view["checkFailed"] != false || view["available"] != false || view["phase"] != "updated" {
				t.Fatalf("expected a completed check with no update available: %v", view)
			}
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("manual check did not finish: %v", view)
		case <-poll.C:
		}
	}
}

func TestApplyAndRollback(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.1", releaseOpts{})
	cfg := f.config(t, "1.0.0")
	cand, err := cfg.Find(context.Background(), "")
	if err != nil || cand == nil {
		t.Fatalf("find: %v %v", cand, err)
	}
	if _, err := cfg.Fetch(context.Background(), *cand); err != nil {
		t.Fatal(err)
	}
	state, err := cfg.Activate(context.Background(), "1.0.1")
	if err != nil || state.Current != "1.0.1" || state.Previous != "1.0.0" {
		t.Fatalf("activate: %+v %v", state, err)
	}
	if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.1" {
		t.Fatalf("the fixed path should run the new version: %s", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.Home, "versions", "1.0.0", "godbot")); err != nil {
		t.Fatal("the replaced version must be kept for rollback")
	}
	state, err = cfg.Rollback(context.Background())
	if err != nil || state.Current != "1.0.0" || state.Previous != "1.0.1" {
		t.Fatalf("rollback: %+v %v", state, err)
	}
	if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.0" {
		t.Fatalf("rollback should restore the old binary: %s", got)
	}
}

func TestRefusedReleasesLeaveTheBinary(t *testing.T) {
	for name, o := range map[string]releaseOpts{
		"another key signed":         {badSig: true},
		"archive bytes changed":      {badHash: true},
		"archive not in the list":    {noSums: true},
		"binary reports a different": {reports: "9.9.9"},
		"symlink instead of a file":  {link: true},
		"GitHub digest disagrees":    {digest: "sha256:" + strings.Repeat("a", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.add("1.0.1", o)
			cfg := f.config(t, "1.0.0")
			cand, err := cfg.Find(context.Background(), "")
			if err != nil || cand == nil {
				t.Fatalf("find: %v", err)
			}
			if _, err := cfg.Fetch(context.Background(), *cand); !errors.Is(err, ErrRefused) {
				t.Fatalf("expected a refusal, got %v", err)
			}
			if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.0" {
				t.Fatalf("a refused release must not touch the binary: %s", got)
			}
			if _, err := cfg.Activate(context.Background(), "1.0.1"); err == nil {
				t.Fatal("a refused version must not activate")
			}
		})
	}
}

func TestNoTrustedKeyRefuses(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.1", releaseOpts{})
	cfg := f.config(t, "1.0.0")
	cfg.Keys = []ed25519.PublicKey{}
	cand, _ := cfg.Find(context.Background(), "")
	if _, err := cfg.Fetch(context.Background(), *cand); !errors.Is(err, ErrRefused) {
		t.Fatalf("a build without publisher keys must refuse: %v", err)
	}
}

func TestRollbackWithoutAnEarlierVersion(t *testing.T) {
	f := newFeed(t)
	cfg := f.config(t, "1.0.0")
	if _, err := cfg.Rollback(context.Background()); !errors.Is(err, ErrRefused) {
		t.Fatalf("expected a refusal: %v", err)
	}
}

func TestParseKeys(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	keys, err := ParseKeys(" " + base64.StdEncoding.EncodeToString(pub) + ", ")
	if err != nil || len(keys) != 1 {
		t.Fatalf("%v %v", keys, err)
	}
	if _, err := ParseKeys("short"); err == nil {
		t.Fatal("a malformed key must fail")
	}
}

func TestInterruptedActivationUsesTheFixedBinaryDigest(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Home: dir, Current: "1.0.0", Bin: filepath.Join(dir, "godbot")}
	old, next := script("1.0.0"), script("1.0.1")
	if err := writeExecutable(cfg.Bin, old); err != nil {
		t.Fatal(err)
	}
	pending := State{Current: "1.0.0", Bin: cfg.Bin, Pending: "1.0.1", Digest: executableDigest(next)}
	if err := cfg.writeState(pending); err != nil {
		t.Fatal(err)
	}
	if state := cfg.ReadState(); state.Current != "1.0.0" || state.Previous != "" {
		t.Fatalf("before the rename: %+v", state)
	}
	if err := writeExecutable(cfg.Bin, next); err != nil {
		t.Fatal(err)
	}
	if state := cfg.ReadState(); state.Current != "1.0.1" || state.Previous != "1.0.0" {
		t.Fatalf("after the rename: %+v", state)
	}
}

func TestVerifiedExecutableCannotChangeBetweenStagingAndActivation(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Home: dir, Current: "1.0.0", Bin: filepath.Join(dir, "godbot")}
	old, next := script("1.0.0"), script("1.0.1")
	if err := writeExecutable(cfg.Bin, old); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "staged-godbot")
	if err := writeExecutable(path, append(next, '\n')); err != nil {
		t.Fatal(err)
	}
	_, err := cfg.activateStaged(stagedRelease{version: "1.0.1", path: path, digest: sha256.Sum256(next)}, true)
	if !errors.Is(err, ErrRefused) {
		t.Fatal("a changed staged executable was accepted")
	}
	if got, err := os.ReadFile(cfg.Bin); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("the fixed executable changed after refusal: %v", err)
	}
}
