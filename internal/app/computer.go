package app

import (
	"context"
	"encoding/json"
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
       godbot computer desktop-status [--archive FILE]
       godbot computer install --relay URL [--home DIR] [--name NAME]
       godbot computer install --prepared-desktop DIR --check --relay URL [--home DIR] [--name NAME]
       godbot computer uninstall [--home DIR]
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
	var archive string
	if cmd == "desktop-status" {
		flags.StringVar(&archive, "archive", "", "Pinned macOS Computer Host desktop archive")
	} else {
		flags.StringVar(&opts.Home, "home", "", "Private computer host directory")
	}
	var headless, check bool
	var preparedDesktop string
	if cmd == "serve" || cmd == "install" {
		flags.StringVar(&opts.Relay, "relay", "", "Godbot relay URL (required for first start)")
		flags.StringVar(&opts.Name, "name", "", "Name shown to paired controllers")
	}
	if cmd == "install" {
		flags.StringVar(&preparedDesktop, "prepared-desktop", "", "Existing private directory produced by the macOS desktop bundle preparer")
		flags.BoolVar(&check, "check", false, "Validate prepared desktop assets and show the proposed configuration")
	}
	if cmd == "serve" {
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
	case "serve", "desktop-status", "install", "uninstall", "status", "pair", "cancel-pair", "controllers", "sessions", "history":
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
	var preparationRequested bool
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "prepared-desktop" {
			preparationRequested = true
		}
	})
	if cmd == "install" && (check || preparationRequested) {
		if !check || preparedDesktop == "" {
			fmt.Fprintln(stderr, "Use --prepared-desktop DIR with --check to validate desktop assets. Graphical activation is unavailable.")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		binary, err := os.Executable()
		if err == nil {
			var plan computer.PreparedDesktopPlan
			plan, err = computer.CheckPreparedDesktop(ctx, opts, binary, preparedDesktop)
			if err == nil {
				err = json.NewEncoder(stdout).Encode(plan)
			}
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if cmd == "desktop-status" {
		var report any
		var err error
		if archive != "" {
			report, err = computer.ProbeDesktopPermissions(context.Background(), archive)
		} else {
			report, err = computer.ProbeNativeDesktopPermissions()
		}
		if err == nil {
			err = json.NewEncoder(stdout).Encode(report)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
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
	if cmd == "install" || cmd == "uninstall" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		var err error
		if cmd == "install" {
			binary, execErr := os.Executable()
			if execErr != nil {
				err = execErr
			} else {
				err = computer.InstallService(ctx, opts, binary, os.Environ())
			}
		} else {
			err = computer.UninstallService(ctx, opts.Home)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "Managed Computer Host "+map[string]string{"install": "installed", "uninstall": "uninstalled"}[cmd])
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
