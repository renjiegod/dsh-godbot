package turns

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// Trigger is a failover trigger category a Bot's policy can enable
// (contracts/semantics/turns.md §8.3).
type Trigger string

const (
	TriggerTimeout        Trigger = "timeout"
	TriggerAuthentication Trigger = "authentication"
	TriggerQuota          Trigger = "quota"
	TriggerNetwork        Trigger = "network"
	TriggerAgent          Trigger = "agent"
)

// Triggers lists the five categories in the order the code table is consulted.
var Triggers = []Trigger{TriggerTimeout, TriggerAuthentication, TriggerQuota, TriggerNetwork, TriggerAgent}

// triggerCodes is core/failover.js errorCodes; the five sets are disjoint.
var triggerCodes = map[Trigger][]string{
	TriggerTimeout:        {"TIMEOUT", "ETIMEDOUT", "HTTP_408", "HTTP_504"},
	TriggerAuthentication: {"AUTH", "MISSING_CREDENTIAL", "INVALID_CREDENTIAL", "ACCOUNT_SIGN_IN_REQUIRED", "ACCOUNT_SIGNED_OUT", "ACCOUNT_TOKEN_INVALID", "LOCAL_AGENT_SIGNIN", "HTTP_401", "HTTP_403"},
	TriggerQuota:          {"QUOTA", "RATE_LIMIT", "ACCOUNT_QUOTA", "LOCAL_AGENT_QUOTA", "HTTP_429"},
	TriggerNetwork:        {"TRANSPORT", "SERVER", "STREAM_CLOSED", "MALFORMED_RESPONSE", "EMPTY_RESPONSE", "INVALID_RESPONSE", "PI_AI_ERROR", "ECONNRESET", "ECONNREFUSED", "EAI_AGAIN", "ENETUNREACH"},
	TriggerAgent:          {"LOCAL_AGENT_MISSING", "LOCAL_AGENT_EXIT", "LOCAL_AGENT_ERROR", "NO_ADAPTER", "REGISTRATION_DISPOSED", "UNKNOWN_MODEL", "HOSTED_ENGINE_ROUTE"},
}

var (
	// core/turns.js CONTENT_POLICY: an AUTH 403 whose body says this is an audit.
	contentPolicyBody = regexp.MustCompile(`(?i)content[\s_-]?polic|content[\s_-]?violation|content[\s_-]?filter|内容审计|内容安全|风险规则`)
	// core/failover.js: a content refusal never fails over, whatever its code.
	contentRefusal = regexp.MustCompile(`(?i)content[\s_-]?(?:polic|violation|filter)|内容审计|内容安全`)
	timeoutText    = regexp.MustCompile(`(?i)(?:timeout|timed out|deadline exceeded)`)
	// src/drivers/external/agent-errors.js SIGN_IN_TEXT.
	signInText  = regexp.MustCompile(`(?i)not (?:signed|logged) in|login required|sign.?in required|failed to authenticate|authentication[_ ]?(?:failed|required|error)|unauthenticated|unauthorized|\b401\b|oauth (?:session|token|access token)[^.\n]{0,40}(?:expired|revoked|invalid)|token[_ ](?:expired|revoked|invalidated)|refresh[_ ]token[_ ](?:reused|expired|invalidated)|invalid_grant|please (?:run \S+ )?(?:log ?in|sign ?in|re-?authenticate)`)
	expiredText = regexp.MustCompile(`(?i)\b(?:expired (?:token|credentials?|session)|(?:token|credentials?|session) (?:has )?expired)\b`)
	http5xx     = regexp.MustCompile(`^HTTP_5\d\d$`)
)

// messageLimit is turnFailure's 500-character cut of a failure message.
const messageLimit = 500

// normalize is core/turns.js turnFailure as failover classification reads it: the
// code defaults to UNKNOWN, an AUTH 403 audit becomes CONTENT_POLICY, and an AUTH
// message is dropped (providers may echo part of the key). The diagnostics
// redaction turnFailure also applies does not change what the patterns match.
func normalize(failure llm.Failure) (code, message string) {
	code = failure.Code
	if code == "" {
		code = "UNKNOWN"
	}
	raw := strings.TrimSpace(failure.Message)
	if code == "AUTH" && failure.Status == 403 && contentPolicyBody.MatchString(raw) {
		code = "CONTENT_POLICY"
	}
	if code == "AUTH" || raw == "" {
		return code, ""
	}
	if runes := []rune(raw); len(runes) > messageLimit {
		raw = string(runes[:messageLimit])
	}
	return code, raw
}

// FailoverTrigger classifies a turn failure into the trigger a failover policy
// matches, or reports false when no failover may follow (core/failover.js
// failoverReason; turns.md §8.3; SEM-FAIL-001, 008–013). Whether the turn really
// switches also depends on the rules of turns.md §8.1 and §8.2.
func FailoverTrigger(failure llm.Failure) (Trigger, bool) {
	code, message := normalize(failure)
	switch {
	case code == "ABORTED" || code == "CONTENT_POLICY" || code == "CONTENT_REFUSED" || contentRefusal.MatchString(failure.Message):
		return "", false
	}
	generic := code == "UNKNOWN" || code == "LOCAL_AGENT_ERROR" || code == "TRANSPORT"
	if generic && timeoutText.MatchString(message) {
		return TriggerTimeout, true
	}
	if generic && (signInText.MatchString(message) || expiredText.MatchString(message)) {
		return TriggerAuthentication, true
	}
	for _, trigger := range Triggers {
		for _, known := range triggerCodes[trigger] {
			if code == known {
				return trigger, true
			}
		}
	}
	switch status := failure.Status; {
	case status == 401 || status == 403:
		return TriggerAuthentication, true
	case status == 429:
		return TriggerQuota, true
	case status == 408 || status == 504:
		return TriggerTimeout, true
	case status >= 500 && status < 600 || http5xx.MatchString(code):
		return TriggerNetwork, true
	}
	return "", false
}

// FailoverPolicy is bot.failover (turns.md §8): the triggers it follows, backup
// Agents of the same Bot and backup Bots, and a response deadline.
type FailoverPolicy struct {
	Triggers       []Trigger `json:"triggers"`
	Agents         []string  `json:"agents"`
	Bots           []string  `json:"bots"`
	TimeoutSeconds *int      `json:"timeoutSeconds"`
}

func (p *FailoverPolicy) follows(trigger Trigger) bool {
	return p != nil && slices.Contains(p.Triggers, trigger)
}

func samePolicy(a, b *FailoverPolicy) bool { return a != nil && b != nil && reflect.DeepEqual(*a, *b) }

// FailoverCheck is what validating a policy reads of the host.
type FailoverCheck struct {
	Bot func(id string) (Bot, bool)
	// RemoteAgent reports a remote Agent route.
	RemoteAgent func(ref string) bool
	// ResolveModel is the full reference a model reference resolves to.
	ResolveModel func(ref string) string
}

const backupLimit = 5

// PolicyError is a failover policy refused, with the text the settings show.
type PolicyError string

func (e PolicyError) Error() string { return string(e) }

// ValidateFailover checks a policy before it is saved (core/failover.js
// validateFailover, SEM-FAIL-007) and returns it normalized; nil clears it.
func ValidateFailover(bot Bot, input *FailoverPolicy, check FailoverCheck) (*FailoverPolicy, error) {
	if input == nil {
		return nil, nil
	}
	if len(input.Triggers) == 0 || slices.ContainsFunc(input.Triggers, func(t Trigger) bool { return !slices.Contains(Triggers, t) }) {
		return nil, PolicyError("Choose at least one failover trigger")
	}
	if t := input.TimeoutSeconds; t != nil && (*t < 1 || *t > 600 || !slices.Contains(input.Triggers, TriggerTimeout)) {
		return nil, PolicyError("The response deadline must be from 1 to 600 seconds and timeout recovery must be enabled")
	}
	list := func(choices []string) bool {
		if len(choices) > backupLimit {
			return false
		}
		seen := map[string]bool{}
		for _, value := range choices {
			if value == "" || strings.TrimSpace(value) != value || len([]rune(value)) > 300 || seen[value] {
				return false
			}
			seen[value] = true
		}
		return true
	}
	if !list(input.Agents) || !list(input.Bots) || len(input.Agents)+len(input.Bots) == 0 {
		return nil, PolicyError("Choose up to five distinct backup Agents and five distinct backup Bots")
	}
	if bot.Sandboxed {
		return nil, PolicyError("Sandbox-bound conversations keep their Agent binding")
	}
	if len(input.Bots) > 0 && bot.Private {
		return nil, PolicyError("Private Bots can use backup Agents under the same Bot identity")
	}
	for _, id := range input.Bots {
		target, ok := Bot{}, false
		if check.Bot != nil {
			target, ok = check.Bot(id)
		}
		if !ok || target.ID == bot.ID || target.Private || target.Sandboxed {
			return nil, PolicyError("Choose an available, non-private Bot as a backup")
		}
	}
	existing := map[string]bool{}
	if bot.Failover != nil {
		for _, ref := range bot.Failover.Agents {
			existing[ref] = true
		}
	}
	for _, ref := range input.Agents {
		provider, model, ok := strings.Cut(ref, "/")
		if !ok || provider == "" || model == "" || (check.RemoteAgent != nil && check.RemoteAgent(ref)) ||
			strings.HasPrefix(ref, "local-sandbox-") || ref == bot.Model {
			return nil, PolicyError("Choose a different Agent or model available on this host")
		}
		if !existing[ref] && check.ResolveModel != nil && check.ResolveModel(ref) != ref {
			return nil, PolicyError("Choose a full Agent or model reference")
		}
	}
	var triggers []Trigger
	for _, t := range input.Triggers {
		if !slices.Contains(triggers, t) {
			triggers = append(triggers, t)
		}
	}
	out := &FailoverPolicy{Triggers: triggers, Agents: slices.Clone(input.Agents), Bots: slices.Clone(input.Bots)}
	if input.TimeoutSeconds != nil {
		t := *input.TimeoutSeconds
		out.TimeoutSeconds = &t
	}
	if out.Agents == nil {
		out.Agents = []string{}
	}
	if out.Bots == nil {
		out.Bots = []string{}
	}
	return out, nil
}

// FailoverRow is one entry of bot.failoverHistory: a switch to a backup Agent, or
// a task handed to a backup Bot.
type FailoverRow struct {
	ID              string          `json:"id"`
	Kind            string          `json:"kind"` // agent, bot
	SessionID       string          `json:"sessionId"`
	Status          string          `json:"status"` // switched; queued, running, completed, stopped, failed, exhausted
	From            string          `json:"from"`
	Target          string          `json:"target,omitempty"`
	Trigger         Trigger         `json:"trigger"`
	At              int64           `json:"at"`
	Policy          *FailoverPolicy `json:"policy,omitempty"`
	Tried           []string        `json:"tried,omitempty"`
	Initiator       *Origin         `json:"initiator,omitempty"`
	RoomID          string          `json:"roomId,omitempty"`
	Reply           *Source         `json:"reply,omitempty"`
	TargetBotID     string          `json:"targetBotId,omitempty"`
	TargetSessionID string          `json:"targetSessionId,omitempty"`
	ExchangeID      string          `json:"exchangeId,omitempty"`
	Submitted       bool            `json:"submitted,omitempty"`
	FinishedAt      int64           `json:"finishedAt,omitempty"`
}

func (r FailoverRow) live() bool {
	return r.Kind == "bot" && (r.Status == "queued" || r.Status == "running")
}

const recentRows = 12

// Fixed failures of failover itself (core/failover.js).
var (
	errDeadline = &llm.Failure{Code: "TIMEOUT", Message: "The configured Agent response deadline expired."}
	errNoStream = &llm.Failure{Code: "STREAM_CLOSED", Message: "The Agent stream ended without a result."}
)

type taskInput struct {
	text    string
	images  []json.RawMessage
	files   []json.RawMessage
	source  Source
	content []llm.Block
}

type handoff struct {
	category Trigger
	from     string
}

type failoverTurn struct {
	id       string
	number   int64
	botID    string
	policy   *FailoverPolicy
	inputs   []taskInput
	tried    []string
	selected string
	handoff  *handoff
	job      *jobRef
}

type jobRef struct{ botID, rowID string }

type failoverState struct {
	turns   map[string]*failoverTurn
	pending map[string]bool // rows whose dispatch is under way
}

func (f *failoverState) init() {
	f.turns, f.pending = map[string]*failoverTurn{}, map[string]bool{}
}

// TurnFailover reports whether a session's running turn follows a failover
// policy, and the route its failover selected ("" while it runs on its own)
// (core/failover.js hasTurnFailover, failoverRoute).
func (e *Engine) TurnFailover(sessionID string) (bool, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	turn := e.failover.turns[sessionID]
	if turn == nil || e.closed {
		return false, ""
	}
	if e.turnPolicy(turn) == nil {
		return false, ""
	}
	return true, turn.selected
}

// allowed: failover runs for a Bot session whose Bot is not bound to a sandbox and
// does not run on a remote Agent.
func (e *Engine) failoverAllowed(bot Bot, id string) bool {
	return e.owner(id).botSession() && !bot.Sandboxed && !bot.RemoteModel
}

// rows lists every Bot's failover rows.
func (e *Engine) rowsWhere(match func(botID string, row FailoverRow) bool) []jobRef {
	var out []jobRef
	if e.cfg.Team == nil {
		return nil
	}
	for _, bot := range e.cfg.Team.Bots() {
		for _, row := range e.botState(bot.ID).FailoverHistory {
			if match(bot.ID, row) {
				out = append(out, jobRef{bot.ID, row.ID})
			}
		}
	}
	return out
}

func (e *Engine) row(ref jobRef) (FailoverRow, bool) {
	for _, row := range e.botState(ref.botID).FailoverHistory {
		if row.ID == ref.rowID {
			return row, true
		}
	}
	return FailoverRow{}, false
}

func (e *Engine) updateRow(ref jobRef, change func(*FailoverRow)) {
	state := e.botState(ref.botID)
	for i := range state.FailoverHistory {
		if state.FailoverHistory[i].ID == ref.rowID {
			change(&state.FailoverHistory[i])
			e.saveBotState(ref.botID, state)
			return
		}
	}
}

// addRow puts a row first and keeps the live ones and the twelve newest others.
func (e *Engine) addRow(botID string, row FailoverRow) {
	state := e.botState(botID)
	rows := []FailoverRow{row}
	for _, other := range state.FailoverHistory {
		if other.ID != row.ID {
			rows = append(rows, other)
		}
	}
	kept, old := []FailoverRow{}, 0
	for _, other := range rows {
		if other.live() {
			kept = append(kept, other)
		} else if old < recentRows {
			kept = append(kept, other)
			old++
		}
	}
	state.FailoverHistory = kept
	e.saveBotState(botID, state)
}

func (e *Engine) handoffAt(id, exchangeID string) *jobRef {
	if exchangeID == "" {
		return nil
	}
	refs := e.rowsWhere(func(_ string, row FailoverRow) bool {
		return row.live() && row.TargetSessionID == id && row.ExchangeID == exchangeID
	})
	if len(refs) == 0 {
		return nil
	}
	return &refs[0]
}

func (e *Engine) failoverHandoff(id, exchangeID string) *FailoverRow {
	ref := e.handoffAt(id, exchangeID)
	if ref == nil {
		return nil
	}
	row, ok := e.row(*ref)
	if !ok {
		return nil
	}
	return &row
}

// taskInput is the task a turn's message carries for a backup Bot.
func taskInputOf(m Message) *taskInput {
	source := sourceOf(m)
	if strings.HasPrefix(source.RPCID, "godbot-slash:") || !slices.Contains([]string{KindUser, KindSchedule, KindBot}, source.Kind) ||
		(source.Kind == KindBot && source.Role != "request" && source.Role != "room") {
		return nil
	}
	text := textOf(m.Content)
	if source.Kind == KindBot {
		text = firstHeaderLine.ReplaceAllString(text, "")
	}
	input := &taskInput{text: text, source: source, content: m.Content}
	for _, block := range m.Content {
		if block.Type == llm.BlockImage && len(block.Attachment) > 0 && !block.Offloaded {
			input.images = append(input.images, block.Attachment)
		}
		if block.Type == llm.BlockFile && len(block.Attachment) > 0 {
			input.files = append(input.files, block.Attachment)
		}
	}
	if strings.TrimSpace(text) == "" && len(input.images) == 0 && len(input.files) == 0 {
		return nil
	}
	return input
}

var firstHeaderLine = regexp.MustCompile(`^\[[^\r\n]+\]\r?\n`)
var automaticPrefix = regexp.MustCompile(`^Automatic failover from [^\n]+\n\n`)

// failoverStage is stage 3 of the pipeline: a failover record for each turn of a
// Bot with a policy or a session a backup task runs in, with the task inputs.
func (e *Engine) failoverStage(id string, owner Owner, event session.Event) {
	switch event.Type {
	case session.TypeTurnStart:
		bot, ok := e.botOf(owner.BotID)
		if !ok || !e.failoverAllowed(bot, id) {
			return
		}
		target := len(e.rowsWhere(func(_ string, row FailoverRow) bool { return row.live() && row.TargetSessionID == id })) > 0
		if (bot.Failover == nil || e.cfg.RetireLegacyFailover) && !target {
			return
		}
		number, _ := turnNumber(event)
		var policy *FailoverPolicy
		if bot.Failover != nil {
			copied := *bot.Failover
			policy = &copied
		}
		e.failover.turns[id] = &failoverTurn{id: id, number: number, botID: bot.ID, policy: policy}
	case session.TypeUserMessage:
		turn := e.failover.turns[id]
		if turn == nil {
			return
		}
		m := userMessageOf(event)
		source := sourceOf(m)
		job := e.handoffAt(id, source.ExchangeID)
		var input *taskInput
		if source.Kind == KindBot && source.Role == "room" && job == nil {
			// A group call's task is the round's: the user's message that opened
			// it, without the member's group prompt, when the call's waiter offers
			// one (groups.js failoverInput).
			input = e.roomTaskInput(m, source)
		} else {
			input = taskInputOf(m)
		}
		if input == nil {
			return
		}
		// More than one task entered this turn (a steer): the inputs stay in this
		// conversation and no backup Bot replays them.
		if len(turn.inputs) < 2 {
			turn.inputs = append(turn.inputs, *input)
		}
		if job != nil {
			turn.job = job
		}
		if turn.job != nil {
			e.updateRow(*turn.job, func(row *FailoverRow) {
				if row.Status == "queued" {
					row.Status = "running"
				}
			})
		}
	}
}

func (e *Engine) turnPolicy(turn *failoverTurn) *FailoverPolicy {
	if e.cfg.RetireLegacyFailover {
		return nil
	}
	if turn.policy != nil {
		return turn.policy
	}
	if turn.job != nil {
		if row, ok := e.row(*turn.job); ok {
			return row.Policy
		}
	}
	return nil
}

func (e *Engine) remoteRef(ref string) bool {
	if checker, ok := e.hooks.(interface{ RemoteAgentRef(ref string) bool }); ok {
		return checker.RemoteAgentRef(ref)
	}
	return false
}

// stream opens a step's model call. With a failover policy the call can switch to
// a backup Agent within the same step (turns.md §8.1).
func (e *Engine) stream(ctx context.Context, id string, req llm.Request, primary func(context.Context, llm.Request) (llm.Stream, error)) (llm.Stream, error) {
	if primary == nil {
		primary = e.openModel
	}
	e.mu.Lock()
	turn := e.failover.turns[id]
	var policy *FailoverPolicy
	if turn != nil && !e.closed && req.Purpose == "" && !req.PinModel {
		bot, ok := e.botOf(turn.botID)
		entry := e.live[id]
		owned := entry != nil && e.ib().InboxOwnsTurn(id, entry.turn)
		if ok && !owned && e.failoverAllowed(bot, id) {
			policy = e.turnPolicy(turn)
		}
	}
	e.mu.Unlock()
	if policy == nil {
		return primary(ctx, req)
	}
	return &failoverStream{e: e, ctx: ctx, turn: turn, policy: policy, req: req, original: req.Provider + "/" + req.Model, primary: primary}, nil
}

func (e *Engine) openModel(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if e.cfg.Models == nil {
		return nil, errors.New("no model gateway is configured")
	}
	return e.cfg.Models.Stream(ctx, req)
}

type recvResult struct {
	chunk llm.Chunk
	err   error
}

// failoverStream is core/failover.js stream: each attempt is buffered until it
// shows work, and an attempt that fails before it showed any, ran no tool and
// failed in a way the policy follows goes on with the next backup Agent.
type failoverStream struct {
	e        *Engine
	ctx      context.Context
	turn     *failoverTurn
	policy   *FailoverPolicy
	req      llm.Request
	primary  func(context.Context, llm.Request) (llm.Stream, error)
	original string
	ref      string
	last     *handoff

	att  *attempt
	out  []llm.Chunk
	done bool
	end  error
}

type attempt struct {
	stream    llm.Stream
	ctx       context.Context
	cancel    context.CancelFunc
	timer     Timer
	deadline  chan struct{}
	pending   chan recvResult
	backup    bool
	before    int
	early     []llm.Chunk
	published bool
}

func workContent(c llm.Chunk) bool {
	return c.Type != llm.ChunkUsage && c.Type != llm.ChunkBlockStart && c.Type != llm.ChunkFinish
}

func (s *failoverStream) Recv() (llm.Chunk, error) {
	for {
		if len(s.out) > 0 {
			chunk := s.out[0]
			s.out = s.out[1:]
			return chunk, nil
		}
		if s.done {
			return llm.Chunk{}, s.end
		}
		s.advance()
	}
}

func (s *failoverStream) Close() error {
	if s.att != nil {
		s.att.cancel()
		if s.att.timer != nil {
			s.att.timer.Stop()
		}
		err := s.att.stream.Close()
		s.att = nil
		return err
	}
	return nil
}

func (s *failoverStream) open() {
	e := s.e
	e.mu.Lock()
	if s.ref == "" {
		s.ref = s.turn.selected
		if s.ref == "" {
			s.ref = s.original
		}
	}
	if !slices.Contains(s.turn.tried, s.ref) {
		s.turn.tried = append(s.turn.tried, s.ref)
	}
	before := 0
	if entry := e.live[s.turn.id]; entry != nil {
		before = entry.toolCount
	}
	e.mu.Unlock()
	req := s.req
	backup := s.ref != s.original
	if backup {
		req.Provider, req.Model, _ = strings.Cut(s.ref, "/")
	}
	ctx, cancel := context.WithCancel(s.ctx)
	att := &attempt{ctx: ctx, cancel: cancel, deadline: make(chan struct{}), backup: backup, before: before}
	if t := s.policy.TimeoutSeconds; t != nil {
		att.timer = e.cfg.AfterFunc(time.Duration(*t)*time.Second, func() {
			close(att.deadline)
			cancel()
		})
	}
	open := s.primary
	if backup {
		open = e.openModel
	}
	stream, err := open(ctx, req)
	if err != nil {
		stream = failedStream{err}
	}
	att.stream = stream
	s.att = att
}

type failedStream struct{ err error }

func (f failedStream) Recv() (llm.Chunk, error) { return llm.Chunk{}, f.err }
func (f failedStream) Close() error             { return nil }

func (s *failoverStream) advance() {
	if s.att == nil {
		s.open()
	}
	att := s.att
	if att.pending == nil {
		att.pending = make(chan recvResult, 1)
		stream := att.stream
		go func(ch chan<- recvResult) {
			chunk, err := stream.Recv()
			ch <- recvResult{chunk, err}
		}(att.pending)
	}
	var outcome *llm.Chunk
	var failure *llm.Failure
	select {
	case r := <-att.pending:
		att.pending = nil
		switch {
		case s.ctx.Err() != nil:
		case r.err == io.EOF:
			failure = errNoStream
		case r.err != nil:
			failure = failureOf(r.err)
		case r.chunk.Type == llm.ChunkFinish:
			chunk := r.chunk
			outcome = &chunk
			if f := chunk.Finish; f != nil && f.Kind == llm.FinishError && f.Failure != nil {
				failure = f.Failure
			}
		default:
			if att.published || workContent(r.chunk) || len(att.early) >= 24 {
				s.out = append(append(s.out, att.early...), r.chunk)
				att.early, att.published = nil, true
			} else {
				att.early = append(att.early, r.chunk)
			}
			return
		}
	case <-att.deadline:
		failure = errDeadline
	case <-s.ctx.Done():
	}
	s.finish(outcome, failure)
}

// closeWithGrace closes an attempt's stream, reporting whether it closed in time.
func (s *failoverStream) closeWithGrace(att *attempt, failed bool) bool {
	closed := make(chan error, 1)
	go func() {
		if failed {
			// A native stream can finish a step while its CLI still awaits a
			// tool result. On failure only, stop that CLI before switching.
			if stream, ok := att.stream.(interface{ Abort() }); ok {
				// The canceled reader releases the native event queue before
				// Abort drains it. Two consumers could split the stop receipt.
				if att.pending != nil {
					<-att.pending
				}
				stream.Abort()
			}
		}
		closed <- att.stream.Close()
	}()
	grace := make(chan struct{})
	timer := s.e.cfg.AfterFunc(s.e.cfg.CloseGrace, func() { close(grace) })
	defer timer.Stop()
	select {
	case err := <-closed:
		return err == nil
	case <-grace:
		return false
	}
}

func (s *failoverStream) finish(outcome *llm.Chunk, failure *llm.Failure) {
	att := s.att
	if att.timer != nil {
		att.timer.Stop()
	}
	deadlineExpired := false
	select {
	case <-att.deadline:
		deadlineExpired = true
	default:
	}
	att.cancel()
	cleanup := s.closeWithGrace(att, failure != nil || deadlineExpired)
	s.att = nil
	if s.ctx.Err() != nil {
		s.out = append(s.out, att.early...)
		s.out = append(s.out, llm.Chunk{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: llm.FinishAborted,
			Failure: &llm.Failure{Code: llm.CodeAborted, Message: "The turn was stopped."}}})
		s.done, s.end = true, io.EOF
		return
	}
	if deadlineExpired {
		outcome, failure = nil, errDeadline
	}
	e := s.e
	e.mu.Lock()
	category := Trigger("")
	if failure != nil {
		category, _ = FailoverTrigger(*failure)
	}
	changed := false
	if entry := e.live[s.turn.id]; entry != nil {
		changed = entry.toolCount > att.before
	}
	bot, ok := e.botOf(s.turn.botID)
	eligible := !e.closed && cleanup && !att.published && !changed && category != "" && s.policy.follows(category) &&
		ok && e.failoverAllowed(bot, s.turn.id) && (s.turn.policy == nil || samePolicy(bot.Failover, s.turn.policy))
	if eligible {
		candidate := ""
		if s.turn.policy != nil {
			for _, option := range s.policy.Agents {
				if !slices.Contains(s.turn.tried, option) && !e.remoteRef(option) && !strings.HasPrefix(option, "local-sandbox-") {
					candidate = option
					break
				}
			}
		}
		if candidate != "" {
			s.last = &handoff{category: category, from: s.ref}
			s.ref = candidate
			s.turn.selected = candidate
			e.mu.Unlock()
			return
		}
		s.turn.handoff = &handoff{category: category, from: s.ref}
	} else {
		s.turn.handoff = nil
	}
	aborted := outcome != nil && outcome.Finish != nil && outcome.Finish.Kind == llm.FinishAborted
	if att.backup && failure == nil && !aborted && s.last != nil {
		e.addRow(s.turn.botID, FailoverRow{ID: e.cfg.NewID(), Kind: "agent", SessionID: s.turn.id, Status: "switched",
			From: s.last.from, Target: s.ref, Trigger: s.last.category, At: e.now()})
	}
	e.mu.Unlock()
	s.out = append(s.out, att.early...)
	s.done = true
	switch {
	case outcome != nil:
		s.out = append(s.out, *outcome)
		s.end = io.EOF
	case failure != nil:
		s.end = failure
	default:
		s.end = io.EOF
	}
}

type finishInput struct {
	failure   *Failure
	reason    EndReason
	toolCount int
	wroteText bool
	text      string
	info      *Source
	joined    []Joined
	switched  bool
}

// failoverActive: the Bot still runs this task on this host.
func (e *Engine) failoverActive(botID, sessionID string) bool {
	bot, ok := e.botOf(botID)
	return !e.closed && ok && !bot.Private && !e.readOnly() && !bot.Sandboxed && sessionID != ""
}

// RoomFailover is the group side of a member's failover to backup Bots
// (core/failover.js with groups.js), optional on Hooks. Its methods are called
// with the engine's lock held and must not call the engine.
type RoomFailover interface {
	// RoomFailoverInput is the task a round call offers a backup Bot: the user's
	// message that opened the round, without the member's group prompt. False for
	// a call that offers none (a Bot's call, a goal post).
	RoomFailoverInput(exchangeID string) (text string, images, files []json.RawMessage, ok bool)
	// RoomFailoverTarget reports a member of the group that may take over another
	// member's task there: both are members, the target answers nothing in the
	// running round, and the permissions match (the group's own preset, else each
	// Bot's).
	RoomFailoverTarget(roomID, botID, targetID string) bool
	// RoomFailoverSession is the target's session in the group, made when it has
	// none yet.
	RoomFailoverSession(ctx context.Context, roomID, botID string) (string, error)
}

// roomTaskInput is a group call's task for a backup Bot (failover.js taskInput
// with roomInput).
func (e *Engine) roomTaskInput(m Message, source Source) *taskInput {
	rooms, ok := e.hooks.(RoomFailover)
	if !ok || source.ExchangeID == "" {
		return nil
	}
	text, images, files, ok := rooms.RoomFailoverInput(source.ExchangeID)
	if !ok {
		return nil
	}
	return &taskInput{text: text, images: images, files: files, source: source, content: m.Content}
}

// eligibleTarget is a Bot that may take over a failed task (core/failover.js).
func (e *Engine) eligibleTarget(bot Bot, targetID, sessionID, roomID string) bool {
	target, ok := e.botOf(targetID)
	if !ok || target.ID == bot.ID || target.Private || e.botState(target.ID).Blocked != nil || target.Kickoff ||
		target.Sandboxed || target.RemoteModel {
		return false
	}
	if roomID != "" {
		rooms, ok := e.hooks.(RoomFailover)
		if !ok || !rooms.RoomFailoverTarget(roomID, bot.ID, target.ID) {
			return false
		}
		return !e.hooks.WaitsForApproval(sessionID)
	}
	return target.Permission == bot.Permission && !e.hooks.WaitsForApproval(sessionID)
}

// finishFailoverTurn ends a turn's failover record (turns.md §8.2): a failed task
// of a turn that ran nothing and wrote nothing goes to a backup Bot, and true says
// the backup took it, so the turn answers no one.
func (e *Engine) finishFailoverTurn(id string, in finishInput) bool {
	turn := e.failover.turns[id]
	if turn == nil {
		return false
	}
	delete(e.failover.turns, id)
	if e.closed || in.switched || (in.reason.Kind == EndAborted && in.reason.Reason != nil && in.reason.Reason.Kind == CauseDisposed) {
		return false
	}
	if turn.handoff == nil && len(turn.tried) == 0 && in.failure != nil {
		category, ok := FailoverTrigger(llm.Failure{Code: in.failure.Code, Status: in.failure.Status, Message: in.failure.Message})
		if ok && e.turnPolicy(turn).follows(category) {
			bot, _ := e.botOf(turn.botID)
			turn.handoff = &handoff{category: category, from: bot.Model}
		}
	}
	canReplay := turn.handoff != nil && len(turn.inputs) == 1 && in.toolCount == 0 && !in.wroteText && len(in.joined) == 0
	if turn.job != nil {
		row, ok := e.row(*turn.job)
		if !ok || row.Status == "stopped" {
			return false
		}
		if in.failure != nil && canReplay && row.Policy.follows(turn.handoff.category) && e.failoverActive(turn.job.botID, row.SessionID) {
			e.updateRow(*turn.job, func(row *FailoverRow) {
				row.Status, row.ExchangeID, row.Submitted = "queued", "", false
			})
			input := turn.inputs[0]
			input.text = automaticPrefix.ReplaceAllString(input.text, "")
			e.deliverNext(*turn.job, input, id)
		} else {
			e.finishRow(*turn.job, endStatus(in.reason), id, in.text)
		}
		return false
	}
	bot, ok := e.botOf(turn.botID)
	policy := turn.policy
	if !ok || in.failure == nil || !canReplay || policy == nil || len(policy.Bots) == 0 || bot.Private ||
		!samePolicy(bot.Failover, policy) || !e.failoverActive(bot.ID, id) {
		return false
	}
	input := turn.inputs[0]
	original := e.origin.messageSource(input.source, nil)
	if root := original.root(); root != "person" && root != "schedule" {
		return false
	}
	roomID := ""
	if owner := e.owner(id); owner.Kind == GroupMember {
		roomID = owner.RoomID
	}
	if !slices.ContainsFunc(policy.Bots, func(target string) bool { return e.eligibleTarget(bot, target, id, roomID) }) {
		return false
	}
	row := FailoverRow{ID: e.cfg.NewID(), Kind: "bot", SessionID: id, Status: "queued", From: turn.handoff.from,
		Trigger: turn.handoff.category, At: e.now(), Policy: policy, Tried: []string{}, Initiator: delegatedOrigin(original, bot.ID), RoomID: roomID}
	if info := in.info; info != nil && info.Role == "request" && info.SenderSessionID != "" && info.Audience != "user" {
		reply := *info
		row.Reply = &reply
	}
	e.addRow(bot.ID, row)
	e.deliverNext(jobRef{bot.ID, row.ID}, input, id)
	return true
}

func endStatus(reason EndReason) string {
	switch reason.Kind {
	case EndCompleted:
		return "completed"
	case EndAborted:
		return "stopped"
	}
	return "failed"
}

// deliverNext hands the task to the next backup Bot once the event being
// dispatched went through the pipeline.
func (e *Engine) deliverNext(ref jobRef, input taskInput, sourceSession string) {
	e.failover.pending[ref.rowID] = true
	e.later(func() {
		defer delete(e.failover.pending, ref.rowID)
		delivered, err := e.dispatchFailover(ref, input, sourceSession)
		row, ok := e.row(ref)
		unfinished := ok && row.Status != "stopped"
		if err != nil {
			e.warn("godbot: failover transfer did not settle: %s", err)
			if !row.Submitted && unfinished {
				e.finishRow(ref, "exhausted", row.SessionID, "")
			}
			return
		}
		if !delivered && unfinished {
			e.finishRow(ref, "exhausted", row.SessionID, "")
		}
	})
}

func (e *Engine) dispatchFailover(ref jobRef, input taskInput, sourceSession string) (bool, error) {
	if e.cfg.RetireLegacyFailover {
		return false, nil
	}
	bot, _ := e.botOf(ref.botID)
	row, ok := e.row(ref)
	if !ok {
		return false, nil
	}
	required := e.cfg.Team.PermissionPreset(sourceSession)
	for _, id := range row.Policy.Bots {
		row, _ = e.row(ref)
		if !e.failoverActive(bot.ID, row.SessionID) || row.Status == "stopped" {
			return false, nil
		}
		if slices.Contains(row.Tried, id) || !e.eligibleTarget(bot, id, sourceSession, row.RoomID) {
			continue
		}
		e.updateRow(ref, func(r *FailoverRow) { r.Tried = append(r.Tried, id) })
		var sessionID string
		if row.RoomID != "" {
			sessionID = e.roomSession(row.RoomID, id)
			if rooms, ok := e.hooks.(RoomFailover); ok && sessionID == "" {
				made, err := rooms.RoomFailoverSession(background, row.RoomID, id)
				if err != nil {
					e.warn("godbot: failover destination unavailable: %s", err)
					continue
				}
				sessionID = made
			}
			if sessionID == "" || !e.eligibleTarget(bot, id, sourceSession, row.RoomID) {
				continue
			}
		} else {
			var err error
			sessionID, err = e.cfg.Team.NewConversation(background, id, "Failover · "+bot.Name)
			if err != nil {
				e.warn("godbot: failover destination unavailable: %s", err)
				continue
			}
		}
		if sessionID == "" || e.cfg.Team.PermissionPreset(sessionID) != required {
			continue
		}
		exchangeID := e.cfg.NewID()
		e.updateRow(ref, func(r *FailoverRow) {
			r.TargetBotID, r.TargetSessionID, r.ExchangeID, r.Status = id, sessionID, exchangeID, "queued"
		})
		text := "Automatic failover from " + bot.Name + ". Continue the task below and report the outcome.\n\n" + input.text
		files := slices.Clone(input.files)
		length := 0
		if utf16Len(text) > MessageInlineMax {
			if long, ok := e.hooks.AttachLong(text, "Failover task.txt"); ok {
				text, files, length = long.Text, append(files, long.Files...), long.Length
			}
		}
		e.updateRow(ref, func(r *FailoverRow) { r.Submitted = true })
		d := Delivery{From: bot.ID, FromPart: row.SessionID, To: id, SessionID: sessionID, ExchangeID: exchangeID, Text: text,
			Images: input.images, Files: files, Length: length, Initiator: row.Initiator}
		if row.RoomID != "" {
			d.Role, d.RoomID, d.Note = "room", row.RoomID, "automatic failover"
		} else {
			d.Role, d.Audience = "request", "user"
		}
		if _, err := e.deliverLocked(background, d); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// finishRow ends a backup task; the Bot that asked for the original task is told.
func (e *Engine) finishRow(ref jobRef, status, sessionID, text string) {
	var reply *Source
	e.updateRow(ref, func(row *FailoverRow) {
		row.Status, row.FinishedAt = status, e.now()
		reply = row.Reply
	})
	if reply == nil {
		return
	}
	message := text
	if message == "" {
		message = "Automatic failover for " + e.botName(ref.botID) + " ended (" + status + ")."
	}
	e.sendAnswer(sessionID, *reply, message, e.botName(ref.botID))
}

// cancelFailover stops a chat's backup tasks and the turns that run them
// (SEM-FAIL-005).
func (e *Engine) cancelFailover(botID, sessionID string) bool {
	refs := e.rowsWhere(func(owner string, row FailoverRow) bool {
		return row.live() && owner == botID && row.SessionID == sessionID
	})
	for _, ref := range refs {
		row, _ := e.row(ref)
		e.finishRow(ref, "stopped", row.SessionID, "")
		if row.TargetSessionID != "" && row.ExchangeID != "" {
			e.stopRoomTurn(row.TargetSessionID, row.ExchangeID)
		}
	}
	return len(refs) > 0
}

// HandoffActive reports a backup Bot still handling a task of this chat.
func (e *Engine) handoffActive(sessionID string) bool {
	return len(e.rowsWhere(func(_ string, row FailoverRow) bool { return row.live() && row.SessionID == sessionID })) > 0
}

// failoverAtStartup: a restart before the destination was recorded leaves
// nothing to resume (SEM-FAIL-006).
func (e *Engine) failoverAtStartup() {
	refs := e.rowsWhere(func(_ string, row FailoverRow) bool {
		return row.live() && (row.ExchangeID == "" || e.cfg.RetireLegacyFailover && !row.Submitted)
	})
	for _, ref := range refs {
		row, _ := e.row(ref)
		if e.failover.turns[row.SessionID] == nil && !e.failover.pending[row.ID] {
			e.finishRow(ref, "exhausted", row.SessionID, "")
		}
	}
}

// reconcileFailover ends a backup task whose turn ended unseen.
func (e *Engine) reconcileFailover(id, exchangeID string, reason EndReason, text string) {
	if ref := e.handoffAt(id, exchangeID); ref != nil {
		e.finishRow(*ref, endStatus(reason), id, text)
	}
}
