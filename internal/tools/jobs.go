package tools

// Background jobs (contracts/semantics/subagents.md §2, dsh-jobs-local,
// dsh-tool-jobs). A job is work that outlives the tool call that started it: a
// bash command run in the background, or a foreground one moved there. Ids are
// <kind>-<16 hex>; an owner runs at most ten at once (JOB_LIMIT_REACHED). The
// owner's log gets job/registered and, when the job ends, job/settled. A settled
// job its owner did not collect becomes a tool-jobs notice: an idle owner reads
// it in a turn of its own, a busy one at its next step. A job the model killed,
// one a waiting call collected, and one ended by teardown give no notice. The
// table lives in this process only: a restart starts empty and settles nothing.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Job error codes.
const (
	CodeJobLimit    = "JOB_LIMIT_REACHED"
	CodeJobNotFound = "JOB_NOT_FOUND"
)

// MaxJobsPerOwner is dsh's maxConcurrentJobsPerOwner default.
const MaxJobsPerOwner = 10

// JobStatus is a job's state.
type JobStatus string

const (
	JobRunning   JobStatus = "running"
	JobStopping  JobStatus = "stopping"
	JobCompleted JobStatus = "completed"
	JobKilled    JobStatus = "killed"
	JobFailed    JobStatus = "failed"
)

func (s JobStatus) live() bool { return s == JobRunning || s == JobStopping }

// JobToolCall is the call that created a job.
type JobToolCall struct {
	CallID     string `json:"callId"`
	RootCallID string `json:"rootCallId"`
}

// JobOutcome is how a job's work ended.
type JobOutcome struct {
	Status JobStatus
	Detail string
}

// JobView is a job as the model and the team see it (PublicJobSnapshot).
type JobView struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Label      string    `json:"label"`
	Status     JobStatus `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	StartedAt  int64     `json:"startedAt"`
	FinishedAt int64     `json:"finishedAt,omitempty"`
	Owner      string    `json:"-"`
}

// StatusLine is "[status: <status>, <detail>]".
func (v JobView) StatusLine() string {
	if v.Detail != "" {
		return fmt.Sprintf("[status: %s, %s]", v.Status, v.Detail)
	}
	return fmt.Sprintf("[status: %s]", v.Status)
}

// JobRead is one consuming read of a job's output.
type JobRead struct {
	Job  JobView
	Text string
}

// JobHandle is what a job's work writes its output through.
type JobHandle struct {
	j   *Jobs
	job *job
}

// Write adds output on a channel ("stdout", "stderr").
func (h *JobHandle) Write(channel, text string) {
	h.j.mu.Lock()
	defer h.j.mu.Unlock()
	h.job.output = append(h.job.output, jobChunk{channel, text})
	h.job.total += len(text)
}

// ID is the job's id.
func (h *JobHandle) ID() string { return h.job.view.ID }

// JobSpec starts a job.
type JobSpec struct {
	Owner    string
	Kind     string
	Label    string
	ToolCall *JobToolCall
	// Append writes the owner's job/registered and job/settled.
	Append Appender
	// Watch makes the starting call the job's collector from the first moment
	// (a foreground command): its settlement gives no notice until Unwatch.
	Watch bool
	// Start begins the work: done yields its outcome once, cancel asks it to stop.
	Start func(h *JobHandle) (done <-chan JobOutcome, cancel func(reason string))
}

type jobChunk struct {
	channel string
	text    string
}

type job struct {
	view     JobView
	toolCall *JobToolCall
	append   Appender
	output   []jobChunk
	total    int
	cursor   int // chunks the model has read
	cancel   func(string)
	done     chan struct{}
	// watchers counts calls waiting on the job: a settlement they see is theirs.
	watchers   int
	killed     bool // by the model's job_kill
	killReason string
	teardown   bool
}

// Notifier delivers a job's notice to its owner (turns.Engine.JobSettled).
type Notifier interface {
	JobSettled(ctx context.Context, sessionID string, notice turns.Message) error
}

// JobsConfig configures the registry.
type JobsConfig struct {
	Notifier Notifier
	// Limit is the per-owner cap (10).
	Limit int
	// InlineBytes bounds output carried in a notice (2048).
	InlineBytes int
	Now         func() time.Time
	// Warn reports a notice that could not be delivered.
	Warn func(format string, args ...any)
}

// Jobs is the job registry.
type Jobs struct {
	cfg   JobsConfig
	mu    sync.Mutex
	store map[string]*job
	order []string
	wg    sync.WaitGroup
}

// NewJobs returns an empty registry.
func NewJobs(cfg JobsConfig) *Jobs {
	if cfg.Limit <= 0 {
		cfg.Limit = MaxJobsPerOwner
	}
	if cfg.InlineBytes <= 0 {
		cfg.InlineBytes = 2048
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Jobs{cfg: cfg, store: map[string]*job{}}
}

func jobID(kind string) string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return kind + "-" + hex.EncodeToString(raw[:])
}

// Start registers and starts a job; an owner at its limit is refused.
func (j *Jobs) Start(ctx context.Context, spec JobSpec) (string, error) {
	j.mu.Lock()
	active := 0
	for _, existing := range j.store {
		if existing.view.Owner == spec.Owner && existing.view.Status.live() {
			active++
		}
	}
	if active >= j.cfg.Limit {
		j.mu.Unlock()
		return "", toolError("JobError", CodeJobLimit, fmt.Sprintf(
			"background job limit reached for this owner (limit: %d); use job_kill to stop an unneeded job, wait for it to finish, then retry", j.cfg.Limit))
	}
	id := jobID(spec.Kind)
	for j.store[id] != nil {
		id = jobID(spec.Kind)
	}
	entry := &job{view: JobView{ID: id, Kind: spec.Kind, Label: spec.Label, Status: JobRunning, StartedAt: j.cfg.Now().UnixMilli(), Owner: spec.Owner},
		toolCall: spec.ToolCall, append: spec.Append, done: make(chan struct{})}
	if spec.Watch {
		entry.watchers = 1
	}
	j.store[id] = entry
	j.order = append(j.order, id)
	j.mu.Unlock()
	if entry.append != nil {
		_, _ = entry.append(context.WithoutCancel(ctx), session.Draft{Type: session.TypeJobRegistered, Data: j.registered(entry)})
	}
	done, cancel := spec.Start(&JobHandle{j: j, job: entry})
	j.mu.Lock()
	entry.cancel = cancel
	stopNow := entry.view.Status == JobStopping
	reason := entry.killReason
	j.mu.Unlock()
	if stopNow && cancel != nil {
		cancel(reason)
	}
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		j.settle(entry, <-done)
	}()
	return id, nil
}

func (j *Jobs) registered(entry *job) map[string]any {
	data := map[string]any{"jobId": entry.view.ID, "owner": entry.view.Owner, "kind": entry.view.Kind, "label": entry.view.Label,
		"startedAt": entry.view.StartedAt}
	if entry.toolCall != nil {
		data["toolCall"] = entry.toolCall
	}
	return data
}

func (j *Jobs) settle(entry *job, outcome JobOutcome) {
	j.mu.Lock()
	if outcome.Status == "" {
		outcome.Status = JobCompleted
	}
	detail := outcome.Detail
	if outcome.Status == JobKilled && entry.killReason != "" {
		if detail != "" {
			detail += "; "
		}
		detail += entry.killReason
	}
	entry.view.Status = outcome.Status
	entry.view.Detail = detail
	entry.view.FinishedAt = j.cfg.Now().UnixMilli()
	cause := "producer"
	switch {
	case entry.teardown:
		cause = "teardown"
	case entry.killReason != "" || entry.killed:
		cause = "kill"
	}
	notify := entry.watchers == 0 && !entry.killed && !entry.teardown && j.cfg.Notifier != nil
	var notice turns.Message
	if notify {
		notice = j.noticeLocked(entry)
	}
	view := entry.view
	j.mu.Unlock()
	// The settlement is in the log before anyone waiting sees the job end.
	if entry.append != nil {
		data := j.registered(entry)
		data["finishedAt"], data["status"], data["cause"], data["producerReported"] = view.FinishedAt, view.Status, cause, true
		if view.Detail != "" {
			data["detail"] = view.Detail
		}
		_, _ = entry.append(context.Background(), session.Draft{Type: "job/settled", Data: data})
	}
	close(entry.done)
	if notify {
		if err := j.cfg.Notifier.JobSettled(context.Background(), view.Owner, notice); err != nil && j.cfg.Warn != nil {
			j.cfg.Warn("godbot: the notice of job %s was not delivered: %s", view.ID, err)
		}
	}
}

// firstLine is a label as a notice names it.
func firstLine(text string) string {
	text = strings.TrimLeft(text, " \t\r\n")
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return boundSummary(text[:i] + "…")
	}
	return boundSummary(text)
}

// boundSummary bounds a notice summary (boundContextSummary: 200 characters).
func boundSummary(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > 200 {
		return string([]rune(text)[:199]) + "…"
	}
	return text
}

// noticeLocked is the completion notice (inlineCompletionNotice,
// fitCompletionNotice); it consumes the unread output it carries.
func (j *Jobs) noticeLocked(entry *job) turns.Message {
	view := entry.view
	detail := fmt.Sprintf(" (%s: %s) finished %s", view.Kind, firstLine(view.Label), view.StatusLine())
	head := "background job " + view.ID + detail
	text := head + ". Read its output with job_output."
	if entry.total <= j.cfg.InlineBytes {
		output := renderChunks(entry.output[entry.cursor:])
		inline := head + ". No new output."
		if output != "" {
			inline = head + ". Output:\n" + strings.TrimSuffix(output, "\n")
		}
		if len(inline) <= j.cfg.InlineBytes {
			text = inline
			entry.cursor = len(entry.output)
		}
	}
	summary := boundSummary(fmt.Sprintf("%s %s %s", view.Kind, view.Label, view.StatusLine()))
	return turns.Message{Role: llm.RoleUser, Content: textBlocks(text),
		Source: mustJSON(map[string]string{"kind": turns.KindToolJobs, "form": "notice", "summary": summary})}
}

// renderChunks is renderModelDelta: stdout, then one [stderr] section.
func renderChunks(chunks []jobChunk) string {
	var out, errText strings.Builder
	for _, chunk := range chunks {
		if chunk.channel == "stderr" {
			errText.WriteString(chunk.text)
		} else if chunk.channel != "log" {
			out.WriteString(chunk.text)
		}
	}
	body := out.String()
	if errText.Len() > 0 {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += "[stderr]\n" + errText.String()
	}
	return body
}

func (j *Jobs) find(id, owner string) (*job, error) {
	entry := j.store[id]
	if entry == nil || (owner != "" && entry.view.Owner != owner) {
		return nil, toolError("JobError", CodeJobNotFound, fmt.Sprintf("no background job %s", id))
	}
	return entry, nil
}

// Get returns one of owner's jobs.
func (j *Jobs) Get(id, owner string) (JobView, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, err := j.find(id, owner)
	if err != nil {
		return JobView{}, err
	}
	return entry.view, nil
}

// List lists owner's jobs, oldest first.
func (j *Jobs) List(owner string) []JobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []JobView
	for _, id := range j.order {
		if entry := j.store[id]; entry != nil && entry.view.Owner == owner {
			out = append(out, entry.view)
		}
	}
	return out
}

// Running lists owner's live jobs (rt.runningJobs).
func (j *Jobs) Running(owner string) []JobView {
	var out []JobView
	for _, view := range j.List(owner) {
		if view.Status.live() {
			out = append(out, view)
		}
	}
	return out
}

// Unsettled reports a job whose final event has not been written yet. The job
// can already have a terminal status while its settlement is being recorded.
func (j *Jobs) Unsettled(owner string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, entry := range j.store {
		if entry.view.Owner != owner {
			continue
		}
		select {
		case <-entry.done:
		default:
			return true
		}
	}
	return false
}

// UpdateActivity counts detached jobs and returns the latest recorded activity.
func (j *Jobs) UpdateActivity() (live int, last time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var latest int64
	for _, entry := range j.store {
		if entry.view.Status.live() {
			live++
		}
		latest = max(latest, entry.view.StartedAt, entry.view.FinishedAt)
	}
	if latest != 0 {
		last = time.UnixMilli(latest)
	}
	return live, last
}

// Read takes the output the model has not read yet.
func (j *Jobs) Read(id, owner string) (JobRead, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, err := j.find(id, owner)
	if err != nil {
		return JobRead{}, err
	}
	text := renderChunks(entry.output[entry.cursor:])
	entry.cursor = len(entry.output)
	return JobRead{Job: entry.view, Text: text}, nil
}

// Kill asks a job to stop. byModel marks a job_kill, whose settlement gives no
// notice. It reports false for a job that had already finished.
func (j *Jobs) Kill(id, owner, reason string, byModel bool) (bool, error) {
	j.mu.Lock()
	entry, err := j.find(id, owner)
	if err != nil {
		j.mu.Unlock()
		return false, err
	}
	if !entry.view.Status.live() {
		j.mu.Unlock()
		return false, nil
	}
	if byModel {
		entry.killed = true
	}
	if reason != "" && entry.killReason == "" {
		entry.killReason = reason
	}
	entry.view.Status = JobStopping
	cancel := entry.cancel
	j.mu.Unlock()
	if cancel != nil {
		cancel(reason)
	}
	return true, nil
}

// Wait waits for a job to settle or timeout to pass and returns its state; a
// settlement it sees is collected and gives no notice.
func (j *Jobs) Wait(ctx context.Context, id, owner string, timeout time.Duration) (JobView, error) {
	j.mu.Lock()
	entry, err := j.find(id, owner)
	if err != nil {
		j.mu.Unlock()
		return JobView{}, err
	}
	entry.watchers++
	j.mu.Unlock()
	defer j.unwatch(entry)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-entry.done:
	case <-timer.C:
	case <-ctx.Done():
		return j.view(entry), context.Cause(ctx)
	}
	return j.view(entry), nil
}

func (j *Jobs) view(entry *job) JobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	return entry.view
}

func (j *Jobs) unwatch(entry *job) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry.watchers--
}

// Remove drops a settled job the model never saw.
func (j *Jobs) Remove(id, owner string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if entry, err := j.find(id, owner); err == nil && !entry.view.Status.live() {
		delete(j.store, id)
		for i, other := range j.order {
			if other == id {
				j.order = append(j.order[:i], j.order[i+1:]...)
				break
			}
		}
	}
}

// Release ends an owner's jobs when its agent goes away (teardown): they are
// cancelled, settle without a notice, and Release waits for them.
func (j *Jobs) Release(owner string) {
	j.mu.Lock()
	var live []*job
	for _, entry := range j.store {
		if entry.view.Owner == owner && entry.view.Status.live() {
			entry.teardown = true
			entry.view.Status = JobStopping
			live = append(live, entry)
		}
	}
	sort.Slice(live, func(a, b int) bool { return live[a].view.StartedAt < live[b].view.StartedAt })
	j.mu.Unlock()
	for _, entry := range live {
		if entry.cancel != nil {
			entry.cancel("teardown")
		}
	}
	for _, entry := range live {
		<-entry.done
	}
}

// Close releases every owner's jobs and waits for their settlements.
func (j *Jobs) Close() {
	j.mu.Lock()
	owners := map[string]bool{}
	for _, entry := range j.store {
		owners[entry.view.Owner] = true
	}
	j.mu.Unlock()
	for owner := range owners {
		j.Release(owner)
	}
	j.wg.Wait()
}

// --- the job tools -------------------------------------------------------------

type jobArgs struct {
	JobID     string   `json:"job_id"`
	Wait      bool     `json:"wait"`
	TimeoutMS *float64 `json:"timeout_ms"`
	Reason    string   `json:"reason"`
}

// jobOutput is job_output: a consuming read, optionally after waiting.
func (s *Set) jobOutput(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args jobArgs
	if err := decode(mustSchema("job_output"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	if args.TimeoutMS != nil && *args.TimeoutMS <= 0 {
		return agent.ToolResult{}, argsError([]string{fmt.Sprintf("invalid timeout_ms: expected a positive number of milliseconds, got %v", *args.TimeoutMS)})
	}
	if args.Wait {
		timeout := 30 * time.Second
		if args.TimeoutMS != nil {
			timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
		}
		timeout = min(timeout, 10*time.Minute)
		if _, err := s.jobs.Wait(ctx, args.JobID, call.SessionID, timeout); err != nil {
			return agent.ToolResult{}, err
		}
	}
	read, err := s.jobs.Read(args.JobID, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	body := read.Text
	if body == "" {
		body = "(no new output)"
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return agent.ToolResult{Content: textBlocks(body + read.Job.StatusLine()), Meta: mustJSON(map[string]any{"text": read.Text, "job": read.Job})}, nil
}

func (s *Set) jobList(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	if err := decode(mustSchema("job_list"), call, nil); err != nil {
		return agent.ToolResult{}, err
	}
	jobs := s.jobs.List(call.SessionID)
	text := "(no background jobs)"
	if len(jobs) > 0 {
		lines := make([]string, len(jobs))
		for i, view := range jobs {
			lines[i] = fmt.Sprintf("%s [%s] %s — %s", view.ID, view.Kind, view.Status, view.Label)
		}
		text = strings.Join(lines, "\n")
	}
	if jobs == nil {
		jobs = []JobView{}
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(jobs)}, nil
}

func (s *Set) jobKill(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args jobArgs
	if err := decode(mustSchema("job_kill"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	requested, err := s.jobs.Kill(args.JobID, call.SessionID, args.Reason, true)
	if err != nil {
		return agent.ToolResult{}, err
	}
	view, err := s.jobs.Get(args.JobID, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	outcome, text := "cancellation-requested", "requested cancellation of job "+view.ID
	if !requested {
		outcome, text = "already-finished", fmt.Sprintf("job %s had already finished %s", view.ID, view.StatusLine())
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"outcome": outcome, "job": view})}, nil
}
