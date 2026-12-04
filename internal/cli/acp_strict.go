package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

func strictACPMode(def Definition, preset Preset, modes []string) string {
	// Both stock adapters offer a plan mode that can write plan files. Their
	// unrestricted modes qualify only when the host explicitly approved that
	// preset for this turn.
	unrestricted := ""
	switch def.ID {
	case "opencode":
		unrestricted = "build"
	case "gemini-cli":
		unrestricted = "yolo"
	}
	if unrestricted != "" && !def.Custom {
		if preset == DangerFullAccess && slices.Contains(modes, unrestricted) {
			return unrestricted
		}
		return ""
	}
	if preset == ReadOnly {
		for _, candidate := range []string{"read-only", "readonly", "read_only", "plan"} {
			if slices.Contains(modes, candidate) {
				return candidate
			}
		}
		return ""
	}
	if len(modes) == 0 {
		return ""
	}
	return ACPMode(preset, modes, def.Modes)
}

func (s *acpSession) configureStrict(ctx context.Context, o OpenOptions) error {
	a := s.proto
	a.mu.Lock()
	mode := strictACPMode(a.engine.Def, o.Preset, s.modes)
	a.mu.Unlock()
	if mode == "" {
		return coded(CodeError, "the ACP agent does not advertise a mode for the Bot's permission preset")
	}
	type choice struct{ category, value string }
	options := []choice{{"mode", mode}}
	if o.Model != "" && o.Model != "default" {
		options = append(options, choice{"model", o.Model})
	}
	if o.Effort != "" {
		options = append(options, choice{"thought_level", o.Effort})
	}
	for _, option := range options {
		if err := s.confirmStrictOption(ctx, option.category, option.value); err != nil {
			return err
		}
	}
	a.mu.Lock()
	s.strictOptions = make(map[string]string, len(options))
	for _, option := range options {
		s.strictOptions[option.category] = option.value
	}
	matches := s.strictConfigMatches()
	a.mu.Unlock()
	if !matches {
		return coded(CodeError, "the ACP agent did not retain the confirmed routing configuration")
	}
	return nil
}

// strictConfigMatches is called with the protocol mutex held.
func (s *acpSession) strictConfigMatches() bool {
	for category, want := range s.strictOptions {
		if config := configOptionOf(s.configOptions, category); config != nil {
			if decode[string](config.CurrentValue) != want {
				return false
			}
			if category == "mode" && s.mode != "" && s.mode != want {
				return false
			}
			continue
		}
		if (category == "mode" && s.mode == want) || (category == "model" && s.model == want) {
			continue
		}
		return false
	}
	return true
}

func (s *acpSession) confirmStrictOption(ctx context.Context, category, value string) error {
	a := s.proto
	a.mu.Lock()
	option := configOptionOf(s.configOptions, category)
	p, id := a.peer, s.sessionID
	current, method, parameter := "", "", ""
	switch category {
	case "mode":
		current, method, parameter = s.mode, "session/set_mode", "modeId"
	case "model":
		if slices.Contains(s.models, value) {
			current, method, parameter = s.model, "session/set_model", "modelId"
		}
	}
	a.mu.Unlock()
	if p == nil {
		return coded(CodeExit, "the ACP agent disconnected during configuration")
	}
	if option != nil {
		if decode[string](option.CurrentValue) == value {
			return nil
		}
		if !slices.ContainsFunc(option.Options, func(choice acpOptionValue) bool {
			return firstNonEmpty(choice.ID, choice.Value) == value
		}) {
			return coded(CodeModel, fmt.Sprintf("the ACP agent does not offer the selected %s", category))
		}
		raw, err := p.request(ctx, "session/set_config_option", map[string]any{"sessionId": id, "configId": option.ID, "value": value}, 15*time.Second)
		if err != nil {
			return fmt.Errorf("the ACP agent refused the selected %s: %w", category, err)
		}
		var reply struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		confirmed := (*acpConfigOption)(nil)
		if json.Unmarshal(raw, &reply) == nil {
			confirmed = configOptionOf(reply.ConfigOptions, category)
		}
		if confirmed == nil && reply.ConfigOptions == nil && category == "mode" {
			// Some agents expose a mode option but confirm changes through the
			// older mode RPC. Use the identical advertised mode ID there.
			return s.confirmLegacyStrictOption(ctx, p, id, category, value, method, parameter)
		}
		if confirmed == nil || decode[string](confirmed.CurrentValue) != value {
			return coded(CodeModel, fmt.Sprintf("the ACP agent did not confirm the selected %s", category))
		}
		a.mu.Lock()
		s.configOptions = reply.ConfigOptions
		if category == "mode" {
			s.mode = value
		}
		a.mu.Unlock()
		return nil
	}
	if method == "" {
		return coded(CodeModel, fmt.Sprintf("the ACP agent does not advertise the selected %s", category))
	}
	if current == value {
		return nil
	}
	return s.confirmLegacyStrictOption(ctx, p, id, category, value, method, parameter)
}

func (s *acpSession) confirmLegacyStrictOption(ctx context.Context, p *peer, id, category, value, method, parameter string) error {
	if _, err := p.request(ctx, method, map[string]any{"sessionId": id, parameter: value}, 15*time.Second); err != nil {
		return fmt.Errorf("the ACP agent refused the selected %s: %w", category, err)
	}
	a := s.proto
	a.mu.Lock()
	if category == "mode" {
		s.mode = value
		if option := configOptionOf(s.configOptions, category); option != nil {
			option.CurrentValue, _ = json.Marshal(value)
		}
	} else {
		s.model = value
	}
	a.mu.Unlock()
	return nil
}

func (s *acpSession) promptStrict(ctx context.Context, input []Input, beforePrompt func(context.Context) error) error {
	if beforePrompt == nil {
		return errors.New("the strict ACP prompt has no durable dispatch hook")
	}
	a := s.proto
	a.mu.Lock()
	p, image, matches := a.peer, a.caps.image, s.strictConfigMatches()
	a.mu.Unlock()
	if p == nil {
		return coded(CodeExit, "the ACP agent disconnected before dispatch")
	}
	if !matches {
		return coded(CodeError, "the ACP agent changed its routing configuration before dispatch")
	}
	for _, block := range input {
		if block.Type == "image" && (!image || block.Data == "") {
			return coded(CodeModel, "the ACP agent cannot receive the image attachment")
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := beforePrompt(ctx); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return s.sendPrompt(p, input)
}
