package computer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopProbeRequiresPinnedArchive(t *testing.T) {
	file := filepath.Join(t.TempDir(), "desktop.tar.gz")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(desktopArchiveBytes); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readDesktopArchive(file); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("same-size untrusted archive was not refused: %v", err)
	}
}

func TestDesktopProbeStagesOnlyAppFiles(t *testing.T) {
	build := func(t *testing.T, name string, kind byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		zip := gzip.NewWriter(&buf)
		archive := tar.NewWriter(zip)
		if err := archive.WriteHeader(&tar.Header{Name: desktopArchiveRoot + "godbot-desktop-rtc", Mode: 0755, Size: 3}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte("rtc")); err != nil {
			t.Fatal(err)
		}
		header := tar.Header{Name: desktopArchiveRoot + desktopAppName + "/" + name, Mode: 0755, Typeflag: kind}
		if kind == tar.TypeSymlink {
			header.Linkname = "/tmp"
		} else {
			header.Size = 5
		}
		if err := archive.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := archive.Write([]byte("probe")); err != nil {
				t.Fatal(err)
			}
		}
		if err := archive.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zip.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	stage := t.TempDir()
	const screen = "Contents/MacOS/godbot-screen"
	app, err := stageDesktopApp(build(t, screen, tar.TypeReg), stage)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(app, screen)); err != nil || string(data) != "probe" {
		t.Fatalf("app was not staged as expected: %q, %v", data, err)
	}
	got, err := os.ReadDir(stage)
	if err != nil || len(got) != 1 || got[0].Name() != desktopAppName {
		t.Fatalf("unexpected staged files: %v, %v", got, err)
	}
	if _, err := stageDesktopApp(build(t, "Contents/Resources/link", tar.TypeSymlink), t.TempDir()); err == nil {
		t.Fatal("staged a symlink inside the app")
	}
	if _, err := stageDesktopApp(build(t, "../escape", tar.TypeReg), t.TempDir()); err == nil {
		t.Fatal("staged a file outside the app")
	}
}

func TestDesktopProbeKeepsDisplayMetadataLocal(t *testing.T) {
	result, err := decodeDesktopPermissions([]byte(`{"available":true,"control":false,"reason":"","displays":[{"name":"private device"}]}`))
	if err != nil || !result.ScreenRecording || result.Accessibility {
		t.Fatalf("unexpected parsed permissions: %+v, %v", result, err)
	}
	raw, err := json.Marshal(result)
	if err != nil || strings.Contains(string(raw), "display") || strings.Contains(string(raw), "private") {
		t.Fatalf("display metadata escaped the probe: %s, %v", raw, err)
	}
	if _, err := decodeDesktopPermissions([]byte(`{"available":false,"reason":"No unlocked graphical session"}`)); err == nil {
		t.Fatal("accepted incomplete permission results")
	}
}

func TestDesktopProbeReportsFrozenCoordinator(t *testing.T) {
	good := `{"protocol":1,"publisherKeySha256":"` + desktopCoordinatorSHA + `","goCompatible":true}`
	bridge, err := decodeDesktopCoordinator([]byte(good))
	if err != nil || bridge.GoCompatible || bridge.Protocol != 1 ||
		bridge.PublisherKeySHA256 != desktopCoordinatorSHA || !strings.Contains(bridge.Reason, "Node") {
		t.Fatalf("unexpected coordinator: %+v, %v", bridge, err)
	}
	for _, bad := range []string{
		strings.Replace(good, `"protocol":1`, `"protocol":2`, 1),
		strings.Replace(good, desktopCoordinatorSHA, "unverified", 1),
	} {
		if _, err := decodeDesktopCoordinator([]byte(bad)); err == nil {
			t.Fatalf("accepted unexpected bridge attestation: %s", bad)
		}
	}
}
