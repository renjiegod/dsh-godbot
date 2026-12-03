package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/renjiegod/godbot/internal/service"
	"github.com/renjiegod/godbot/internal/update"
)

func upgradeMain(args []string, version string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("godbot upgrade", flag.ContinueOnError)
	flags.SetOutput(stderr)
	prerelease := flags.Bool("prerelease", strings.Contains(version, "-"), "include prerelease versions")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "Usage: godbot upgrade [--prerelease]")
		return 2
	}

	cfg, err := (update.Config{Prerelease: *prerelease}).Defaults(version)
	if err != nil {
		fmt.Fprintln(stderr, "godbot upgrade:", err)
		return 1
	}
	from, next, err := cfg.ApplyRelease(context.Background(), "")
	if err != nil {
		fmt.Fprintln(stderr, "godbot upgrade:", err)
		return 1
	}
	if next == nil {
		fmt.Fprintf(stdout, "Godbot %s is up to date.\n", from)
		return 0
	}
	fmt.Fprintf(stdout, "Upgraded Godbot from %s to %s.\n", from, next.Current)

	manager, err := service.Default()
	if err == nil {
		var state service.State
		state, err = manager.State()
		if err == nil && state == service.Running {
			err = manager.Restart()
			if err == nil {
				fmt.Fprintln(stdout, "Godbot service restarted.")
			}
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "godbot upgrade: could not reload the service:", err)
		return 1
	}
	return 0
}
