// The sign-in terminal adapted from src/host/terminal-service.js (the read window
// a page's terminal reads) and core/local-agents/sign-in.js (startTerminal). See
// THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// terminalWindow bounds the output a terminal keeps for its reader.
const terminalWindow = 1 << 20

// Terminal is a CLI's sign-in screen in a pseudo-terminal, which the page shows
// and types into: for a CLI whose sign-in is an interactive screen.
type Terminal struct {
	master *os.File
	cmd    *exec.Cmd
	done   chan struct{}

	mu    sync.Mutex
	start int // the cursor of out[0]
	out   []byte
	wake  chan struct{}
	exit  *TerminalExit
	cols  int
	rows  int
}

// TerminalExit is how the terminal's program ended.
type TerminalExit struct {
	ExitCode *int    `json:"exitCode"`
	Signal   *string `json:"signal"`
}

// TerminalRead is one read of the terminal's output (terminal-service.js read):
// Data is base64 from Start to Cursor.
type TerminalRead struct {
	TerminalID string        `json:"terminalId"`
	Start      int           `json:"start"`
	Cursor     int           `json:"cursor"`
	Data       string        `json:"data"`
	Reset      bool          `json:"reset"`
	Exit       *TerminalExit `json:"exit"`
	Cols       int           `json:"cols"`
	Rows       int           `json:"rows"`
}

// StartTerminal runs a CLI's sign-in command in a pseudo-terminal, under the
// minimal environment with a terminal type.
func StartTerminal(def Definition, launch Launch, args []string, cols, rows int) (*Terminal, error) {
	bin := launch.Command
	if bin == "" {
		for _, name := range append([]string{def.Command}, def.Commands...) {
			if bin = FindExecutable(name); bin != "" {
				break
			}
		}
	}
	if bin == "" {
		return nil, coded(CodeMissing, def.Name+" is not installed")
	}
	extra := map[string]string{"TERM": "xterm-256color"}
	for key, value := range launch.Env {
		extra[key] = value
	}
	env, err := Environment(def.Kind, def.Env, extra, launch.Account)
	if err != nil {
		return nil, err
	}
	home := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = value
		}
	}
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}
	t := &Terminal{master: master, done: make(chan struct{}), wake: make(chan struct{}), cols: cols, rows: rows}
	_ = t.setSize(cols, rows)
	cmd := exec.Command(bin, append(append([]string{}, launch.Args...), args...)...)
	cmd.Env = env
	cmd.Dir = home
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, coded(CodeExit, def.Name+" could not start its sign-in: "+err.Error())
	}
	slave.Close()
	t.cmd = cmd
	go t.pump()
	return t, nil
}

func (t *Terminal) setSize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	return unix.IoctlSetWinsize(int(t.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
}

func (t *Terminal) pump() {
	buf := make([]byte, 32*1024)
	for {
		n, err := t.master.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.out = append(t.out, buf[:n]...)
			if over := len(t.out) - terminalWindow; over > 0 {
				t.out = append([]byte{}, t.out[over:]...)
				t.start += over
			}
			close(t.wake)
			t.wake = make(chan struct{})
			t.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	err := t.cmd.Wait()
	exit := &TerminalExit{}
	var status *exec.ExitError
	if errors.As(err, &status) {
		if ws, ok := status.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			name := ws.Signal().String()
			exit.Signal = &name
		} else {
			code := status.ExitCode()
			exit.ExitCode = &code
		}
	} else {
		code := 0
		exit.ExitCode = &code
	}
	t.mu.Lock()
	t.exit = exit
	close(t.wake)
	t.wake = make(chan struct{})
	t.mu.Unlock()
	close(t.done)
}

// Read returns the output after cursor, waiting up to wait for some.
func (t *Terminal) Read(ctx context.Context, id string, cursor int, wait time.Duration) TerminalRead {
	t.mu.Lock()
	end := t.start + len(t.out)
	if cursor >= end && t.exit == nil && wait > 0 {
		wake := t.wake
		t.mu.Unlock()
		select {
		case <-wake:
		case <-time.After(wait):
		case <-ctx.Done():
		}
		t.mu.Lock()
		end = t.start + len(t.out)
	}
	defer t.mu.Unlock()
	reset := cursor < t.start || cursor > end
	if reset {
		cursor = t.start
	}
	data := t.out[cursor-t.start:]
	return TerminalRead{TerminalID: id, Start: cursor, Cursor: end, Data: base64.StdEncoding.EncodeToString(data), Reset: reset,
		Exit: t.exit, Cols: t.cols, Rows: t.rows}
}

// Write types into the terminal.
func (t *Terminal) Write(data string) error {
	if t.Exited() {
		return errors.New("Terminal is not running")
	}
	_, err := t.master.Write([]byte(data))
	return err
}

// Resize changes the terminal's size.
func (t *Terminal) Resize(cols, rows int) error {
	if cols < 1 || cols > 500 || rows < 1 || rows > 250 {
		return errors.New("invalid terminal size")
	}
	t.mu.Lock()
	t.cols, t.rows = cols, rows
	t.mu.Unlock()
	return t.setSize(cols, rows)
}

// Exited reports a terminal whose program ended.
func (t *Terminal) Exited() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exit != nil
}

// Close ends the program and the terminal.
func (t *Terminal) Close() {
	if t.cmd != nil && t.cmd.Process != nil && !t.Exited() {
		_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-t.done:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	t.master.Close()
}
