// Package app provides the command entry point for the standalone Godbot host.
package app

import (
	"fmt"
	"io"
	"log/slog"
)

// Run returns the exit code for a Godbot command.
func Run(args []string, version string, stdout, stderr io.Writer) int {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprintln(stdout, "Usage: godbot --version")
		return 0
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(stdout, "godbot", version)
		return 0
	}

	// Avoid logging arguments: future commands can carry private inputs.
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	logger.Error("invalid command", "error", "Run godbot --help for usage.")
	return 2
}
