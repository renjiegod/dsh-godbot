package tools

// bash (dsh-tool-bash). Every command is a job from the start, so it can be
// watched and stopped: a foreground call waits on it and returns its output; a
// call that waits past its timeout leaves it running as a background job and
// returns {kind:'promoted'}; a stopped turn kills it. run_in_background returns
// the job id at once. In a Bot's private chat a user steer ends the wait too:
// after a short grace the command moves to the background (core/steer.js). A
// command runs in a fresh `bash -c` in its workdir, confined by the session's
// sandbox mode when a runner is present, with the Bot's secrets as
// DSH_SECRET_<NAME>.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
)

// MaxOutputBytes is how much of each stream a foreground result keeps
// (dsh-bash-local maxOutputBytes); the full stream goes to a spill file.
const MaxOutputBytes = 64000

type bashArgs struct {
	Description        string   `json:"description"`
	Command            string   `json:"command"`
	TimeoutMS          *float64 `json:"timeoutMs"`
	Workdir            string   `json:"workdir"`
	RunInBackground    bool     `json:"run_in_background"`
	SandboxPermissions string   `json:"sandbox_permissions"`
	Justification      string   `json:"justification"`
}

// ShellResult is a bash call's structured value (the tool's output schema).
type ShellResult struct {
	Kind      string        `json:"kind"` // background, promoted or foreground
	Cwd       string        `json:"cwd"`
	JobID     string        `json:"jobId,omitempty"`
	TimeoutMS int64         `json:"timeoutMs,omitempty"`
	Output    *string       `json:"output,omitempty"`
	ExitCode  *int          `json:"exitCode,omitempty"`
	Signal    *string       `json:"signal,omitempty"`
	TimedOut  bool          `json:"timedOut,omitempty"`
	Aborted   bool          `json:"aborted,omitempty"`
	Stopped   string        `json:"stopped,omitempty"`
	Stdout    *StreamResult `json:"stdout,omitempty"`
	Stderr    *StreamResult `json:"stderr,omitempty"`
	Sandbox   *SandboxFacts `json:"sandbox,omitempty"`
}

// StreamResult is one stream of a finished command.
type StreamResult struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
	SpillPath string `json:"spillPath,omitempty"`
}

// SandboxFacts say how a command was confined.
type SandboxFacts struct {
	Mode        SandboxMode `json:"mode"`
	Denied      bool        `json:"denied"`
	Enforcement string      `json:"enforcement,omitempty"`
}

// process is one running command.
type process struct {
	cmd      *exec.Cmd
	mu       sync.Mutex
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	exitCode int
	signal   string
	stopped  string
	timedOut time.Duration // the deadline that killed it
	err      error
}

// streamWriter copies a stream into the job and the process's own buffer.
type streamWriter struct {
	p       *process
	h       *JobHandle
	channel string
}

func (w streamWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	if w.channel == "stderr" {
		w.p.stderr.Write(b)
	} else {
		w.p.stdout.Write(b)
	}
	w.p.mu.Unlock()
	w.h.Write(w.channel, string(b))
	return len(b), nil
}

func (s *Set) bash(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args bashArgs
	if err := decode(mustSchema("bash"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	if err := validateEscalation(args.SandboxPermissions, args.Justification); err != nil {
		return agent.ToolResult{}, err
	}
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	policy, err := s.policyOf(ctx, call.SessionID, info)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if args.SandboxPermissions != "" {
		approve := func(ctx context.Context, reason string) (Outcome, error) { return s.ask(ctx, call, reason) }
		mode, err := Escalate(ctx, SandboxMode(args.SandboxPermissions), policy.Mode, args.Justification, "command", approve)
		if err != nil {
			return agent.ToolResult{}, err
		}
		policy.Mode = mode
	}
	cwd := s.cwdOf(call.SessionID, info)
	workdir := args.Workdir
	if workdir == "" {
		workdir = cwd
	} else if !filepath.IsAbs(workdir) && cwd != "" {
		workdir = filepath.Join(cwd, workdir)
	}
	timeout := s.cfg.ShellTimeout
	if args.TimeoutMS != nil && *args.TimeoutMS > 0 {
		timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
	}
	timeout = min(timeout, 10*time.Minute)
	env := append(append([]string{}, s.cfg.Env()...), s.secretEnv(ctx, call.SessionID)...)
	var proc *process
	spec := JobSpec{Owner: call.SessionID, Kind: "bash", Label: args.Command, ToolCall: &JobToolCall{CallID: call.CallID, RootCallID: call.CallID},
		Append: call.Append, Watch: !args.RunInBackground, Start: func(h *JobHandle) (<-chan JobOutcome, func(string)) {
			proc = &process{}
			return s.spawn(proc, h, args.Command, workdir, env, policy)
		}}
	if ctx.Err() != nil {
		return agent.ToolResult{}, context.Cause(ctx)
	}
	// A steer counts from before the command starts.
	var steer <-chan struct{}
	if info.Private() && !args.RunInBackground {
		steer = s.steer.channel(call.SessionID)
		if s.steered(ctx, call.SessionID) {
			closed := make(chan struct{})
			close(closed)
			steer = closed
		}
	}
	id, err := s.jobs.Start(ctx, spec)
	if err != nil && errorCode(err) == CodeJobLimit && !args.RunInBackground {
		// A foreground command the registry refuses runs under the deadline kill
		// instead, as in a composition without jobs.
		return s.runUntracked(ctx, call, spec, func() *process { return proc }, workdir, timeout, policy)
	}
	if err != nil {
		return agent.ToolResult{}, err
	}
	if args.RunInBackground {
		value := ShellResult{Kind: "background", JobID: id, Cwd: workdir}
		return agent.ToolResult{Content: textBlocks("started background job " + id), Meta: mustJSON(value)}, nil
	}
	return s.waitForeground(ctx, call, steer, id, proc, workdir, timeout, policy)
}

// runUntracked runs a foreground command outside the registry: no job events,
// killed when its timeout passes or the turn stops.
func (s *Set) runUntracked(ctx context.Context, call agent.ToolCall, spec JobSpec, proc func() *process, cwd string,
	timeout time.Duration, policy SandboxPolicy) (agent.ToolResult, error) {
	private := NewJobs(JobsConfig{})
	spec.Append, spec.Watch = nil, true
	id, err := private.Start(ctx, spec)
	if err != nil {
		return agent.ToolResult{}, err
	}
	private.mu.Lock()
	entry := private.store[id]
	private.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	select {
	case <-entry.done:
	case <-ctx.Done():
		_, _ = private.Kill(id, "", "tool call aborted", false)
		<-entry.done
		return agent.ToolResult{}, context.Cause(ctx)
	case <-timer.C:
		timedOut = true
		_, _ = private.Kill(id, "", "", false)
		<-entry.done
	}
	p := proc()
	if timedOut {
		p.mu.Lock()
		p.stopped = ""
		p.timedOut = timeout
		p.mu.Unlock()
	}
	return s.foregroundResult(call, p, cwd, policy)
}

// spawn starts the command and reports its outcome once.
func (s *Set) spawn(proc *process, h *JobHandle, command, workdir string, env []string, policy SandboxPolicy) (<-chan JobOutcome, func(string)) {
	done := make(chan JobOutcome, 1)
	argv := s.cfg.Sandbox.Wrap(policy, []string{"bash", "-c", command})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = workdir
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = streamWriter{proc, h, "stdout"}
	cmd.Stderr = streamWriter{proc, h, "stderr"}
	proc.cmd = cmd
	if err := startGroup(cmd); err != nil {
		proc.err = err
		h.Write("stderr", "subprocess failed before reporting an outcome: "+err.Error()+"\n")
		done <- JobOutcome{Status: JobFailed, Detail: err.Error()}
		return done, func(string) {}
	}
	var once sync.Once
	exited := make(chan struct{})
	cancel := func(reason string) {
		once.Do(func() {
			proc.mu.Lock()
			if proc.stopped == "" {
				proc.stopped = reason
			}
			proc.mu.Unlock()
			signalGroup(cmd, false)
			go func() {
				select {
				case <-exited:
				case <-time.After(2 * time.Second):
					signalGroup(cmd, true)
				}
			}()
		})
	}
	go func() {
		err := cmd.Wait()
		close(exited)
		proc.mu.Lock()
		defer proc.mu.Unlock()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			proc.exitCode = 0
		case errors.As(err, &exitErr):
			proc.exitCode = exitErr.ExitCode()
			proc.signal = exitSignal(exitErr.ProcessState)
		default:
			proc.err = err
		}
		if proc.signal != "" {
			done <- JobOutcome{Status: JobKilled, Detail: "signal: " + proc.signal}
			return
		}
		if proc.err != nil {
			done <- JobOutcome{Status: JobFailed, Detail: proc.err.Error()}
			return
		}
		done <- JobOutcome{Status: JobCompleted, Detail: fmt.Sprintf("exit code: %d", proc.exitCode)}
	}()
	return done, cancel
}

// waitForeground waits on a foreground command until it ends, its timeout
// passes, the turn stops, or a steer moves it to the background.
func (s *Set) waitForeground(ctx context.Context, call agent.ToolCall, steer <-chan struct{}, id string, proc *process, cwd string,
	timeout time.Duration, policy SandboxPolicy) (agent.ToolResult, error) {
	started := s.cfg.Now()
	s.jobs.mu.Lock()
	entry := s.jobs.store[id]
	s.jobs.mu.Unlock()
	watching := true
	release := func() {
		if watching {
			watching = false
			s.jobs.unwatch(entry)
		}
	}
	defer release()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	promote := func(waited time.Duration) (agent.ToolResult, bool) {
		s.jobs.mu.Lock()
		live := entry.view.Status.live()
		if live {
			entry.watchers--
			watching = false
		}
		s.jobs.mu.Unlock()
		if !live {
			return agent.ToolResult{}, false
		}
		read, _ := s.jobs.Read(id, call.SessionID)
		output := read.Text
		value := ShellResult{Kind: "promoted", Cwd: cwd, JobID: id, TimeoutMS: waited.Milliseconds(), Output: &output}
		body := output
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		text := fmt.Sprintf("%s[still running after %dms; moved to background job %s]", body, value.TimeoutMS, id)
		return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(value)}, true
	}
	select {
	case <-entry.done:
	case <-ctx.Done():
		// The call is over, so the command goes with it.
		_, _ = s.jobs.Kill(id, call.SessionID, "tool call aborted", false)
		<-entry.done
		s.jobs.Remove(id, call.SessionID)
		return agent.ToolResult{}, context.Cause(ctx)
	case <-timer.C:
		if result, ok := promote(timeout); ok {
			return result, nil
		}
	case <-steer:
		grace := time.NewTimer(s.cfg.SteerGrace)
		select {
		case <-entry.done:
		case <-ctx.Done():
			grace.Stop()
			_, _ = s.jobs.Kill(id, call.SessionID, "tool call aborted", false)
			<-entry.done
			s.jobs.Remove(id, call.SessionID)
			return agent.ToolResult{}, context.Cause(ctx)
		case <-grace.C:
			if result, ok := promote(s.cfg.Now().Sub(started)); ok {
				return result, nil
			}
		}
		grace.Stop()
	}
	<-entry.done
	release()
	s.jobs.Remove(id, call.SessionID)
	return s.foregroundResult(call, proc, cwd, policy)
}

// foregroundResult renders a finished command (renderResult).
func (s *Set) foregroundResult(call agent.ToolCall, proc *process, cwd string, policy SandboxPolicy) (agent.ToolResult, error) {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if proc.err != nil && proc.cmd != nil && proc.cmd.Process == nil {
		return agent.ToolResult{}, fmt.Errorf("bash could not start: %w", proc.err)
	}
	stdout := s.stream(call, "stdout", proc.stdout.Bytes())
	stderr := s.stream(call, "stderr", proc.stderr.Bytes())
	value := ShellResult{Kind: "foreground", Cwd: cwd, Stdout: &stdout, Stderr: &stderr, Stopped: proc.stopped, TimedOut: proc.timedOut > 0}
	if proc.timedOut > 0 {
		value.TimeoutMS = proc.timedOut.Milliseconds()
	}
	if proc.signal != "" {
		signal := proc.signal
		value.Signal = &signal
	} else {
		code := proc.exitCode
		value.ExitCode = &code
	}
	var markers []string
	if policy.Mode != DangerFullAccess && s.cfg.Sandbox.Name != "" {
		denied := proc.exitCode != 0 && strings.Contains(strings.ToLower(proc.stderr.String()), s.cfg.Sandbox.DeniedSignature())
		value.Sandbox = &SandboxFacts{Mode: policy.Mode, Denied: denied, Enforcement: s.cfg.Sandbox.Enforcement()}
		if denied {
			markers = append(markers, sandboxDenialMarker(policy.Mode), escalationHint("command"))
		}
	}
	body := streamText(stdout)
	if text := streamText(stderr); text != "" {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += "[stderr]\n" + text
	}
	if body == "" {
		body = "(no output)"
	}
	if proc.timedOut > 0 {
		markers = append(markers, fmt.Sprintf("[timed out after %dms]", proc.timedOut.Milliseconds()))
	}
	if proc.stopped != "" {
		markers = append(markers, "[stopped: "+proc.stopped+"]")
	}
	if proc.signal != "" {
		markers = append(markers, "[killed by signal: "+proc.signal+"]")
	} else if proc.exitCode != 0 {
		markers = append(markers, fmt.Sprintf("[exit code: %d]", proc.exitCode))
	}
	if len(markers) > 0 {
		if !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += strings.Join(markers, "\n")
	}
	return agent.ToolResult{Content: textBlocks(body), Meta: mustJSON(value)}, nil
}

// stream keeps a stream's tail and spills the whole of a long one.
func (s *Set) stream(call agent.ToolCall, channel string, raw []byte) StreamResult {
	if len(raw) <= MaxOutputBytes {
		return StreamResult{Text: string(raw)}
	}
	out := StreamResult{Truncated: true}
	tail := raw[len(raw)-MaxOutputBytes:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	out.Text = string(tail)
	if err := os.MkdirAll(s.cfg.SpillDir, 0o700); err == nil {
		path := filepath.Join(s.cfg.SpillDir, fmt.Sprintf("%s-%s.%s.txt", call.SessionID, call.CallID, channel))
		if err := os.WriteFile(path, raw, 0o600); err == nil {
			out.SpillPath = path
		}
	}
	return out
}

func streamText(stream StreamResult) string {
	if !stream.Truncated {
		return stream.Text
	}
	path := stream.SpillPath
	if path == "" {
		path = "(unavailable)"
	}
	return stream.Text + "\n[output truncated; full output: " + path + "]"
}

var _ io.Writer = streamWriter{}
