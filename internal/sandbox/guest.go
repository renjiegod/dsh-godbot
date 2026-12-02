package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/mattn/go-isatty"
	godbot "github.com/renjiegod/godbot"
)

type Identity struct {
	Status string `json:"status"`
	Email  string `json:"email"`
}

func LoginArgs(kind string) []string {
	switch kind {
	case "antigravity":
		return []string{"acp", "--login"}
	case "claude":
		return []string{"auth", "login"}
	case "codex":
		return []string{"login", "--device-auth"}
	default:
		return nil
	}
}

func (a Account) CheckIdentity(ctx context.Context, kind string, scope LimaScope) Identity {
	unavailable := Identity{Status: "unavailable"}
	if len(a.Workspaces) == 0 {
		return unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 165*time.Second)
	defer cancel()
	guest, err := a.guest(kind, a.Workspaces[0].HostPath)
	if err != nil || guest.begin(ctx, scope) != nil {
		return unavailable
	}
	output, err := guest.run(ctx, 45*time.Second, "identity", kind, godbot.SandboxAccountProbe)
	var identity Identity
	if releaseErr := guest.use.release(); releaseErr != nil || err != nil || json.Unmarshal(output, &identity) != nil {
		return unavailable
	}
	switch identity.Status {
	case "signed-out", "unavailable":
		identity.Email = ""
	case "signed-in":
		if !validEmail(identity.Email) {
			identity.Email = ""
		}
	default:
		return unavailable
	}
	return identity
}

// CheckUsage runs the same packaged read-only quota probe inside the provider's
// registered account and verifies the guest identity and workspace first.
func (a Account) CheckUsage(ctx context.Context, kind string, scope LimaScope) (json.RawMessage, error) {
	sources := godbot.ProviderUsageSources(kind)
	if len(sources) == 0 || len(a.Workspaces) == 0 {
		return nil, errors.New("sandbox provider quota is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 165*time.Second)
	defer cancel()
	guest, err := a.guest(kind, a.Workspaces[0].HostPath)
	if err != nil {
		return nil, err
	}
	if err := guest.begin(ctx, scope); err != nil {
		return nil, err
	}
	raw, err := guest.run(ctx, 45*time.Second, "usage", append([]string{kind}, sources...)...)
	if err := errors.Join(err, guest.use.release()); err != nil {
		return nil, err
	}
	return raw, nil
}

func validEmail(email string) bool {
	local, domain, ok := strings.Cut(email, "@")
	return ok && local != "" && strings.Contains(domain, ".") && len(email) <= 254 &&
		!strings.ContainsFunc(email, func(r rune) bool {
			return unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune("<>", r)
		}) && !strings.Contains(domain, "@")
}

// Login runs one provider's own sign-in inside the pinned guest with a local TTY.
func Login(ctx context.Context, id, kind string, input *os.File, output *os.File, stderr io.Writer) error {
	if !isatty.IsTerminal(input.Fd()) || !isatty.IsTerminal(output.Fd()) {
		return errors.New("open the login command in an interactive terminal")
	}
	if Reserved(id) {
		return errors.New("managed sandbox login is unavailable")
	}
	account, err := Read(id)
	if err != nil {
		return errors.New("sandbox account is unavailable")
	}
	guest, err := account.guest(kind, account.Workspaces[0].HostPath)
	if err != nil {
		return err
	}
	if err := guest.prepare(ctx, LimaScope{}); err != nil {
		return err
	}
	unit := "godbot-agent-" + uuid.NewString() + ".service"
	cmd, err := guest.command(ctx, "-tt", "terminal", append([]string{unit}, LoginArgs(kind)...))
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, output, stderr
	err = cmd.Run()
	// Try the guest's explicit cleanup even after SIGINT/SIGTERM closed SSH.
	if _, stopErr := guest.run(context.WithoutCancel(ctx), 25*time.Second, "stop", unit); stopErr != nil {
		return errors.New("could not verify sandbox login cleanup")
	}
	if err != nil {
		return errors.New("sandbox provider login did not complete")
	}
	return nil
}

type guest struct {
	account Account
	binding Binding
	spec    string
	use     *limaUse
}

func (a Account) guest(kind, cwd string) (guest, error) {
	selection, err := a.Select(kind, cwd)
	if err != nil {
		return guest{}, err
	}
	raw, err := json.Marshal(map[string]any{
		"machineId": a.MachineID, "uid": a.UID, "guestPath": selection.Workspace.GuestPath, "guestCwd": selection.GuestCwd,
		"filesystem": selection.Workspace.Filesystem, "source": selection.Workspace.Source, "readOnly": selection.Workspace.ReadOnly,
		"program": a.Programs[kind],
	})
	return guest{account: a, binding: selection.Binding, spec: string(raw)}, err
}

func (g *guest) begin(ctx context.Context, scope LimaScope) error {
	if Reserved(g.account.ID) {
		var err error
		g.use, err = scope.acquire(ctx, hostLimaProbe(), g.account)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd, err := sandboxCommand(ctx, g.account.Start)
	if err != nil {
		return err
	}
	if err := cmd.Run(); err != nil {
		return errors.New("could not start or unlock sandbox guest")
	}
	return nil
}

func (g *guest) prepare(ctx context.Context, scope LimaScope) error {
	if err := g.begin(ctx, scope); err != nil {
		return err
	}
	output, err := g.run(ctx, 30*time.Second, "check")
	if err != nil || string(output) != "ready" {
		return errors.New("sandbox guest identity or workspace verification failed")
	}
	return nil
}

func (g guest) command(ctx context.Context, tty, action string, args []string) (*exec.Cmd, error) {
	if Reserved(g.account.ID) && g.use == nil {
		return nil, errors.New("managed Lima execution requires a controller lease")
	}
	argv := append(append([]string{}, g.account.SSH...), tty, "--", "/usr/bin/python3", "-I", "-c",
		godbot.SandboxGuestProgram, action, g.spec)
	return sandboxCommand(ctx, append(argv, args...))
}

func (g guest) run(ctx context.Context, timeout time.Duration, action string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := g.command(ctx, "-T", action, args)
	if err != nil {
		return nil, err
	}
	out := &limitedOutput{max: 256 << 10}
	cmd.Stdout = out
	if cmd.Run() != nil {
		// The launcher or provider stderr may contain credentials.
		return nil, fmt.Errorf("sandbox guest %s failed", action)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

func sandboxCommand(ctx context.Context, argv []string) (*exec.Cmd, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox launcher is missing")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin", "LANG=C.UTF-8", "TERM=xterm-256color"}
	cmd.Dir = "/"
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

type limitedOutput struct {
	bytes.Buffer
	max int
}

func (l *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > l.max-l.Len() {
		return 0, errors.New("sandbox guest output limit exceeded")
	}
	return l.Buffer.Write(p)
}
