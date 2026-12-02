// Process groups and their cleanup are patterned on LoopForge's
// internal/runtime/process.go and internal/procwatch (MIT, Copyright (C) 2026
// Tencent, commit d458451); the descendant tracking follows
// src/drivers/external/owned-process.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// procSpec is a CLI to start.
type procSpec struct {
	Path string
	Args []string
	Env  []string
	Dir  string
	// Guest stderr can contain credentials or login URLs.
	DiscardStderr bool
	// SignalFirst stops the process with a signal while its input is still open
	// (the Codex app-server, codex.js close): it settles what it runs on SIGTERM,
	// where an input closed first ends it before it can.
	SignalFirst bool
}

// process is one CLI process in a process group of its own, so its shell commands
// stay apart from the host and from other CLIs, and stopping it reaches every
// process it started.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *os.File
	stderr *tailBuffer
	pid    int
	done   chan struct{} // closed once the process has exited and been reaped
	state  *os.ProcessState

	writeMu sync.Mutex

	mu          sync.Mutex
	descendants map[int]string // pid -> start time of every process seen in the tree
	released    bool           // the group is gone; its number may be reused
	killed      bool
	stopping    chan struct{}
	stopErr     error
	signalFirst bool
}

// errInputClosed is a write to a CLI that no longer reads its input.
var errInputClosed = errors.New("the agent's input is closed")

func startProcess(spec procSpec) (*process, error) {
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// The output pipes are the process's own files: Wait does not close them
	// under a reader that has not drained them yet.
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		if errors.Is(err, syscall.E2BIG) {
			err = fmt.Errorf("%w (a single argument exceeds the kernel limit)", err)
		}
		return nil, err
	}
	outW.Close()
	errW.Close()
	p := &process{cmd: cmd, stdin: stdin, stdout: outR, stderr: &tailBuffer{limit: 4000}, pid: cmd.Process.Pid, signalFirst: spec.SignalFirst,
		done: make(chan struct{}), descendants: map[int]string{}}
	go func() {
		var output io.Writer = p.stderr
		if spec.DiscardStderr {
			output = io.Discard
		}
		_, _ = io.Copy(output, errR)
		errR.Close()
	}()
	go func() {
		_ = cmd.Wait()
		p.mu.Lock()
		p.state = cmd.ProcessState
		p.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

// lines calls fn with each non-empty stdout line until the output ends. Output a
// descendant keeps open is cut off a moment after the process itself exits.
func (p *process) lines(fn func([]byte)) {
	go func() {
		<-p.done
		time.Sleep(time.Second)
		p.stdout.Close()
	}()
	reader := bufio.NewReaderSize(p.stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			fn(trimmed)
		}
		if err != nil {
			return
		}
	}
}

// write sends one line to the CLI's stdin.
func (p *process) write(line []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	select {
	case <-p.done:
		return errInputClosed
	default:
	}
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("%w: %v", errInputClosed, err)
	}
	return nil
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// exitText describes how the process ended, with the tail of what it said on
// stderr, which is where a CLI that cannot start says why.
func (p *process) exitText(name string) string {
	p.mu.Lock()
	state := p.state
	p.mu.Unlock()
	how := "exited"
	if state != nil {
		if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			how = "exited on " + status.Signal().String()
		} else {
			how = fmt.Sprintf("exited with code %d", state.ExitCode())
		}
	}
	text := name + " " + how
	if tail := p.stderr.lastLines(5); tail != "" {
		text += ": " + tail
	}
	return text
}

// remember records the processes of the tree now, so a descendant that moves to a
// process group of its own is still found once its parent has gone.
func (p *process) remember() {
	p.mu.Lock()
	stopping := p.stopping != nil
	p.mu.Unlock()
	if !stopping {
		_, _ = p.snapshot()
	}
}

// stop ends the process and everything it started, and confirms they are gone:
// SIGTERM first (SIGKILL when force), SIGKILL after a moment. Concurrent calls
// share one stop.
func (p *process) stop(force bool) error {
	p.mu.Lock()
	if force {
		p.killed = true
	}
	if p.released {
		p.mu.Unlock()
		return nil
	}
	if p.stopping != nil {
		ch := p.stopping
		p.mu.Unlock()
		<-ch
		p.mu.Lock()
		err := p.stopErr
		p.mu.Unlock()
		return err
	}
	ch := make(chan struct{})
	p.stopping = ch
	killed := p.killed
	p.mu.Unlock()
	if !p.signalFirst || killed {
		_ = p.stdin.Close()
	}
	err := p.stopTree(killed)
	if err != nil {
		err = p.stopTree(true)
	}
	_ = p.stdin.Close()
	p.mu.Lock()
	p.stopErr = err
	if err == nil {
		p.released = true
	}
	p.mu.Unlock()
	close(ch)
	return err
}

func (p *process) stopTree(force bool) error {
	limit := time.Second
	if force {
		limit = 3 * time.Second
	}
	until := time.Now().Add(limit)
	for {
		live, err := p.snapshot()
		if err != nil {
			// Without ps the group signal still reaches the tree.
			sig := syscall.SIGTERM
			if force {
				sig = syscall.SIGKILL
			}
			_ = syscall.Kill(-p.pid, sig)
			select {
			case <-p.done:
				return nil
			case <-time.After(limit):
				_ = syscall.Kill(-p.pid, syscall.SIGKILL)
				<-p.done
				return nil
			}
		}
		if len(live) == 0 {
			return nil
		}
		sig := syscall.SIGTERM
		if force {
			sig = syscall.SIGKILL
		}
		inGroup := false
		for _, row := range live {
			if row.group == p.pid {
				inGroup = true
				break
			}
		}
		// macOS sometimes refuses a group signal while the CLI exits; every process
		// found must still disappear below.
		groupSignalled := inGroup && syscall.Kill(-p.pid, sig) == nil
		for _, row := range live {
			if !groupSignalled || row.group != p.pid {
				_ = syscall.Kill(row.pid, sig)
			}
		}
		if time.Now().After(until) {
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	live, err := p.snapshot()
	if err == nil && len(live) == 0 {
		return nil
	}
	return errors.New("could not confirm the exit of the agent's process tree")
}

type psRow struct {
	pid, parent, group int
	birth              string
}

// snapshot lists the processes of the tree: the group, the root while it runs,
// processes seen before (same pid and start time), and their descendants, which
// may have started sessions or groups of their own. Only ids and start times are
// read: command lines may carry credentials.
func (p *process) snapshot() ([]psRow, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,lstart=").Output()
	if err != nil {
		return nil, err
	}
	var rows []psRow
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || strings.Contains(fields[3], "Z") {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		parent, err2 := strconv.Atoi(fields[1])
		group, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		rows = append(rows, psRow{pid: pid, parent: parent, group: group, birth: strings.Join(fields[4:], " ")})
	}
	rootAlive := !p.exited()
	p.mu.Lock()
	defer p.mu.Unlock()
	members := map[int]bool{}
	for _, row := range rows {
		if row.group == p.pid || (rootAlive && row.pid == p.pid) || p.descendants[row.pid] == row.birth {
			members[row.pid] = true
		}
	}
	for last := -1; last != len(members); {
		last = len(members)
		for _, row := range rows {
			if members[row.parent] {
				members[row.pid] = true
			}
		}
	}
	var live []psRow
	for _, row := range rows {
		if members[row.pid] && row.pid != os.Getpid() {
			live = append(live, row)
			p.descendants[row.pid] = row.birth
		}
	}
	return live, nil
}

// tailBuffer keeps the end of a stream.
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > t.limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.limit:]...)
	}
	return len(b), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailBuffer) lastLines(n int) string {
	lines := strings.Split(strings.TrimSpace(t.String()), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, " "))
}
