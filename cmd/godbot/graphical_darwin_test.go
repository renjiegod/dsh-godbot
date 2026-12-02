//go:build darwin && cgo && godbot_mac_capture_native

package main

import (
	"path/filepath"
	"testing"
)

func TestGraphicalCommandKeepsOrdinaryWorkSeparate(t *testing.T) {
	inside := filepath.Join("/fixture", "Godbot Computer Host.app", "Contents", "MacOS", "godbot")
	outside := filepath.Join("/fixture", "bin", "godbot")
	for _, tc := range []struct {
		name string
		path string
		args []string
		want bool
	}{
		{"bundle launch", inside, nil, true},
		{"ordinary help", outside, nil, false},
		{"explicit graphical", outside, []string{"computer", "graphical"}, true},
		{"headless in bundle", inside, []string{"computer", "serve", "--headless"}, false},
		{"version in bundle", inside, []string{"--version"}, false},
		{"app masquerade", "/fixture/ordinary.directory/Contents/MacOS/godbot", nil, false},
		{"lookalike command", inside, []string{"computer", "graphical", "--headless"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := graphicalComputerRequested(tc.args, tc.path); got != tc.want {
				t.Fatalf("graphical dispatch: got %t, want %t", got, tc.want)
			}
		})
	}
}
