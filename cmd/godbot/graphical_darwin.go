//go:build darwin && cgo && godbot_mac_capture_native

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/renjiegod/godbot/internal/computer"
)

// The graphical application publisher supplies its approved leaf SHA-256 at
// build time. The headless artifact signer and runtime environment are not used.
var graphicalBundleSignerSHA256 string

// Go keeps init on the process's first OS thread. Hold it through the mode
// decision, then release it before the ordinary command path.
func init() { runtime.LockOSThread() }

func graphicalComputerRequested(args []string, executable string) bool {
	if len(args) != 0 {
		return len(args) == 2 && args[0] == "computer" && args[1] == "graphical"
	}
	if executable == "" || filepath.Base(executable) != "godbot" {
		return false
	}
	macOSDir := filepath.Dir(executable)
	contents := filepath.Dir(macOSDir)
	app := filepath.Dir(contents)
	return filepath.Base(macOSDir) == "MacOS" && filepath.Base(contents) == "Contents" && strings.HasSuffix(app, ".app")
}

func runGraphicalComputer(args []string, stderr io.Writer) (int, bool) {
	defer runtime.UnlockOSThread()
	if len(args) >= 2 && args[0] == "computer" && args[1] == "graphical-permissions" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := computer.RunGraphicalPermissions(ctx, graphicalBundleSignerSHA256, args[2:], os.Stdout); err != nil {
			fmt.Fprintln(stderr, err)
			return 1, true
		}
		return 0, true
	}
	var executable string
	if len(args) == 0 {
		executable, _ = os.Executable()
	}
	if !graphicalComputerRequested(args, executable) {
		return 0, false
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := computer.RunGraphicalComputer(ctx, graphicalBundleSignerSHA256); err != nil {
		fmt.Fprintln(stderr, err)
		return 1, true
	}
	return 0, true
}
