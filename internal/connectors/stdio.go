package connectors

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// sensitiveEnv is dsh-subprocess's SENSITIVE_ENV_PATTERN: credential-shaped names
// never reach a server process from the host's environment.
var sensitiveEnv = regexp.MustCompile(`(?i)KEY|PASSWORD|SECRET|TOKEN`)

// ScrubbedEnv is the host's environment as a stdio server starts with it
// (dsh-subprocess scrubbedParentEnv): credential-shaped names, DSH_* and the
// host's own GODBOT_* settings dropped.
func ScrubbedEnv(environ []string) map[string]string {
	env := map[string]string{}
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || sensitiveEnv.MatchString(key) {
			continue
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "DSH_") || strings.HasPrefix(upper, "GODBOT_") {
			continue
		}
		env[key] = value
	}
	return env
}

// Stdio runs a server as a child process speaking newline-delimited JSON-RPC.
type Stdio struct {
	Command string
	Args    []string
	// Env is the whole environment of the process (ScrubbedEnv plus the
	// connector's own variables).
	Env map[string]string
	Dir string
	// CloseTimeout bounds the shutdown (5 s).
	CloseTimeout time.Duration

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  *tail
	exited  chan struct{}
	closing bool
}

// tail keeps the last bytes a process wrote to stderr, for the failure reason.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

func (s *Stdio) Start(_ context.Context, receive func(json.RawMessage), closed func(error)) error {
	if strings.TrimSpace(s.Command) == "" {
		return errors.New("the connector has no command")
	}
	cmd := exec.Command(s.Command, s.Args...)
	env := make([]string, 0, len(s.Env))
	for key, value := range s.Env {
		env = append(env, key+"="+value)
	}
	cmd.Env = env
	cmd.Dir = s.Dir
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	s.stderr = &tail{}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		var pathErr *exec.Error
		if errors.As(err, &pathErr) || errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("spawn %s ENOENT", s.Command)
		}
		return err
	}
	s.mu.Lock()
	s.cmd, s.stdin, s.exited = cmd, stdin, make(chan struct{})
	s.mu.Unlock()
	go func() {
		reader := bufio.NewReaderSize(stdout, 64<<10)
		for {
			line, err := reader.ReadBytes('\n')
			if text := strings.TrimSpace(string(line)); text != "" {
				receive(json.RawMessage(text))
			}
			if err != nil {
				break
			}
		}
		waitErr := cmd.Wait()
		close(s.exited)
		s.mu.Lock()
		closing := s.closing
		s.mu.Unlock()
		if closing {
			closed(nil)
			return
		}
		reason := "the server process exited"
		if waitErr != nil {
			reason += ": " + waitErr.Error()
		}
		if detail := s.stderr.String(); detail != "" {
			reason += ": " + lastLine(detail)
		}
		closed(errors.New(reason))
	}()
	return nil
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return clipText(strings.TrimSpace(lines[len(lines)-1]), 300)
}

func (s *Stdio) Send(_ context.Context, message json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stdin == nil || s.closing {
		return ErrClosed
	}
	compact := strings.ReplaceAll(strings.ReplaceAll(string(message), "\n", " "), "\r", " ")
	if _, err := io.WriteString(s.stdin, compact+"\n"); err != nil {
		return fmt.Errorf("%w: %s", ErrClosed, err)
	}
	return nil
}

func (s *Stdio) Initialized(context.Context, string) {}

// Close ends the process: stdin closes first, then the process group is
// signalled, then killed.
func (s *Stdio) Close() error {
	s.mu.Lock()
	if s.closing || s.cmd == nil {
		s.closing = true
		s.mu.Unlock()
		return nil
	}
	s.closing = true
	cmd, stdin, exited := s.cmd, s.stdin, s.exited
	s.mu.Unlock()
	_ = stdin.Close()
	limit := s.CloseTimeout
	if limit <= 0 {
		limit = 5 * time.Second
	}
	select {
	case <-exited:
		return nil
	case <-time.After(limit / 2):
	}
	signalGroup(cmd, false)
	select {
	case <-exited:
		return nil
	case <-time.After(limit / 2):
	}
	signalGroup(cmd, true)
	<-exited
	return nil
}

func clipText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}
