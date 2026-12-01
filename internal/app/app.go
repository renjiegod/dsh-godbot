// Package app provides the command entry point for the standalone Godbot host.
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/migrate"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

// Run returns the exit code for a Godbot command.
func Run(args []string, version string, stdout, stderr io.Writer) int {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprintln(stdout, "Usage: godbot <serve|migrate|--version>")
		return 0
	}
	if args[0] == "migrate" {
		return migrate.Main(args[1:], stdout, stderr)
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(stdout, "godbot", version)
		return 0
	}

	// Avoid logging arguments: future commands can carry private inputs.
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	if args[0] == "serve" {
		cfg, err := parseServe(args[1:], stdout)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if err != nil {
			logger.Error("invalid serve configuration", "error", err.Error())
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := serve(ctx, cfg, version, stdout, logger); err != nil {
			logger.Error("Godbot serve", "error", err.Error())
			return 1
		}
		return 0
	}
	logger.Error("invalid command", "error", "Run godbot --help for usage.")
	return 2
}

func serve(ctx context.Context, cfg serveConfig, version string, stdout io.Writer, logger *slog.Logger) error {
	if err := os.MkdirAll(cfg.home, 0o700); err != nil {
		return fmt.Errorf("create GODBOT_HOME: %w", err)
	}
	lock, err := lockHome(cfg.home)
	if err != nil {
		return err
	}
	defer lock.Close()

	// This home's own diagnostics; the JS host's log is not migrated.
	diagnostics := team.OpenDiagnostics(filepath.Join(cfg.home, "logs", "diagnostics.jsonl"))
	defer diagnostics.Close()
	logger = slog.New(diagnosticsHandler{Handler: logger.Handler(), diagnostics: diagnostics})
	events := httpapi.NewHub()
	settings := &link.SettingsStore{Path: filepath.Join(cfg.home, store.MainDB), Name: "phone"}
	defer settings.Close()
	hostname, _ := os.Hostname()
	phone := link.NewPhone(link.PhoneOptions{
		Store: settings, Relay: cfg.phoneRelay, Hostname: hostname, Logger: logger,
		// Every Go host is read-only until it can write the team (P2–P4).
		ReadOnly: func() string { return team.ReadOnlyReason },
	})
	service, closeWorkspace, err := openWorkspace(ctx, cfg.home, version, diagnostics, events.Publish, phone)
	if err != nil {
		return err
	}
	defer closeWorkspace()
	// Phones stop before the workspace closes under their calls.
	defer phone.Close()
	phone.Serve(ctx, service, events)
	return runHTTP(ctx, cfg, service, events, stdout, logger)
}
