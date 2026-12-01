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

	"github.com/renjiegod/godbot/internal/httpapi"
)

const defaultListen = "127.0.0.1:0"
const shutdownTimeout = 5 * time.Second

type serveConfig struct {
	home   string
	listen string
	noOpen bool
}

func parseServe(args []string, stdout io.Writer) (serveConfig, error) {
	var cfg serveConfig
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.listen, "listen", defaultListen, "loopback address and port")
	flags.BoolVar(&cfg.noOpen, "no-open", false, "print the login link without opening a browser")
	readOnly := flags.Bool("read-only", true, "open the imported team read-only")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stdout, "Usage: godbot serve [--listen 127.0.0.1:0] [--no-open] [--read-only]")
			fmt.Fprintln(stdout, "Set GODBOT_HOME to the data directory (default ~/.godbot).")
			return serveConfig{}, err
		}
		return serveConfig{}, errors.New("invalid serve arguments")
	}
	if flags.NArg() != 0 || !*readOnly {
		return serveConfig{}, errors.New("serve expects flags and a read-only workspace")
	}
	address, err := loopbackAddress(cfg.listen)
	if err != nil {
		return serveConfig{}, err
	}
	cfg.listen = address
	cfg.home = os.Getenv("GODBOT_HOME")
	if cfg.home == "" {
		root, err := os.UserHomeDir()
		if err != nil {
			return serveConfig{}, errors.New("could not resolve the home directory")
		}
		cfg.home = filepath.Join(root, ".godbot")
	}
	cfg.home, err = filepath.Abs(cfg.home)
	if err != nil {
		return serveConfig{}, errors.New("could not resolve GODBOT_HOME")
	}
	return cfg, nil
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
func runHTTP(ctx context.Context, cfg serveConfig, backend httpapi.Backend, stdout io.Writer, logger *slog.Logger) error {
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	handler, loginURL, err := httpapi.New(address, backend)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	defer srv.Close()
	if _, err := fmt.Fprintln(stdout, "Godbot listening at", loginURL); err != nil {
		return errors.New("could not print the login link")
	}
	logger.Info("Godbot listening", "address", address)
	if !cfg.noOpen {
		openBrowser(loginURL, logger)
	}
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(deadline); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		logger.Info("Godbot stopped")
		return nil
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
