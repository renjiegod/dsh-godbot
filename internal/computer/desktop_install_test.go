package computer

import (
	"context"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestUnsignedDesktopBuildMatchesSignaturePagePadding(t *testing.T) {
	const linkeditOffset = 0x4000
	const unsignedLength = linkeditOffset + 0x100
	const cmd = 32
	makeBinary := func(vmSize uint64) []byte {
		data := make([]byte, unsignedLength)
		order := binary.LittleEndian
		order.PutUint32(data, macho.Magic64)
		order.PutUint32(data[4:], uint32(macho.CpuArm64))
		order.PutUint32(data[16:], 1)
		order.PutUint32(data[20:], 72)
		order.PutUint32(data[cmd:], uint32(macho.LoadCmdSegment64))
		order.PutUint32(data[cmd+4:], 72)
		copy(data[cmd+8:], "__LINKEDIT")
		order.PutUint64(data[cmd+32:], vmSize)
		order.PutUint64(data[cmd+40:], linkeditOffset)
		order.PutUint64(data[cmd+48:], unsignedLength-linkeditOffset)
		return data
	}
	release := makeBinary(0x4000)
	digest := desktopSHA(release)
	if !matchesUnsignedDesktopBuild(release, makeBinary(0x8000), 0x4200, 0x9000, digest) {
		t.Fatal("different signature page padding rejected an identical build")
	}
	if matchesUnsignedDesktopBuild(release, makeBinary(0xc000), 0x4200, 0x9000, digest) {
		t.Fatal("accepted virtual padding unrelated to the signature")
	}
	changed := makeBinary(0x8000)
	changed[unsignedLength-1] = 1
	if matchesUnsignedDesktopBuild(release, changed, 0x4200, 0x9000, digest) {
		t.Fatal("accepted a different build with removable signature padding")
	}
}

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

func TestPreparedDesktopCLISignerRotation(t *testing.T) {
	currentLeaf, previousLeaf := "synthetic current leaf", "synthetic previous leaf"
	current, previous := desktopSHA([]byte(currentLeaf)), desktopSHA([]byte(previousLeaf))
	for _, tc := range []struct {
		name, leaf, identity string
		earlier              []string
		badSignature         bool
		wantError            string
	}{
		{name: "fresh current CLI", leaf: currentLeaf, identity: desktopCLIIdentity},
		{name: "fresh previous CLI", leaf: previousLeaf, identity: desktopCLIIdentity, wantError: "certificate does not match"},
		{name: "managed previous CLI", leaf: previousLeaf, identity: desktopCLIIdentity, earlier: []string{previous}},
		{name: "managed current CLI", leaf: currentLeaf, identity: desktopCLIIdentity, earlier: []string{previous}},
		{name: "managed unknown CLI", leaf: "third leaf", identity: desktopCLIIdentity, earlier: []string{previous}, wantError: "certificate does not match"},
		{name: "invalid earlier signature", leaf: previousLeaf, identity: desktopCLIIdentity, earlier: []string{previous}, badSignature: true, wantError: "could not verify"},
		{name: "old CLI leaf cannot sign graphical app", leaf: previousLeaf, identity: desktopBundleIdentity, wantError: "certificate does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := t.TempDir()
			path := filepath.Join(scratch, "fixture")
			extracted := false
			run := func(_ context.Context, executable string, args ...string) ([]byte, error) {
				if executable != "/usr/bin/codesign" {
					t.Fatalf("unexpected verifier %q", executable)
				}
				switch args[0] {
				case "--verify":
					want := []string{"--verify", "--strict", "--all-architectures", `-R=identifier "` + tc.identity + `"`, "--", path}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("verification arguments: %v, want %v", args, want)
					}
					if tc.badSignature {
						return nil, errors.New("invalid simulated signature")
					}
				case "--display":
					prefix := filepath.Join(scratch, tc.identity+".")
					if want := []string{"--display", "--extract-certificates=" + prefix, "--", path}; !reflect.DeepEqual(args, want) {
						t.Fatalf("leaf extraction arguments: %v, want %v", args, want)
					}
					extracted = true
					return nil, os.WriteFile(prefix+"0", []byte(tc.leaf), 0600)
				default:
					t.Fatalf("unexpected codesign arguments %v", args)
				}
				return nil, nil
			}
			err := verifyDesktopInstallSigners(t.Context(), path, tc.identity, scratch, run, current, tc.earlier...)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("verification returned %v, want %q", err, tc.wantError)
			}
			if extracted == tc.badSignature {
				t.Fatal("leaf trust was checked before verifying the code signature")
			}
		})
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
