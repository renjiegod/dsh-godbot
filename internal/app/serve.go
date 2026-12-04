package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/link"
)

const defaultListen = "127.0.0.1:0"
const shutdownTimeout = 5 * time.Second

type serveConfig struct {
	clusterProfiles string

	home             string
	listen           string
	automationListen string
	shareListen      string
	noOpen           bool
	phoneRelay       string
	// writable runs the team (--writable); the default serves an imported copy
	// read-only.
	writable bool
	// The share listener is bound before the writable runtime starts.
	shareListener net.Listener
	shareHandler  http.Handler
	// configure adjusts a writable host before it starts (tests inject tools and
	// clocks through it).
	configure           func(*host.Config)
	managedReady        func(context.Context, string, string) error
	restartAfterUpdate  func()
	managedOwnerSession []byte
}

func parseServe(args []string, stdout io.Writer) (serveConfig, error) {
	var cfg serveConfig
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.clusterProfiles, "cluster-worker-profiles", "", "Enable this host as a cluster worker using owner-selected local profiles")
	flags.StringVar(&cfg.listen, "listen", defaultListen, "loopback address and port")
	flags.StringVar(&cfg.automationListen, "automation-listen", "", "independent automation loopback address")
	flags.StringVar(&cfg.shareListen, "share-listen", "", "enable shared workspaces on a dedicated loopback address (writable host)")
	flags.BoolVar(&cfg.noOpen, "no-open", false, "print the login link without opening a browser")
	flags.StringVar(&cfg.phoneRelay, "phone-relay", "", "run the phone link against this relay instead of the stored one")
	readOnly := flags.Bool("read-only", true, "open the imported team read-only")
	flags.BoolVar(&cfg.writable, "writable", false, "run the team: turns, models and the write endpoints")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stdout, "Usage: godbot serve [--listen 127.0.0.1:0] [--no-open] [--read-only | --writable]")
			fmt.Fprintln(stdout, "--cluster-worker-profiles FILE enables local command and Bot profiles on a writable, enrolled host.")
			fmt.Fprintln(stdout, "Optional loopback listeners: --automation-listen IP:PORT --share-listen IP:PORT")
			fmt.Fprintln(stdout, "--phone-relay ws(s)://HOST[/v1/link] runs the phone link of a read-only host against that relay.")
			fmt.Fprintln(stdout, "Set GODBOT_HOME to the data directory (default ~/.godbot).")
			fmt.Fprintln(stdout, "--writable runs the team in this home and changes it; the default only reads it.")
			return serveConfig{}, err
		}
		return serveConfig{}, errors.New("invalid serve arguments")
	}
	readOnlySet := false
	flags.Visit(func(f *flag.Flag) { readOnlySet = readOnlySet || f.Name == "read-only" })
	if flags.NArg() != 0 {
		return serveConfig{}, errors.New("serve expects flags only")
	}
	// --read-only=false is --writable; asking for both is a contradiction.
	if !*readOnly {
		cfg.writable = true
	} else if readOnlySet && cfg.writable {
		return serveConfig{}, errors.New("choose --read-only or --writable")
	}
	if cfg.clusterProfiles != "" && !cfg.writable {
		return serveConfig{}, errors.New("--cluster-worker-profiles requires a writable host")
	}
	address, err := loopbackAddress(cfg.listen)
	if err != nil {
		return serveConfig{}, err
	}
	cfg.listen = address
	if cfg.phoneRelay != "" {
		if cfg.phoneRelay, err = link.RelayAddress(cfg.phoneRelay); err != nil {
			return serveConfig{}, err
		}
	}
	for _, extra := range []*string{&cfg.automationListen, &cfg.shareListen} {
		if *extra != "" {
			address, err = loopbackAddress(*extra)
			if err != nil {
				return serveConfig{}, err
			}
			*extra = address
		}
	}
	cfg.home, err = hostHome()
	return cfg, err
}

func hostHome() (string, error) {
	home := os.Getenv("GODBOT_HOME")
	if home == "" {
		root, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("could not resolve the home directory")
		}
		home = filepath.Join(root, ".godbot")
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return "", errors.New("could not resolve GODBOT_HOME")
	}
	return home, nil
}

func loopbackAddress(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.New("listen must be a loopback address and port")
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || !ip.IsLoopback() || ip.Zone() != "" || portErr != nil {
		return "", errors.New("listen must be a loopback address and a numeric port")
	}
	return net.JoinHostPort(ip.String(), strconv.FormatUint(n, 10)), nil
}

// runHTTP uses the command's context for all requests, including open SSE
// connections. A busy or disconnected client cannot hold process shutdown.
func runHTTP(ctx context.Context, cfg serveConfig, backend httpapi.Backend, events *httpapi.Hub, stdout io.Writer, logger *slog.Logger, version string) error {
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	handler, loginURL, err := httpapi.NewWithOwnerSession(address, backend, events, cfg.managedOwnerSession)
	if err != nil {
		return err
	}

	main := listenerServer{listener, httpServer(ctx, handler)}
	servers := []listenerServer{main}
	// A writable host serves the automation API itself (internal/schedule).
	if cfg.automationListen != "" && !cfg.writable {
		aux, err := net.Listen("tcp", cfg.automationListen)
		if err != nil {
			return fmt.Errorf("listen for automation: %w", err)
		}
		defer aux.Close()
		handler := httpapi.InactiveService(aux.Addr().String(), []string{"/runs", "/runs/", "/hooks/"})
		servers = append(servers, listenerServer{aux, httpServer(ctx, handler)})
		logger.Info("Godbot listener", "service", "automation", "address", aux.Addr().String())
	}
	if cfg.shareListener != nil {
		address := cfg.shareListener.Addr().String()
		handler := cfg.shareHandler
		if handler == nil {
			handler = httpapi.InactiveService(address, []string{"/share", "/share/"})
		}
		servers = append(servers, listenerServer{cfg.shareListener, httpServer(ctx, handler)})
		logger.Info("Godbot listener", "service", "share", "address", address)
	}
	done := make(chan error, len(servers))
	for _, server := range servers {
		go func() { done <- server.Serve(server.listener) }()
		defer server.Close()
	}
	if cfg.managedReady != nil {
		control, err := listenOwnerControl(cfg.home)
		if err != nil {
			return fmt.Errorf("listen for local workbench control: %w", err)
		}
		if err := cfg.managedReady(ctx, address, version); err != nil {
			control.Close()
			_ = os.Remove(filepath.Dir(control.Addr().String()))
			return fmt.Errorf("publish worker readiness: %w", err)
		}
		origin := "http://" + address + "/"
		controlDone := make(chan struct{})
		go func() {
			defer close(controlDone)
			serveOwnerControl(ctx, control, origin, version, handler.IssueOwnerLoginURL)
		}()
		defer func() {
			control.Close()
			<-controlDone
			_ = os.Remove(filepath.Dir(control.Addr().String()))
		}()
		fmt.Fprintln(stdout, "Godbot listening at", origin)
	} else {
		if _, err := fmt.Fprintln(stdout, "Godbot listening at", loginURL); err != nil {
			return errors.New("could not print the login link")
		}
		if !cfg.noOpen {
			openBrowser(loginURL, logger)
		}
	}
	logger.Info("Godbot listening", "address", address)
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		stopped := make(chan error, len(servers))
		for _, server := range servers {
			go func() { stopped <- server.Shutdown(deadline) }()
		}
		for range servers {
			if err := <-stopped; err != nil {
				return fmt.Errorf("shutdown: %w", err)
			}
		}
		logger.Info("Godbot stopped")
		return nil
	}
}

type listenerServer struct {
	listener net.Listener
	*http.Server
}

func httpServer(ctx context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
}

func openBrowser(address string, logger *slog.Logger) {
	command := "xdg-open"
	if runtime.GOOS == "darwin" {
		command = "open"
	}
	cmd := exec.Command(command, address)
	if err := cmd.Start(); err != nil {
		logger.Warn("Could not open the browser. Use the one-time login link from stdout.")
		return
	}
	go func() { _ = cmd.Wait() }()
}
