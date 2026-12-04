package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallSelectsTheNewestStableGoRelease(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.2", releaseOpts{})
	f.add("1.0.3", releaseOpts{draft: true})
	f.add("1.0.4-rc.1", releaseOpts{prerelease: true})
	f.add("1.0.5", releaseOpts{jsOnly: true})
	f.add("1.0.1", releaseOpts{})
	cfg := f.config(t, "")
	cfg.Bin = filepath.Join(t.TempDir(), "bin", "godbot")
	got, err := cfg.Install(t.Context(), "")
	if err != nil || got != "1.0.2" {
		t.Fatalf("Install = %q, %v", got, err)
	}
	if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.2" {
		t.Fatalf("installed CLI reports %q", got)
	}
}

func TestInstallRefusesDamagedPackages(t *testing.T) {
	for name, options := range map[string]releaseOpts{
		"publisher signature": {badSig: true},
		"archive digest":      {badHash: true},
		"reported version":    {reports: "0.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFeed(t)
			f.add("1.0.2", options)
			cfg := f.config(t, "")
			cfg.Bin = filepath.Join(t.TempDir(), "bin", "godbot")
			if _, err := cfg.Install(t.Context(), ""); !errors.Is(err, ErrRefused) {
				t.Fatalf("Install returned %v, want release refusal", err)
			}
			if _, err := os.Lstat(cfg.Bin); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("release refusal left the install target: %v", err)
			}
		})
	}
}

func TestInstallHonorsLegacyVersionPin(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.1", releaseOpts{})
	f.add("1.1.0", releaseOpts{})
	data, err := json.Marshal(f.releases[0])
	if err != nil {
		t.Fatal(err)
	}
	f.files["/repos/"+legacyRepo+"/releases/tags/v1.0.1"] = data
	cfg := f.config(t, "")
	cfg.Bin = filepath.Join(t.TempDir(), "bin", "godbot")
	got, err := cfg.Install(t.Context(), "1.0.1")
	if err != nil || got != "1.0.1" {
		t.Fatalf("legacy Install = %q, %v", got, err)
	}
	if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.1" {
		t.Fatalf("installed CLI reports %q", got)
	}
}

func TestInstallLeavesAnExistingPathUntouched(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "godbot")
	target := filepath.Join(dir, "absent")
	if err := os.Symlink(target, bin); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Bin: bin}
	if _, err := cfg.Install(t.Context(), ""); !errors.Is(err, ErrInstallExists) {
		t.Fatalf("Install returned %v, want existing path refusal", err)
	}
	if got, err := os.Readlink(bin); err != nil || got != target {
		t.Fatalf("target symlink changed: %q, %v", got, err)
	}
}

func TestConcurrentInstallPublishesOnlyOnce(t *testing.T) {
	f := newFeed(t)
	f.add("1.0.2", releaseOpts{})
	cfg := f.config(t, "")
	cfg.Bin = filepath.Join(t.TempDir(), "bin", "godbot")
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := cfg.Install(t.Context(), "")
			results <- err
		}()
	}
	var successes, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrInstallExists):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent Install calls: %d successful, %d conflicts", successes, conflicts)
	}
	if got := reportedVersion(t, cfg.Bin); got != "godbot 1.0.2" {
		t.Fatalf("installed CLI reports %q", got)
	}
}
