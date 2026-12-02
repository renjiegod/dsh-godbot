//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"bytes"
	"testing"
)

func TestGraphicalPermissionsRequireLocalConsentAndUnlockedSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		console   string
		confirm   bool
		lockAfter bool
		granted   bool
		want      string
		approvals int
		opens     int
		requests  bool
	}{
		{name: "preflight", args: []string{"status"}, console: "unlocked", want: `{"console":"unlocked","screenRecordingAvailable":false,"accessibilityAvailable":false}` + "\n"},
		{name: "locally cancelled", args: []string{"request", "screenRecording"}, console: "unlocked", want: "false\n", approvals: 1},
		{name: "already granted", args: []string{"request", "screenRecording"}, console: "unlocked", granted: true, want: "true\n"},
		{name: "local approval", args: []string{"request", "screenRecording"}, console: "unlocked", confirm: true, want: "false\n", approvals: 1, opens: 1, requests: true},
		{name: "open fixed pane", args: []string{"open-settings", "accessibility"}, console: "unlocked", confirm: true, want: "true\n", approvals: 1, opens: 1},
		{name: "locked", args: []string{"open-settings", "accessibility"}, console: "locked", confirm: true},
		{name: "locked after approval", args: []string{"open-settings", "accessibility"}, console: "unlocked", confirm: true, lockAfter: true, approvals: 1},
		{name: "unknown setting", args: []string{"open-settings", "other"}, console: "unlocked", confirm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			var approvals, opens int
			current := tc.console
			ui := macDesktopPermissionUI{
				probe: func() (NativeDesktopPermissions, error) {
					return NativeDesktopPermissions{Console: current, ScreenRecording: tc.granted}, nil
				},
				approve: func(p DesktopPermission) bool {
					approvals++
					if p != DesktopPermission(tc.args[1]) {
						t.Fatalf("prompted for wrong permission %q", p)
					}
					if tc.lockAfter {
						current = "locked"
					}
					return tc.confirm
				},
				open: func(p DesktopPermission, request bool) bool {
					opens++
					if p != DesktopPermission(tc.args[1]) || request != tc.requests {
						t.Fatalf("wrong settings request %q %t", p, request)
					}
					return true
				},
			}
			err := graphicalPermissions(t.Context(), tc.args, &output, ui)
			if (err != nil) != (tc.want == "") || output.String() != tc.want || approvals != tc.approvals || opens != tc.opens {
				t.Fatalf("permission result %q, error %v, approvals %d, opens %d", output.String(), err, approvals, opens)
			}
		})
	}
}
