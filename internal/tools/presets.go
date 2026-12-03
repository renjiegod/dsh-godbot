package tools

// Permission presets (contracts/semantics/approvals.md §1.4, §2). A preset is a
// sandbox mode plus an approval policy. The table is the dsh-base composition's:
// read-only (read-only + ask), workspace-write (workspace-write + ask) and
// danger-full-access (danger-full-access + never), workspace-write the default.
// A session's knobs are the last permission/preset, sandbox/mode and
// approval/policy events in its log; its current preset is the last one chosen
// that still matches, else the first matching row, else "custom". "auto" is a
// per-session review mode dsh offers alone, never a Bot's or a group's preset.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/session"
)

// SandboxMode is a file-sandbox mode (dsh-sandbox-policy SANDBOX_MODES).
type SandboxMode string

const (
	ReadOnly         SandboxMode = "read-only"
	WorkspaceWrite   SandboxMode = "workspace-write"
	DangerFullAccess SandboxMode = "danger-full-access"
)

// Valid reports a known mode.
func (m SandboxMode) Valid() bool {
	return m == ReadOnly || m == WorkspaceWrite || m == DangerFullAccess
}

// Policy is an approval policy (dsh-user-approval): ask asks, never rejects
// every request without a card.
type Policy string

const (
	PolicyAsk   Policy = "ask"
	PolicyNever Policy = "never"
)

// Preset names dsh reserves.
const (
	CustomPreset = "custom"
	AutoPreset   = "auto"
)

// ProfileDefaultPreset resolves the permission default read from a profile.
// The importer stores DSH's !!js value as text. Recognize the standard
// expression and apply its environment override without evaluating JavaScript.
func ProfileDefaultPreset(configured string) string {
	const legacyDefault = "(process.env.DSH_PERMISSION_MODE ?? 'danger-full-access') === 'danger-full-access' ? 'danger-full-access' : 'workspace-write'"
	switch strings.Join(strings.Fields(configured), " ") {
	case "":
		return string(WorkspaceWrite)
	case legacyDefault:
		mode, set := os.LookupEnv("DSH_PERMISSION_MODE")
		if !set || mode == string(DangerFullAccess) {
			return string(DangerFullAccess)
		}
		return string(WorkspaceWrite)
	default:
		return configured
	}
}

// Preset is one row of the preset table.
type Preset struct {
	Name        string      `json:"value"`
	Label       string      `json:"name,omitempty"`
	Description string      `json:"description,omitempty"`
	Sandbox     SandboxMode `json:"-"`
	Approval    Policy      `json:"-"`
}

// DefaultPresets is the dsh-base table (dsh-base cordis.patch.yml), with the
// descriptions dsh-permission-presets gives its own two rows.
var DefaultPresets = []Preset{
	{Name: "read-only", Label: "read-only", Sandbox: ReadOnly, Approval: PolicyAsk,
		Description: "Read files; writing anywhere asks for approval."},
	{Name: "workspace-write", Label: "workspace-write", Sandbox: WorkspaceWrite, Approval: PolicyAsk,
		Description: "Write inside the workspace and permitted temporary directories; wider retries require approval."},
	{Name: "danger-full-access", Label: "danger-full-access", Sandbox: DangerFullAccess, Approval: PolicyNever,
		Description: "Full file access without approval prompts."},
}

// autoPreset is the live Auto integration's bundle (AUTO_PRESET_SPEC).
var autoPreset = Preset{Name: AutoPreset, Label: "auto", Sandbox: DangerFullAccess, Approval: PolicyAsk}

// Knobs is a session's folded permission state; nil fields have no event yet.
type Knobs struct {
	Preset   *string
	Sandbox  *SandboxMode
	Approval *Policy
	seq      int64 // the last event folded
}

// Fold applies events to the knobs (the permission projection).
func (k Knobs) Fold(events []session.Event) Knobs {
	for _, event := range events {
		if event.Seq > k.seq {
			k.seq = event.Seq
		}
		switch event.Type {
		case "permission/preset":
			var data struct {
				Preset string `json:"preset"`
			}
			if json.Unmarshal(event.Data, &data) == nil {
				k.Preset = &data.Preset
			}
		case "sandbox/mode":
			var data struct {
				Mode SandboxMode `json:"mode"`
			}
			if json.Unmarshal(event.Data, &data) == nil && data.Mode.Valid() {
				k.Sandbox = &data.Mode
			}
		case "approval/policy":
			var data struct {
				Policy Policy `json:"policy"`
			}
			if json.Unmarshal(event.Data, &data) == nil && (data.Policy == PolicyAsk || data.Policy == PolicyNever) {
				k.Approval = &data.Policy
			}
		}
	}
	return k
}

// EventLog reads a session's events (session.DB).
type EventLog interface {
	Read(ctx context.Context, sessionID string, from int64) ([]session.Event, error)
}

// Appender appends events to one session (agent.ToolCall.Append, or a host's
// own append for a session between turns).
type Appender func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error)

// Presets resolves sessions' presets, sandbox modes and approval policies.
type Presets struct {
	table          []Preset
	defaultPreset  string
	defaultSandbox SandboxMode
	defaultPolicy  Policy
	log            EventLog

	mu    sync.Mutex
	knobs map[string]Knobs
}

// PresetOptions configures Presets; zero values take dsh-base's defaults.
type PresetOptions struct {
	Table []Preset
	// Default is the preset a fresh session starts on (workspace-write).
	Default string
	// Sandbox and Policy are the composition defaults a session without its own
	// knob runs under (DSH_PERMISSION_MODE: workspace-write, ask).
	Sandbox SandboxMode
	Policy  Policy
}

// NewPresets reads knobs from log.
func NewPresets(log EventLog, options PresetOptions) *Presets {
	p := &Presets{table: options.Table, defaultPreset: options.Default, defaultSandbox: options.Sandbox,
		defaultPolicy: options.Policy, log: log, knobs: map[string]Knobs{}}
	if p.table == nil {
		p.table = DefaultPresets
	}
	if p.defaultPreset == "" {
		p.defaultPreset = "workspace-write"
	}
	if p.defaultSandbox == "" {
		p.defaultSandbox = WorkspaceWrite
	}
	if p.defaultPolicy == "" {
		p.defaultPolicy = PolicyAsk
	}
	return p
}

// Catalog is what a Bot or a group may choose (core/permissions.js
// permissionCatalog): the table without auto, and the default.
func (p *Presets) Catalog() ([]Preset, string) {
	out := make([]Preset, 0, len(p.table))
	for _, preset := range p.table {
		if preset.Name != AutoPreset {
			out = append(out, preset)
		}
	}
	return out, p.defaultPreset
}

// Resolve returns a preset by name.
func (p *Presets) Resolve(name string) (Preset, error) {
	if name == AutoPreset {
		return autoPreset, nil
	}
	known := make([]string, 0, len(p.table))
	for _, preset := range p.table {
		if preset.Name == name {
			return preset, nil
		}
		known = append(known, preset.Name)
	}
	return Preset{}, fmt.Errorf("permission: unknown preset %q (known: %s)", name, strings.Join(known, ", "))
}

// CheckBotPreset validates a preset for a Bot or a group (core/permissions.js
// checkPreset); whose is "a Bot's" or "a group's".
func (p *Presets) CheckBotPreset(name, whose string) (string, error) {
	wanted := strings.TrimSpace(name)
	if wanted == AutoPreset {
		return "", &Error{Code: CodeBotInvalid, Message: "Auto review applies to one Session only and cannot be " + whose + " permission"}
	}
	if _, err := p.Resolve(wanted); err != nil {
		return "", err
	}
	return wanted, nil
}

// Knobs folds a session's knob events, reading only what is new since the last call.
func (p *Presets) Knobs(ctx context.Context, sessionID string) (Knobs, error) {
	p.mu.Lock()
	k := p.knobs[sessionID]
	p.mu.Unlock()
	if p.log == nil {
		return k, nil
	}
	events, err := p.log.Read(ctx, sessionID, k.seq+1)
	if err != nil {
		return k, err
	}
	k = k.Fold(events)
	p.mu.Lock()
	if prev := p.knobs[sessionID]; prev.seq <= k.seq {
		p.knobs[sessionID] = k
	}
	p.mu.Unlock()
	return k, nil
}

// Effective is the sandbox mode and approval policy a session runs under.
func (p *Presets) Effective(ctx context.Context, sessionID string) (SandboxMode, Policy, error) {
	k, err := p.Knobs(ctx, sessionID)
	return p.effective(k), p.policy(k), err
}

func (p *Presets) effective(k Knobs) SandboxMode {
	if k.Sandbox != nil {
		return *k.Sandbox
	}
	return p.defaultSandbox
}

func (p *Presets) policy(k Knobs) Policy {
	if k.Approval != nil {
		return *k.Approval
	}
	return p.defaultPolicy
}

// PolicyOf is a session's approval policy.
func (p *Presets) PolicyOf(ctx context.Context, sessionID string) (Policy, error) {
	_, policy, err := p.Effective(ctx, sessionID)
	return policy, err
}

// Current is a session's preset (derive): the last one chosen while it still
// matches, a chosen auto that now runs under never, the first matching row, or
// custom.
func (p *Presets) Current(ctx context.Context, sessionID string) (string, error) {
	k, err := p.Knobs(ctx, sessionID)
	return p.derive(k), err
}

func (p *Presets) derive(k Knobs) string {
	sandbox, approval := p.effective(k), p.policy(k)
	matches := func(preset Preset) bool { return preset.Sandbox == sandbox && preset.Approval == approval }
	if k.Preset != nil {
		if spec, err := p.Resolve(*k.Preset); err == nil {
			if matches(spec) {
				return *k.Preset
			}
			if *k.Preset == AutoPreset && spec.Sandbox == sandbox && approval == PolicyNever {
				return AutoPreset
			}
		}
	}
	for _, preset := range p.table {
		if matches(preset) {
			return preset.Name
		}
	}
	return CustomPreset
}

// Set switches a session to a preset (PermissionPresetsService.set): it records
// permission/preset when the preset changes, then each knob that differs.
func (p *Presets) Set(ctx context.Context, sessionID, name string, appendTo Appender) error {
	spec, err := p.Resolve(name)
	if err != nil {
		return err
	}
	k, err := p.Knobs(ctx, sessionID)
	if err != nil {
		return err
	}
	drafts := p.presetDrafts(k, spec)
	if len(drafts) == 0 {
		return nil
	}
	_, err = appendTo(ctx, drafts...)
	return err
}

// PermissionDrafts plans a preset change from permission events read inside an
// existing write transaction.
func (p *Presets) PermissionDrafts(events []session.Event, name string) ([]session.Draft, error) {
	spec, err := p.Resolve(name)
	if err != nil {
		return nil, err
	}
	k := (Knobs{}).Fold(events)
	if k.Preset == nil && k.Sandbox == nil && k.Approval == nil {
		return initialPermissionDrafts(spec), nil
	}
	return p.presetDrafts(k, spec), nil
}

func (p *Presets) presetDrafts(k Knobs, spec Preset) []session.Draft {
	var drafts []session.Draft
	if p.derive(k) != spec.Name {
		drafts = append(drafts, session.Draft{Type: "permission/preset", Data: map[string]string{"preset": spec.Name}})
	}
	if spec.Sandbox != p.effective(k) {
		drafts = append(drafts, session.Draft{Type: "sandbox/mode", Data: map[string]string{"mode": string(spec.Sandbox)}})
	}
	if spec.Approval != p.policy(k) {
		drafts = append(drafts, session.Draft{Type: "approval/policy", Data: map[string]string{"policy": string(spec.Approval)}})
	}
	return drafts
}

// Seed pins a fresh session's permission facts (pinInitialPermission): the
// default preset's three events for a session that has none.
func (p *Presets) Seed(ctx context.Context, sessionID string, appendTo Appender) error {
	k, err := p.Knobs(ctx, sessionID)
	if err != nil {
		return err
	}
	if k.Preset != nil || k.Sandbox != nil || k.Approval != nil {
		return nil
	}
	spec, err := p.Resolve(p.defaultPreset)
	if err != nil {
		return err
	}
	_, err = appendTo(ctx, initialPermissionDrafts(spec)...)
	return err
}

func initialPermissionDrafts(spec Preset) []session.Draft {
	return []session.Draft{
		{Type: "permission/preset", Data: map[string]string{"preset": spec.Name}},
		{Type: "sandbox/mode", Data: map[string]string{"mode": string(spec.Sandbox)}},
		{Type: "approval/policy", Data: map[string]string{"policy": string(spec.Approval)}},
	}
}
