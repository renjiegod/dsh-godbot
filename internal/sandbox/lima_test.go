package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLimaReadinessSeparatesHostPrerequisitesFromManagement(t *testing.T) {
	for _, tc := range []struct {
		name, platform, arch, version, hv, missing, issue string
		uid                                               int
		kvm                                               bool
	}{
		{name: "macOS ready", platform: "darwin", arch: "arm64", version: "14.6.1", hv: "1", issue: "lima-lifecycle-unavailable"},
		{name: "old macOS", platform: "darwin", arch: "arm64", version: "13.6.1", hv: "1", issue: "unsupported"},
		{name: "VZ unavailable", platform: "darwin", arch: "arm64", version: "14.6.1", hv: "0", issue: "mac-vz"},
		{name: "Lima missing", platform: "darwin", arch: "arm64", version: "14.6.1", hv: "1", missing: "limactl", issue: "lima-missing"},
		{name: "Linux as root", platform: "linux", arch: "arm64", uid: 0, issue: "linux-root"},
		{name: "QEMU missing", platform: "linux", arch: "arm64", uid: 1000, missing: "qemu-system-aarch64", issue: "linux-tools"},
		{name: "KVM permission", platform: "linux", arch: "amd64", uid: 1000, issue: "linux-kvm"},
		{name: "Linux ready", platform: "linux", arch: "amd64", uid: 1000, kvm: true, issue: "lima-lifecycle-unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := limaProbe{
				platform: tc.platform, arch: tc.arch, uid: tc.uid,
				find: func(name string) string {
					if tc.missing == name {
						return ""
					}
					return "/usr/bin/" + name
				},
				kvm: func() bool { return tc.kvm },
				run: func(_ context.Context, binary string, args, _ []string) ([]byte, error) {
					switch binary {
					case "/usr/bin/sw_vers":
						return []byte(tc.version + "\n"), nil
					case "/usr/sbin/sysctl":
						return []byte(tc.hv + "\n"), nil
					default:
						t.Fatalf("preflight ran an instance command without a registration: %s %v", binary, args)
						return nil, nil
					}
				},
			}
			if result := p.inspect(t.Context(), t.TempDir(), nil); result.Issue != tc.issue || len(result.VMs) != 0 {
				t.Fatalf("readiness = %+v, want %s", result, tc.issue)
			}
		})
	}
}

func TestLimaStatusReadsOnlyMatchingManagedRegistrations(t *testing.T) {
	userHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(userHome, ".godbot-lima")
	runtimePath := filepath.Join(home, "_tools", "lima-"+limaVersion, "bin", "limactl")
	if err := os.MkdirAll(filepath.Dir(runtimePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePath, []byte("fixture path; runner is injected"), 0o700); err != nil {
		t.Fatal(err)
	}
	managed := func(id, filesystem string, exists bool) Account {
		dir := filepath.Join(home, "_godbot", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"config.yaml", "ssh.sh"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if exists {
			if err := os.Mkdir(filepath.Join(home, id), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return Account{
			ID: id, Programs: map[string]string{"codex": "/usr/bin/false"}, Workspaces: []Workspace{{Filesystem: filesystem}},
			SSH:   []string{"/bin/bash", filepath.Join(dir, "ssh.sh"), filepath.Join(home, id, "ssh.config"), "lima-" + id},
			Start: []string{"/usr/bin/env", "LIMA_HOME=" + home, runtimePath, "--tty=false", "start", "--timeout=100s", id},
		}
	}
	const running, mismatch, missing, wrongFilesystem, external = "gb-000000000001", "gb-000000000002", "gb-000000000003", "gb-000000000004", "private-external"
	accounts := []Account{
		managed(mismatch, "virtiofs", true), managed(running, "virtiofs", true), managed(missing, "virtiofs", false),
		managed(wrongFilesystem, "9p", true), {ID: external}, {ID: "gb-000000000005"},
	}
	var failure error
	calls := 0
	p := limaProbe{
		platform: "darwin", arch: "arm64", uid: 501,
		find: func(string) string { return "" },
		run: func(_ context.Context, binary string, args, env []string) ([]byte, error) {
			switch binary {
			case "/usr/bin/sw_vers":
				return []byte("14.6.1"), nil
			case "/usr/sbin/sysctl":
				return []byte("1"), nil
			}
			calls++
			want := []string{"--tty=false", "list", "--json", running, mismatch}
			if binary != runtimePath || !slices.Equal(args, want) {
				t.Fatalf("untrusted or unexpected command %q %v", binary, args)
			}
			if len(env) != 4 || !slices.Contains(env, "LIMA_HOME="+home) || !slices.Contains(env, "HOME="+userHome) {
				t.Fatalf("unexpected subprocess environment %v", env)
			}
			return []byte(strings.Join([]string{
				`{"name":"` + running + `","status":"Running","vmType":"vz","secret":"ignored"}`,
				`{"name":"` + mismatch + `","status":"Stopped","vmType":"qemu"}`,
				`{"name":"` + external + `","status":"Running","vmType":"vz"}`,
			}, "\n")), failure
		},
	}
	got := p.inspect(t.Context(), userHome, accounts)
	if calls != 1 || got.Issue != "lima-lifecycle-unavailable" {
		t.Fatalf("list calls = %d, issue = %s", calls, got.Issue)
	}
	for name, want := range map[string]LimaVM{
		running: {State: "running", RuntimeState: "Running"}, mismatch: {State: "failed", Issue: "lima-backend"},
		missing: {State: "missing"}, wrongFilesystem: {State: "failed", Issue: "lima-backend"},
		"gb-000000000005": {State: "unknown", Issue: "lima-registration"},
	} {
		if got.VMs[name] != want {
			t.Fatalf("VM %s = %+v, want %+v", name, got.VMs[name], want)
		}
	}
	if _, ok := got.VMs[external]; ok {
		t.Fatal("a VM outside the managed registration set entered the view")
	}
	failure = errors.New("fixture list failure")
	if got := p.inspect(t.Context(), userHome, accounts); got.Issue != "lima-status" || got.VMs[running].State != "unknown" {
		t.Fatalf("list failure produced a false observation: %+v", got)
	}
}
