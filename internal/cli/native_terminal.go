// A Bot's native terminal, adapted from Godbot 0.2.71 src/host/terminal-service.js.
// See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	nativeReadMax    = 64 * 1024
	nativeWaitMax    = 5 * time.Second
	nativeInputMax   = 256 * 1024
	folderTrustFor   = 30 * time.Second
	folderTrustFirst = 700 * time.Millisecond
	folderTrustNext  = 100 * time.Millisecond
)

// deviceReply is what xterm answers on its own (device attributes, cursor
// position): input that does not give the user the prompt.
var deviceReply = regexp.MustCompile(`^(?:\x1b\[(?:[?>][\d;]*c|\??\d+;\d+R))+$`)

// DeviceReply reports terminal input that only answers a query of the program.
func DeviceReply(data string) bool { return deviceReply.MatchString(data) }

// NativeTerminalOptions is how a native terminal starts: the CLI's own program in
// the Bot's folder, under the environment the host built.
type NativeTerminalOptions struct {
	Path string
	Args []string
	Dir  string
	Env  []string
	Cols int
	Rows int
	// TrustFolder answers Claude Code's folder trust prompt for this folder: the
	// owner opened the Bot's own folder (claude-folder-trust.js).
	TrustFolder string
	// OnExit runs once when the program has ended.
	OnExit func()
}

// NativeTerminal is a CLI running in a pseudo-terminal a page shows and types
// into (terminal-service.js TerminalService): an output window the page reads by
// byte cursor, and the screen the host reads back.
type NativeTerminal struct {
	master *os.File
	cmd    *exec.Cmd
	done   chan struct{}
	input  sync.Mutex // input and resizing, one at a time

	mu      sync.Mutex
	start   int
	out     []byte
	wake    chan struct{}
	exit    *TerminalExit
	closing bool
	cols    int
	rows    int
	screen  *Screen
	trust   *folderTrust
	onExit  func()
	ended   sync.Once
	closed  sync.Once
}

type folderTrust struct {
	cwd        string
	deadline   time.Time
	pending    string
	selectSent bool
	timer      *time.Timer
}

// TerminalInfo is a terminal's state (terminal-service.js info).
type TerminalInfo struct {
	Cols    int           `json:"cols"`
	Rows    int           `json:"rows"`
	Cursor  int           `json:"cursor"`
	Exit    *TerminalExit `json:"exit"`
	Closing bool          `json:"closing"`
}

// StartNativeTerminal runs a program in a pseudo-terminal.
func StartNativeTerminal(o NativeTerminalOptions) (*NativeTerminal, error) {
	if o.Cols < 1 || o.Cols > 512 || o.Rows < 1 || o.Rows > 256 {
		return nil, errors.New("invalid terminal dimensions")
	}
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}
	t := &NativeTerminal{master: master, done: make(chan struct{}), wake: make(chan struct{}), cols: o.Cols, rows: o.Rows,
		screen: NewScreen(o.Cols, o.Rows), onExit: o.OnExit}
	_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(o.Cols), Row: uint16(o.Rows)})
	if o.TrustFolder != "" {
		t.trust = &folderTrust{cwd: o.TrustFolder, deadline: time.Now().Add(folderTrustFor)}
	}
	cmd := exec.Command(o.Path, o.Args...)
	cmd.Env = o.Env
	cmd.Dir = o.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	slave.Close()
	t.cmd = cmd
	go t.pump()
	return t, nil
}

func (t *NativeTerminal) pump() {
	buf := make([]byte, 32*1024)
	for {
		n, err := t.master.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.screen.Write(buf[:n])
			t.out = append(t.out, buf[:n]...)
			if over := len(t.out) - terminalWindow; over > 0 {
				t.out = append([]byte{}, t.out[over:]...)
				t.start += over
			}
			t.checkTrustLocked()
			t.wakeLocked()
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
			name := signalName(ws.Signal())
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
	t.stopTrustLocked()
	t.wakeLocked()
	t.mu.Unlock()
	close(t.done)
	if t.onExit != nil {
		t.ended.Do(t.onExit)
	}
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGINT:
		return "SIGINT"
	}
	return sig.String()
}

func (t *NativeTerminal) wakeLocked() {
	close(t.wake)
	t.wake = make(chan struct{})
}

// checkTrustLocked answers the folder trust prompt as it is drawn: the down key
// once "No, exit" is chosen, Return once "Yes" is, each after the screen held
// still for a moment (Claude can paint the menu before its keys work).
func (t *NativeTerminal) checkTrustLocked() {
	trust := t.trust
	if trust == nil {
		return
	}
	if t.closing || time.Now().After(trust.deadline) {
		t.stopTrustLocked()
		return
	}
	action := FolderTrustAction(t.screen.Lines(), trust.cwd)
	if action == "stop" {
		t.stopTrustLocked()
		return
	}
	if action == trust.pending {
		return
	}
	if trust.timer != nil {
		trust.timer.Stop()
	}
	trust.pending = action
	if action == "" || (action == "select" && trust.selectSent) {
		return
	}
	delay := folderTrustFirst
	if trust.selectSent {
		delay = folderTrustNext
	}
	trust.timer = time.AfterFunc(delay, func() { t.answerTrust(trust, action) })
}

func (t *NativeTerminal) answerTrust(trust *folderTrust, action string) {
	t.input.Lock()
	defer t.input.Unlock()
	t.mu.Lock()
	if t.trust != trust || trust.pending != action || t.closing || t.exit != nil {
		t.mu.Unlock()
		return
	}
	if FolderTrustAction(t.screen.Lines(), trust.cwd) != action {
		t.checkTrustLocked()
		t.mu.Unlock()
		return
	}
	key := "\r"
	if action == "select" {
		trust.selectSent = true
		key = "\x1b[B"
	} else {
		t.stopTrustLocked()
	}
	t.mu.Unlock()
	if _, err := t.master.Write([]byte(key)); err != nil {
		t.mu.Lock()
		t.stopTrustLocked()
		t.mu.Unlock()
	}
}

func (t *NativeTerminal) stopTrustLocked() {
	if t.trust != nil && t.trust.timer != nil {
		t.trust.timer.Stop()
	}
	t.trust = nil
}

// Info is the terminal's size, output cursor and how it ended.
func (t *NativeTerminal) Info() TerminalInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TerminalInfo{Cols: t.cols, Rows: t.rows, Cursor: t.start + len(t.out), Exit: t.exit, Closing: t.closing}
}

// Read returns up to 64 KiB of output after cursor, waiting up to wait (at most
// 5 s) for some. A cursor outside the window starts the reader over from the
// oldest output it still has (Reset).
func (t *NativeTerminal) Read(ctx context.Context, id string, cursor int, wait time.Duration) (TerminalRead, error) {
	return t.read(ctx, id, cursor, wait, nativeReadMax, false)
}

// ReadMachine preserves raw terminal bytes, as the computer relay's client
// handles UTF-8 boundaries in its decoder.
func (t *NativeTerminal) ReadMachine(ctx context.Context, cursor int, wait time.Duration) (TerminalRead, error) {
	return t.read(ctx, "", cursor, wait, 32*1024, true)
}

func (t *NativeTerminal) read(ctx context.Context, id string, cursor int, wait time.Duration, limit int, raw bool) (TerminalRead, error) {
	if cursor < 0 || wait < 0 {
		return TerminalRead{}, errors.New("invalid terminal output cursor")
	}
	t.mu.Lock()
	end := t.start + len(t.out)
	if cursor == end && t.exit == nil && !t.closing && wait > 0 {
		wake := t.wake
		t.mu.Unlock()
		select {
		case <-wake:
		case <-time.After(min(wait, nativeWaitMax)):
		case <-ctx.Done():
		}
		t.mu.Lock()
		end = t.start + len(t.out)
	}
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return TerminalRead{}, err
	}
	reset := cursor < t.start || cursor > end
	if reset {
		cursor = t.start
	}
	stop := min(end, cursor+limit)
	// A read cut short never splits a UTF-8 character.
	for !raw && stop < end && stop > cursor+1 && !utf8.RuneStart(t.out[stop-t.start]) {
		stop--
	}
	data := t.out[cursor-t.start : stop-t.start]
	read := TerminalRead{TerminalID: id, Start: cursor, Cursor: stop, Data: base64.StdEncoding.EncodeToString(data), Reset: reset,
		Cols: t.cols, Rows: t.rows}
	if stop == end {
		read.Exit = t.exit
	}
	return read, nil
}

// Write types into the terminal. Input other than xterm's own answers gives the
// user the prompt: the host stops answering the folder trust prompt.
func (t *NativeTerminal) Write(data string) error {
	if len(data) > nativeInputMax {
		return errors.New("invalid terminal input")
	}
	if data != "" && !DeviceReply(data) {
		t.mu.Lock()
		t.stopTrustLocked()
		t.mu.Unlock()
	}
	t.input.Lock()
	defer t.input.Unlock()
	if !t.running() {
		return errors.New("terminal is not running")
	}
	_, err := t.master.Write([]byte(data))
	return err
}

func (t *NativeTerminal) running() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exit == nil && !t.closing
}

// Resize changes the terminal's size.
func (t *NativeTerminal) Resize(cols, rows int) error {
	if cols < 1 || cols > 512 || rows < 1 || rows > 256 {
		return errors.New("invalid terminal dimensions")
	}
	t.input.Lock()
	defer t.input.Unlock()
	if !t.running() {
		return errors.New("terminal is not running")
	}
	t.mu.Lock()
	same := t.cols == cols && t.rows == rows
	t.mu.Unlock()
	if same {
		return nil
	}
	if err := unix.IoctlSetWinsize(int(t.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)}); err != nil {
		return err
	}
	t.mu.Lock()
	t.cols, t.rows = cols, rows
	t.screen.Resize(cols, rows)
	t.wakeLocked()
	t.mu.Unlock()
	return nil
}

// Exited reports a terminal whose program ended.
func (t *NativeTerminal) Exited() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exit != nil
}

// Close ends the program (its whole process group) and the terminal, and waits
// for it to have ended.
func (t *NativeTerminal) Close() {
	t.closed.Do(t.close)
}

func (t *NativeTerminal) close() {
	t.mu.Lock()
	t.closing = true
	t.stopTrustLocked()
	t.wakeLocked()
	t.mu.Unlock()
	if t.cmd != nil && t.cmd.Process != nil {
		pid := t.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-t.done:
		case <-time.After(time.Second):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			select {
			case <-t.done:
			case <-time.After(5 * time.Second):
			}
		}
	}
	t.master.Close()
}

// Done is closed once the program has ended.
func (t *NativeTerminal) Done() <-chan struct{} { return t.done }
