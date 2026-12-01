//go:build !unix

package tools

import "os/exec"

func startGroup(cmd *exec.Cmd) error { return cmd.Start() }

func signalGroup(cmd *exec.Cmd, _ bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func exitSignal(interface{ Sys() any }) string { return "" }
