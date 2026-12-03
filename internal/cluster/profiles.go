package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Profiles are approved by the operator on the worker. Titles, criteria and
// other coordinator input are never used as arguments, environment or paths.
type Profile struct {
	BotID  string `json:"botId,omitempty"`
	runBot RunBot

	Artifacts      []string `json:"artifacts,omitempty"`
	GitSource      bool     `json:"gitSource,omitempty"`
	Argv           []string `json:"argv"`
	Workdir        string   `json:"workdir"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
}
type Profiles map[string]Profile

var validCapability = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func ReadProfiles(path string) (Profiles, error) {
	if path == "" {
		return Profiles{}, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var p Profiles
	dec := json.NewDecoder(file)
	dec.DisallowUnknownFields()
	if err = dec.Decode(&p); err != nil {
		return nil, err
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return nil, errors.New("invalid trailing data in cluster profiles")
	}
	if len(p) > 31 {
		return nil, errors.New("worker supports up to 31 local profiles")
	}
	for name, profile := range p {
		if len(profile.Artifacts) > 8 {
			return nil, fmt.Errorf("profile %q declares more than 8 artifacts", name)
		}
		seen := map[string]bool{}
		for _, a := range profile.Artifacts {
			if !validArtifactName(a) || seen[a] {
				return nil, fmt.Errorf("profile %q has an invalid or repeated artifact path", name)
			}
			seen[a] = true
		}
		if !validCapability.MatchString(name) || name == "system.info" || profile.TimeoutSeconds < 0 || profile.TimeoutSeconds > 86400 {
			return nil, fmt.Errorf("invalid worker capability or time limit for %q", name)
		}
		if profile.BotID != "" {
			if strings.TrimSpace(profile.BotID) != profile.BotID || len(profile.BotID) > 180 || len(profile.Argv) > 0 || profile.Workdir != "" || len(profile.Artifacts) > 0 || profile.GitSource {
				return nil, fmt.Errorf("the Bot profile %q selects one local botId and an optional timeout", name)
			}
		} else if len(profile.Argv) == 0 || !filepath.IsAbs(profile.Argv[0]) || !filepath.IsAbs(profile.Workdir) {
			return nil, fmt.Errorf("profile %q requires an absolute executable and working directory", name)
		}
	}
	return p, nil
}

type outputBuffer struct{ buf bytes.Buffer }

func (b *outputBuffer) Write(p []byte) (int, error) {
	const max = 1800
	n := len(p)
	if remaining := max - b.buf.Len(); remaining > 0 {
		b.buf.Write(p[:min(remaining, n)])
	}
	return n, nil
}

func localEnvironment() []string {
	env := []string{}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type outcome struct {
	state, summary string
	artifacts      []artifact
}

func (p Profile) deadline(parent context.Context) (context.Context, context.CancelFunc) {
	seconds := p.TimeoutSeconds
	if seconds == 0 {
		seconds = 600
	}
	return context.WithTimeout(parent, time.Duration(seconds)*time.Second)
}
func (p Profile) execute(parent context.Context) outcome {
	ctx, cancel := p.deadline(parent)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...)
	cmd.Dir = p.Workdir
	cmd.Env = localEnvironment()
	var source string
	if p.GitSource {
		var err error
		source, err = gitSource(ctx, p.Workdir)
		if err != nil {
			return outcome{state: "failed", summary: "Unable to identify requested Git source: " + err.Error()}
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	var out outputBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	summary := strings.TrimSpace(strings.ToValidUTF8(out.buf.String(), "�"))
	if ctx.Err() != nil {
		return outcome{state: "failed", summary: "Local profile interrupted: " + ctx.Err().Error()}
	}
	if err != nil {
		return outcome{state: "failed", summary: strings.TrimSpace(err.Error() + " " + summary)}
	}
	if summary == "" {
		summary = "Local profile completed successfully (exit 0)."
	}
	if source != "" {
		summary = source + "\n" + summary
	}
	manifest, inline, err := artifactEvidence(ctx, p.Workdir, p.Artifacts)
	if err != nil {
		return outcome{state: "failed", summary: "Output verification failed: " + err.Error() + "\n" + summary}
	}
	if len(manifest) > 0 {
		summary += "\n" + strings.Join(manifest, "\n")
	}
	return outcome{"completed", summary, inline}
}

// RunBot starts a text delegation on the local Bot bound by this worker's operator.
type RunBot func(context.Context, string, json.RawMessage) (string, error)

func (p Profile) delegate(ctx context.Context, coordinator string, task job) outcome {
	if p.runBot == nil {
		return outcome{state: "failed", summary: "This profile needs the hosted cluster worker."}
	}
	if len(task.Title) > 1024 || len(task.Criteria) > 8192 || len(task.Description) > 16384 {
		return outcome{state: "failed", summary: "The delegation exceeded the worker's text limits."}
	}
	payload, err := json.Marshal(struct {
		CoordinatorID string `json:"coordinatorId"`
		job
	}{coordinator, task})
	if err != nil {
		return outcome{state: "failed", summary: err.Error()}
	}
	run, cancel := p.deadline(ctx)
	defer cancel()
	text, err := p.runBot(run, p.BotID, payload)
	state := "completed"
	if run.Err() != nil {
		err = run.Err()
	}
	if err != nil {
		state = "failed"
		text = err.Error()
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return outcome{state: "failed", summary: "The local Bot returned no result."}
	}
	if len(text) > 6000 {
		text = strings.ToValidUTF8(text[:5980], "") + "… (truncated)"
	}
	return outcome{state: state, summary: text}
}
