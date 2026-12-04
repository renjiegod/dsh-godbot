// godbot-install bootstraps a standalone Godbot installation using the same
// signed release verification as the installed host's updater.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/renjiegod/godbot/internal/update"
)

func main() {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "godbot install: configure GODBOT_VERSION, GODBOT_BIN_DIR, or GODBOT_UPDATE_API through the environment")
		os.Exit(2)
	}
	binDir := os.Getenv("GODBOT_BIN_DIR")
	if binDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "godbot install:", err)
			os.Exit(2)
		}
		binDir = filepath.Join(home, ".local", "bin")
	}
	bin, err := filepath.Abs(filepath.Join(binDir, "godbot"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "godbot install:", err)
		os.Exit(2)
	}
	cfg, err := (update.Config{Bin: bin}).Defaults("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "godbot install:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	version, err := cfg.Install(ctx, os.Getenv("GODBOT_VERSION"))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "godbot install:", err)
		if errors.Is(err, update.ErrInstallExists) {
			os.Exit(3)
		}
		os.Exit(1)
	}
	fmt.Printf("Verified and installed Godbot %s at %s\n", version, bin)
}
