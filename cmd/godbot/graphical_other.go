//go:build !darwin || !cgo || !godbot_mac_capture_native

package main

import "io"

func runGraphicalComputer(_ []string, _ io.Writer) (int, bool) { return 0, false }
