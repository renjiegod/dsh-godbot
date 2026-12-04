// Package app provides the command entry point for the standalone Godbot host.
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/migrate"
	"github.com/renjiegod/godbot/internal/office"
	"github.com/renjiegod/godbot/internal/runs"
	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/service"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/update"
)

// hostCommands are the help lines for the standalone host.
const hostCommands = `godbot start|stop|restart|status
godbot open [--wait] [--print-url | --no-open]
godbot upgrade [--prerelease]
godbot serve [--listen 127.0.0.1:0] [--no-open] [--read-only | --writable]
godbot migrate discover|snapshot|import|verify|check|preview
godbot update check|apply|rollback|status
godbot service install|uninstall|restart|print [--managed] [--listen 127.0.0.1:3090]
godbot service supervise [--listen 127.0.0.1:3090]
godbot sandbox login <account-id> <antigravity|claude|codex>
godbot computer serve --headless [--home DIR] [--relay URL] [--name NAME]
godbot computer status|pair|controllers|sessions|history [--home DIR]
godbot cluster join|run|status|leave [--home DIR]
godbot office check <file> [--against original]
godbot office pack <directory> <file> [--against original]
godbot office unpack <file> <directory>
godbot office sheet <png…|dir> -o <contact.png> [--cols 4] [--width 320]
godbot office docx read <file> [--changes] | docx fields <file>
godbot office pptx inventory|layout <file> [--slides position-or-part]
godbot office pptx layout <file> --autofit [-o <new-file> | --in-place]
godbot office pptx clean <file> [--dry-run|-o <new-file>|--in-place]
godbot office xlsx inventory <file> | xlsx read <file> --sheet <name> [--range A1:H40]
godbot --version`

// Run returns the exit code for a Godbot command.
func Run(args []string, version string, stdout, stderr io.Writer) int {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprintln(stdout, hostCommands+"\n\n"+runs.Help(""))
		return 0
	}
	switch args[0] {
	case "start", "stop", "restart", "status":
		return service.Control(args, stdout, stderr)
	case "open":
		return openMain(args[1:], version, stdout, stderr)
	case "upgrade":
		return upgradeMain(args[1:], version, stdout, stderr)
	}
	if args[0] == "migrate" {
		if len(args) > 1 && args[1] == "preview" {
			return migrationPreview(args[2:], version, os.Stdin, stdout, stderr)
		}
		return migrate.Main(args[1:], stdout, stderr)
	}
	if args[0] == "update" {
		return update.Main(args[1:], version, stdout, stderr)
	}
	if args[0] == "service" {
		if len(args) > 1 && args[1] == "supervise" {
			return superviseMain(args[2:], version, stdout, stderr)
		}
		return service.Main(args[1:], stdout, stderr)
	}
	if args[0] == "cluster" {
		return clusterMain(args[1:], os.Stdin, stdout, stderr)
	}
	if args[0] == "computer" {
		return computerMain(args[1:], stdout, stderr)
	}
	if args[0] == "office" {
		return office.Main(args[1:], stdout, stderr)
	}
	if args[0] == "sandbox" {
		if len(args) != 4 || args[1] != "login" || sandbox.BaseRoute(args[3]) == "" {
			fmt.Fprintln(stderr, "Usage: godbot sandbox login <account-id> <antigravity|claude|codex>")
			return 2
		}
		out, ok := stdout.(*os.File)
		if !ok {
			fmt.Fprintln(stderr, "Open the login command in an interactive terminal")
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := sandbox.Login(ctx, args[2], args[3], os.Stdin, out, stderr); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintln(stdout, "godbot", version)
		return 0
	}
	if args[0] == "mcp" && len(args) > 1 && args[1] == "--bridge" {
		// The stdio MCP bridge an ACP agent starts for its team tools.
		return cli.BridgeMain(args[2:], os.Getenv, os.Stdin, stdout)
	}
	if args[0] != "serve" {
		// The commands bin/godbot.mjs had keep its flags, JSON output and exit codes;
		// an unknown command fails there as it did.
		return runs.Main(args, runs.Env{Stdout: stdout, Stderr: stderr, Workspace: migrate.WorkspaceCommand, HelpExtra: hostCommands})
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
		ctx, restarting, closeWorker := managedChild(ctx, &cfg)
		defer closeWorker()
		if err := serve(ctx, cfg, version, stdout, logger); err != nil {
			if cfg.managedReady != nil && errors.Is(err, errHomeLocked) {
				return managedHomeBusy
			}
			logger.Error("Godbot serve", "error", err.Error())
			return 1
		}
		if restarting() {
			return managedRestart
		}
		return 0
	}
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
	if cfg.shareListen != "" {
		cfg.shareListener, err = net.Listen("tcp", cfg.shareListen)
		if err != nil {
			return fmt.Errorf("listen for share: %w", err)
		}
		defer cfg.shareListener.Close()
	}
	receipt, err := openTestPhoneReceipts(cfg, logger)
	if err != nil {
		return err
	}
	var recordPhoneReceipt func(string, bool, string)
	if receipt != nil {
		defer receipt.file.Close()
		recordPhoneReceipt = receipt.record
	}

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
		TestReceipt: recordPhoneReceipt,
		ReadOnly: func() string {
			if cfg.writable {
				return ""
			}
			return team.ReadOnlyReason
		},
	})
	var service *team.Service
	var closeWorkspace func()
	if cfg.writable {
		service, closeWorkspace, err = openWritable(ctx, &cfg, version, diagnostics, events.Publish, phone)
	} else {
		service, closeWorkspace, err = openWorkspace(ctx, cfg.home, version, diagnostics, events.Publish, phone)
	}
	if err != nil {
		return err
	}
	defer closeWorkspace()
	// Phones stop before the workspace closes under their calls.
	defer phone.Close()
	phone.Serve(ctx, service, events)
	return runHTTP(ctx, cfg, service, events, stdout, logger, version)
}
