package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/cluster"
	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

// openWritable opens a home to run its team (godbot serve --writable): the
// databases read-write and migrated, the turn engine and agent loop over them,
// and the team channel's write endpoints. Interrupted work resumes after the
// start delay.
func openWritable(ctx context.Context, cfg *serveConfig, version string, diagnostics *team.Diagnostics, publish func(string, any) error, phone team.PhoneLink) (*team.Service, func(), error) {
	home, err := store.OpenHome(ctx, cfg.home)
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.OpenRoot(cfg.home)
	if err != nil {
		home.Close()
		return nil, nil, err
	}
	vault := secrets.RuntimeVault(cfg.home)
	userHome, _ := os.UserHomeDir()
	hc := host.Config{
		Home: home, Publish: publish, Diag: turnDiagnostics{diagnostics},
		Keys: host.VaultKeys{Home: home, Vault: vault}, UserHome: userHome,
		MCPBridge: bridgeCommand(),
		// Bots' shell commands run in the OS sandbox when one is usable
		// (sandbox-exec or bwrap), as dsh-bash-sandbox ran them.
		Sandbox: tools.DetectRunner(),
	}
	hc.AccountPhone, _ = phone.(*link.Phone)
	hc.AutomationListen = cfg.automationListen
	if cfg.shareListener != nil {
		hc.ShareListener = cfg.shareListener.Addr().String()
	}
	hc.ComputerHostHome = strings.TrimSpace(os.Getenv("GODBOT_COMPUTER_HOME"))
	computerHome := hc.ComputerHostHome
	if computerHome == "" {
		computerHome = filepath.Join(cfg.home, "computer-host")
	}
	hc.ComputerHostHome = computerHome
	if binary, err := os.Executable(); err == nil {
		var managed *computer.WebService
		prepared := strings.TrimSpace(os.Getenv("GODBOT_COMPUTER_PREPARED_DESKTOP"))
		if prepared != "" {
			managed, err = computer.NewBundledWebService(computerHome, binary, os.Environ(),
				computer.WebBundleConfig{Prepared: prepared, Version: version, BuildID: revision})
		} else {
			managed, err = computer.NewWebService(computerHome, binary, os.Environ())
		}
		if err == nil {
			hc.ComputerHostHome, hc.ComputerService = computerHome, managed
		} else if prepared != "" {
			diagnostics.Warn(err.Error(), "computer-host")
		}
	}
	for _, origin := range strings.Split(os.Getenv("GODBOT_REMOTE_AGENT_PRIVATE_ORIGINS"), ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			hc.RemotePrivateOrigins = append(hc.RemotePrivateOrigins, origin)
		}
	}
	hc.BrowserContainerImage = strings.TrimSpace(os.Getenv("GODBOT_BROWSER_CONTAINER_IMAGE"))
	if os.Getenv("GODBOT_TEST") == "1" {
		if ms, err := strconv.ParseInt(os.Getenv("GODBOT_TEST_RESUME_DELAY_MS"), 10, 64); err == nil && ms > 0 {
			hc.ResumeDelay = time.Duration(ms) * time.Millisecond
		}
		if ms, err := strconv.ParseInt(os.Getenv("GODBOT_TEST_BROWSER_LEASE_MS"), 10, 64); err == nil && ms > 0 && ms <= 120_000 {
			hc.BrowserLeaseTime = time.Duration(ms) * time.Millisecond
		}
		// Test seams: a loopback GitHub API and the e2e receipt crash probe.
		hc.GitHubAPI = os.Getenv("GODBOT_TEST_GITHUB_API")
		hc.CommitGate = os.Getenv("GODBOT_E2E_COMMIT_GATE")
		// The e2e fixture clock (GODBOT_E2E_EPOCH) moves the whole team's time.
		hc.Now = testEpochClock()
	}
	if cfg.configure != nil {
		cfg.configure(&hc)
	}
	rt, err := host.Open(ctx, hc)
	if err != nil {
		dir.Close()
		home.Close()
		return nil, nil, err
	}
	hostname, _ := os.Hostname()
	coordinator, clusterErr := cluster.NewCoordinator(ctx, cfg.home, hostname, rt.ClusterWorker)
	if clusterErr != nil {
		diagnostics.Warn("Cluster configuration could not be opened", "cluster")
	} else {
		rt.SetClusterLink(coordinator)
	}
	config := teamConfig(ctx, version, diagnostics, publish, phone)
	config.Writer = rt
	config.Changes = rt.Changes()
	config.BrowserViews = config.BrowserViews || rt.BrowserViewerAvailable()
	service := team.NewService(team.NewRepository(home, dir), config)
	rt.SetTeam(service)
	updater, updateErr := openUpdater(ctx, home, rt, version, !config.DisableUpdateCheck, cfg.restartAfterUpdate, len(cfg.managedOwnerSession) == managedOwnerBytes)
	if updateErr == nil {
		rt.SetUpdater(updater)
	} else {
		diagnostics.Warn("standalone updater could not read its configuration", "update")
	}
	var stopClusterWorker func()
	closeAll := func() {
		if stopClusterWorker != nil {
			stopClusterWorker()
		}
		if coordinator != nil {
			coordinator.Close()
		}
		if updater != nil {
			updater.Close()
		}
		rt.Close()
		dir.Close()
		home.Close()
	}
	if _, err := service.FeedHello(ctx); err != nil {
		closeAll()
		return nil, nil, err
	}
	if err := rt.Start(ctx); err != nil {
		closeAll()
		return nil, nil, errors.Join(errors.New("start the team"), err)
	}
	stopClusterWorker, err = startClusterWorker(ctx, cfg, rt.RunClusterBot, func(message string) {
		diagnostics.Warn(message, "cluster")
	})
	if err != nil {
		closeAll()
		return nil, nil, errors.Join(errors.New("start the cluster worker"), err)
	}
	cfg.shareHandler = rt.ShareHandler()
	return service, closeAll, nil
}

// turnDiagnostics is turns.Diagnostics over the host's diagnostics log.
type turnDiagnostics struct{ d *team.Diagnostics }

func (t turnDiagnostics) Note(entry turns.Diagnostic) {
	fields := map[string]any{"level": entry.Level, "source": entry.Source, "code": entry.Code, "requestId": entry.RequestID,
		"bot": entry.Bot, "where": entry.Where, "sessionId": entry.SessionID, "outcome": entry.Outcome, "cause": entry.Cause}
	if entry.Status != 0 {
		fields["status"] = entry.Status
	}
	if entry.Turn != 0 {
		fields["turn"] = entry.Turn
	}
	for key, value := range entry.Fields {
		fields[key] = value
	}
	if fields["level"] == "" {
		fields["level"] = "error"
	}
	t.d.Note(entry.Text, fields)
}

func (t turnDiagnostics) Clean(text string) string { return t.d.Clean(text) }

// bridgeCommand starts this program as the stdio MCP bridge of an ACP agent
// (godbot mcp --bridge); none when the program cannot find itself.
func bridgeCommand() []string {
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	return []string{self, "mcp", "--bridge"}
}
