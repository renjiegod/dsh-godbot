package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/service"
	"github.com/renjiegod/godbot/internal/update"
)

const (
	managedWorkerEnv  = "GODBOT_MANAGED_UPDATE_WORKER"
	managedOwnerEnv   = "GODBOT_MANAGED_BROWSER_SESSION_V1"
	managedOwnerBytes = 32
	managedRestart    = 75
	managedHomeBusy   = 76
	workerStartLimit  = 45 * time.Second
)

type workerReceipt struct {
	Version string `json:"version"`
}

type workerExit struct {
	healthy bool
	restart bool
	blocked bool
	err     error
}

// superviseMain holds the stable launcher for the installed service. Host
// processes themselves serve the configured listener and can come and go.
func superviseMain(args []string, version string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("service supervise", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bin := flags.String("bin", "", "fixed executable (defaults to the running executable)")
	listen := flags.String("listen", "127.0.0.1:3090", "loopback address and port")
	background := flags.Bool("background", false, "accept control from the Linux background service CLI")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		return 2
	}
	address, err := loopbackAddress(*listen)
	if err != nil {
		fmt.Fprintln(stderr, "godbot service supervise:", err)
		return 2
	}
	cfg, err := (update.Config{Bin: *bin}).Defaults(version)
	if err != nil {
		fmt.Fprintln(stderr, "godbot service supervise:", err)
		return 2
	}
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		fmt.Fprintln(stderr, "godbot service supervise:", err)
		return 2
	}
	supervisor, err := lockFile(cfg.Home, "supervisor.lock", errors.New("another supervisor is using this GODBOT_HOME"))
	if err != nil {
		fmt.Fprintln(stderr, "godbot service supervise:", err)
		return 2
	}
	var closeControl func()
	defer func() {
		supervisor.Close()
		if closeControl != nil {
			closeControl()
		}
	}()
	var ownerSession []byte
	// A worker listening on :0 cannot guarantee the previous browser origin.
	if !strings.HasSuffix(address, ":0") {
		ownerSession = make([]byte, managedOwnerBytes)
		if _, err := rand.Read(ownerSession); err != nil {
			fmt.Fprintln(stderr, "godbot service supervise: could not generate a browser session")
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *background {
		closeControl, err = service.ListenBackgroundControl(cfg.Home, stop)
		if err != nil {
			fmt.Fprintln(stderr, "godbot service supervise:", err)
			return 1
		}
	}
	for ctx.Err() == nil {
		current := cfg.ReadState()
		result := runWorker(ctx, cfg, current.Current, address, ownerSession, stdout, stderr)
		if ctx.Err() != nil {
			return 0
		}
		if result.healthy && result.restart && cfg.ReadState().Current != current.Current {
			continue
		}
		if !result.healthy && !result.blocked && current.BootPending {
			state, rolled, err := cfg.FailedBoot(ctx, current.Current)
			if err != nil {
				fmt.Fprintln(stderr, "godbot service supervise: record failed update boot:", err)
				return 1
			}
			if rolled {
				fmt.Fprintf(stderr, "Godbot rolled back failed version %s to %s\n", current.Current, state.Current)
				continue
			}
			if state.BootPending && state.Current == current.Current {
				fmt.Fprintf(stderr, "Godbot failed to start version %s (attempt %d)\n", state.Current, state.BootFailures)
				continue
			}
		}
		if result.err != nil {
			fmt.Fprintln(stderr, "godbot service supervise:", result.err)
			if *background && result.healthy {
				// Detached supervisors restart a worker that crashes after
				// boot. Startup failures still surface in the service log.
				select {
				case <-ctx.Done():
					return 0
				case <-time.After(3 * time.Second):
					continue
				}
			}
			return 1
		}
		return 0
	}
	return 0
}

func runWorker(ctx context.Context, cfg update.Config, version, address string, ownerSession []byte, stdout, stderr io.Writer) workerExit {
	rd, wr, err := os.Pipe()
	if err != nil {
		return workerExit{err: err}
	}
	defer rd.Close()
	defer wr.Close()
	control, parent, err := os.Pipe()
	if err != nil {
		return workerExit{err: err}
	}
	defer control.Close()
	defer parent.Close()
	cmd := exec.Command(cfg.Bin, "serve", "--writable", "--no-open", "--listen", address)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, managedWorkerEnv+"=") && !strings.HasPrefix(entry, managedOwnerEnv+"=") &&
			!strings.HasPrefix(entry, "GODBOT_HOME=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, managedWorkerEnv+"=1", "GODBOT_HOME="+cfg.Home)
	if len(ownerSession) != 0 {
		// Prefix the lifetime pipe with the small session seed. The pipe is
		// private, and an older worker already drains any bytes until EOF.
		if _, err := parent.Write(ownerSession); err != nil {
			return workerExit{err: err}
		}
		cmd.Env = append(cmd.Env, managedOwnerEnv+"=1")
	}
	cmd.ExtraFiles = []*os.File{wr, control}
	if err := cmd.Start(); err != nil {
		return workerExit{err: err}
	}
	wr.Close()
	control.Close()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	ready := make(chan workerReceipt, 1)
	go func() {
		var receipt workerReceipt
		_ = json.NewDecoder(io.LimitReader(rd, 4096)).Decode(&receipt)
		ready <- receipt
	}()
	stop := func() {
		parent.Close()
		select {
		case <-waited:
		case <-time.After(2 * shutdownTimeout):
			_ = cmd.Process.Kill()
			<-waited
		}
	}
	checked := func(receipt workerReceipt, ended error) workerExit {
		var exit *exec.ExitError
		if errors.As(ended, &exit) && exit.ExitCode() == managedHomeBusy {
			return workerExit{blocked: true, err: errHomeLocked}
		}
		if receipt.Version != version {
			return workerExit{err: errors.Join(errors.New("the expected worker did not report HTTP readiness"), ended)}
		}
		confirm, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := cfg.ConfirmBoot(confirm, receipt.Version); err != nil {
			return workerExit{healthy: true, err: err}
		}
		return workerExit{healthy: true, restart: errors.As(ended, &exit) && exit.ExitCode() == managedRestart, err: ended}
	}
	timer := time.NewTimer(workerStartLimit)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		stop()
		return workerExit{}
	case <-timer.C:
		stop()
		return workerExit{err: errors.New("the worker timed out while starting")}
	case ended := <-waited:
		_ = rd.SetReadDeadline(time.Now().Add(time.Second))
		return checked(<-ready, ended)
	case receipt := <-ready:
		if receipt.Version == "" {
			select {
			case ended := <-waited:
				return checked(receipt, ended)
			case <-ctx.Done():
				stop()
				return workerExit{}
			case <-timer.C:
				stop()
				return workerExit{err: errors.New("the worker closed its readiness channel without a receipt")}
			}
		}
		result := checked(receipt, nil)
		if !result.healthy || result.err != nil {
			stop()
			return result
		}
		select {
		case <-ctx.Done():
			stop()
			return workerExit{healthy: true}
		case ended := <-waited:
			var exit *exec.ExitError
			return workerExit{healthy: true, restart: errors.As(ended, &exit) && exit.ExitCode() == managedRestart, err: ended}
		}
	}
}

// managedChild connects a supervised worker to its private process pipes. It
// drains and returns the restart exit code only after serve shuts down.
func managedChild(ctx context.Context, cfg *serveConfig) (context.Context, func() bool, func()) {
	if os.Getenv(managedWorkerEnv) != "1" {
		return ctx, func() bool { return false }, func() {}
	}
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	ready := os.NewFile(3, "managed readiness")
	control := os.NewFile(4, "managed lifetime")
	if os.Getenv(managedOwnerEnv) == "1" {
		seed := make([]byte, managedOwnerBytes)
		if _, err := io.ReadFull(control, seed); err == nil {
			cfg.managedOwnerSession = seed
		}
	}
	ctx, stop := context.WithCancel(ctx)
	var restart atomic.Bool
	cfg.restartAfterUpdate = func() {
		restart.Store(true)
		stop()
	}
	cfg.managedReady = func(ctx context.Context, address, version string) error {
		defer ready.Close()
		// Confirm the HTTP loop is serving this address without consuming the
		// one-time owner login. An unauthenticated session check must be 401.
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(probe, http.MethodGet, "http://"+address+"/api/godbot/session", nil)
		response, err := (&http.Client{}).Do(req)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			return errors.New("the worker did not answer its session health check")
		}
		return json.NewEncoder(ready).Encode(workerReceipt{Version: version})
	}
	go func() {
		_, _ = io.Copy(io.Discard, control)
		stop()
	}()
	return ctx, restart.Load, func() { stop(); ready.Close(); control.Close() }
}
