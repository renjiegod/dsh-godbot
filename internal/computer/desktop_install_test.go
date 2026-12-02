package computer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestPreparedDesktopManifestPinsPrivatePathsAndEnvironment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	var pin desktopEncoderPin
	if err := json.Unmarshal(desktopEncoderPinData, &pin); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(root, desktopAppName)
	binary := filepath.Join(app, filepath.FromSlash(preparedDesktopBinary))
	encoder := filepath.Join(root, "bundled-encoder", pin.Files["ffmpeg"].SHA256, "ffmpeg")
	for _, folder := range []string{app, filepath.Dir(encoder)} {
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
	}
	manifest := preparedDesktopManifest{Schema: preparedDesktopSchema, Application: app,
		Executable: binary, Encoder: encoder,
		Launchd: desktopLaunchFields{Arguments: []string{binary, "computer", "graphical"},
			Env: map[string]string{"GODBOT_DESKTOP_FFMPEG": encoder}}}
	manifest.Proof.Schema = desktopBundleSchema
	manifest.Proof.Platform = pin.Platform
	manifest.Proof.BundleIdentity = desktopBundleIdentity
	manifest.Proof.BundleSigner = desktopBundleSigner
	manifest.Proof.CLIHash = strings.Repeat("a", 64)
	manifest.Proof.UnsignedHash = strings.Repeat("b", 64)
	manifest.Proof.Encoder = pin
	write := func() {
		t.Helper()
		data, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "computer-install.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	_, plan, err := readPreparedDesktop(root, pin)
	if err != nil || plan.Activation != "unavailable" || !reflect.DeepEqual(plan.Launchd, manifest.Launchd) {
		t.Fatalf("proposed configuration was not bound to its private installation: %+v, %v", plan, err)
	}

	manifest.Launchd.Env["GODBOT_DESKTOP_FFMPEG"] = "/usr/local/bin/ffmpeg"
	write()
	if _, _, err := readPreparedDesktop(root, pin); err == nil {
		t.Fatal("used an encoder supplied by the receipt")
	}
	manifest.Launchd.Env["GODBOT_DESKTOP_FFMPEG"] = encoder
	manifest.Launchd.Env["DYLD_INSERT_LIBRARIES"] = "fixture"
	write()
	if _, _, err := readPreparedDesktop(root, pin); err == nil {
		t.Fatal("accepted an extra environment entry")
	}
	delete(manifest.Launchd.Env, "DYLD_INSERT_LIBRARIES")
	manifest.Launchd.Arguments[0] = "/bin/sh"
	write()
	if _, _, err := readPreparedDesktop(root, pin); err == nil {
		t.Fatal("accepted a substituted program")
	}
}

func TestPreparedDesktopRejectsUntrustedAppleIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires codesign")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	artifact := filepath.Join(scratch, "fixture")
	if err := os.WriteFile(artifact, body, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := desktopProbeCommand(t.Context(), "/usr/bin/codesign", "--force", "--sign", "-",
		"--identifier", desktopBundleIdentity, "--timestamp=none", "--", artifact); err != nil {
		t.Fatal(err)
	}
	if err := verifyDesktopInstallSignature(t.Context(), artifact, desktopBundleIdentity, desktopBundleSigner, scratch); err == nil || !strings.Contains(err.Error(), "approved Apple signing certificate does not match") {
		t.Fatalf("standalone test signature was not refused by the production pin: %v", err)
	}
}

func TestPreparedDesktopPinsMatchThePackageVerifier(t *testing.T) {
	for file, want := range map[string]string{
		"macos-graphical-signer.sha256": desktopBundleSigner, "macos-signer.sha256": desktopCLISigner,
	} {
		body, err := os.ReadFile(filepath.Join("..", "..", "docs", "go-rewrite", file))
		if err != nil || strings.TrimSpace(string(body)) != want {
			t.Fatalf("package and install certificate pins disagree for %s: %v", file, err)
		}
	}
}
