package sandbox

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	godbot "github.com/renjiegod/godbot"
)

// Target is the saved owner-selected provider and workspace for one chat part.
type Target struct {
	Account Account
	Kind    string
	Binding Binding
	Lima    LimaScope
}

type Execution struct {
	guest  guest
	tunnel *sshTunnel
	mu     sync.Mutex
	units  []string
	closed bool
}

func (t Target) Open(ctx context.Context, endpoint, token string) (*Execution, error) {
	port, err := mcpPort(endpoint, token)
	if err != nil {
		return nil, err
	}
	guest, err := t.prepare(ctx)
	if err != nil {
		return nil, err
	}
	tunnel, err := openTunnel(ctx, t.Account, port)
	if err != nil {
		return nil, errors.Join(err, guest.use.release())
	}
	return &Execution{guest: guest, tunnel: tunnel}, nil
}

func (t Target) prepare(ctx context.Context) (guest, error) {
	g, err := t.Account.guest(t.Kind, t.Binding.HostCwd)
	if err != nil {
		return guest{}, err
	}
	if g.binding != t.Binding {
		return guest{}, errors.New("sandbox workspace binding changed")
	}
	if Reserved(t.Account.ID) {
		g.use, err = t.Lima.acquire(ctx, hostLimaProbe(), t.Account)
		if err != nil {
			return guest{}, err
		}
	}
	if err := g.prepare(ctx); err != nil {
		return guest{}, errors.Join(err, g.use.release())
	}
	return g, nil
}

// Terminal validates the guest and prepares a TTY command for its pinned
// provider. Cleanup confirms that the guest unit let go of the native session.
func (t Target) Terminal(ctx context.Context, args []string) (*exec.Cmd, func(started bool) error, error) {
	guest, err := t.prepare(ctx)
	if err != nil {
		return nil, nil, err
	}
	unit := "godbot-agent-" + uuid.NewString() + ".service"
	cmd, err := guest.command(context.Background(), "-tt", "terminal", append([]string{unit}, args...))
	if err != nil {
		return nil, nil, errors.Join(err, guest.use.release())
	}
	stopped := false
	cleanup := func(started bool) error {
		if started && !stopped {
			if _, err := guest.run(context.Background(), 25*time.Second, "stop", unit); err != nil {
				return err
			}
			stopped = true
		}
		return guest.use.release()
	}
	return cmd, cleanup, nil
}

func mcpPort(endpoint, token string) (string, error) {
	u, err := url.Parse(endpoint)
	if err == nil {
		if port, bad := strconv.Atoi(u.Port()); bad == nil && port >= 1 && port <= 65535 && u.Scheme == "http" &&
			u.Hostname() == "127.0.0.1" && u.Path == "/mcp" && u.RawPath == "" && u.RawQuery == "" && u.Fragment == "" &&
			!u.ForceQuery && u.User == nil && token != "" {
			return u.Port(), nil
		}
	}
	return "", errors.New("sandbox execution requires an authenticated session MCP endpoint")
}

func (e *Execution) StdioMCP() []string {
	return []string{"/usr/bin/python3", "-I", "-c", godbot.SandboxMCPProgram}
}

// Command starts only the provider executable from the validated manifest.
// The SSH transport and its environment come from the host, not the CLI.
func (e *Execution) Command(args []string) (*exec.Cmd, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errors.New("sandbox execution has closed")
	}
	select {
	case <-e.tunnel.done:
		return nil, errors.New("sandbox session MCP tunnel disconnected")
	default:
	}
	unit := "godbot-agent-" + uuid.NewString() + ".service"
	cmd, err := e.guest.command(context.Background(), "-T", "stdio", append([]string{unit}, args...))
	if err == nil {
		e.units = append(e.units, unit)
	}
	return cmd, err
}

func (e *Execution) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	var stopErr error
	if len(e.units) > 0 {
		_, stopErr = e.guest.run(context.Background(), 15*time.Second+time.Duration(len(e.units))*10*time.Second, "stop", e.units...)
		if stopErr == nil {
			e.units = nil
		}
	}
	if e.tunnel != nil {
		e.tunnel.close()
		e.tunnel = nil
	}
	if stopErr != nil {
		return stopErr
	}
	if err := e.guest.use.release(); err != nil {
		return err
	}
	e.guest.use = nil
	return nil
}

type sshTunnel struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output io.ReadCloser
	done   chan struct{}
}

func (t *sshTunnel) close() {
	_ = t.input.Close()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
		_ = t.cmd.Process.Kill()
		_ = t.output.Close()
		<-t.done
	}
}

func openTunnel(ctx context.Context, account Account, port string) (*sshTunnel, error) {
	const hold = "import sys; print('ready', flush=True); sys.stdin.buffer.read(1)"
	address := "127.0.0.1:" + port
	argv := append(append([]string{}, account.SSH...), "-T", "-o", "ExitOnForwardFailure=yes",
		"-R", address+":"+address, "--", "/usr/bin/python3", "-I", "-c", hold)
	cmd, err := sandboxCommand(context.Background(), argv)
	if err != nil {
		return nil, err
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		_ = out.Close()
		return nil, errors.New("sandbox could not start the session MCP tunnel")
	}
	t := &sshTunnel{cmd: cmd, input: input, output: out, done: make(chan struct{})}
	ready := make(chan bool, 1)
	go func() {
		var line [6]byte
		_, err := io.ReadFull(out, line[:])
		ready <- err == nil && string(line[:]) == "ready\n"
		_, _ = io.Copy(io.Discard, out)
		_ = cmd.Wait()
		close(t.done)
	}()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case ok := <-ready:
		if ok {
			return t, nil
		}
	case <-ctx.Done():
	}
	t.close()
	return nil, errors.New("sandbox could not establish the session MCP tunnel")
}
