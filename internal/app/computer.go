package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/renjiegod/godbot/internal/computer"
)

const computerUsage = `Usage: godbot computer serve --headless [--home DIR] [--relay URL] [--name NAME]
       godbot computer status|pair|cancel-pair|controllers|sessions|history [--home DIR]
       godbot computer approve|deny|stop|revoke [--home DIR] ID
       godbot computer grant|ungrant [--home DIR] CONTROLLER SCOPE`

func computerMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, computerUsage)
		return 0
	}
	cmd := args[0]
	flags := flag.NewFlagSet("godbot computer "+cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, computerUsage) }
	opts := computer.Options{}
	flags.StringVar(&opts.Home, "home", "", "Private computer host directory")
	var headless bool
	if cmd == "serve" {
		flags.StringVar(&opts.Relay, "relay", "", "Godbot relay URL (required for first start)")
		flags.StringVar(&opts.Name, "name", "", "Name shown to paired controllers")
		flags.BoolVar(&headless, "headless", false, "Offer terminal sessions")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	var expected int
	switch cmd {
	case "serve", "status", "pair", "cancel-pair", "controllers", "sessions", "history":
	case "approve", "deny", "stop", "revoke":
		expected = 1
	case "grant", "ungrant":
		expected = 2
	default:
		flags.Usage()
		return 2
	}
	if flags.NArg() != expected {
		flags.Usage()
		return 2
	}
	if cmd == "serve" {
		if !headless {
			fmt.Fprintln(stderr, "Use --headless to serve terminal sessions")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		host, err := computer.Start(ctx, opts)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer host.Close()
		<-ctx.Done()
		return 0
	}
	result, err := computer.Local(opts.Home, cmd, flags.Args())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, string(result))
	return 0
}
