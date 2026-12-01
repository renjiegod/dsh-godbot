// Ported from src/host/team-runtime/core/local-agents/model-options.js and the
// model listing of core/local-agents/codex.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SpeedOption is Godbot's id for the speed of the answer: one control for every
// CLI that has one (Codex service tiers, Claude Code fast mode).
const SpeedOption = "speed"

// Model is one model a CLI serves, as its catalog lists it.
type Model struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Description     string        `json:"description,omitempty"`
	InputModalities []string      `json:"inputModalities,omitempty"`
	Efforts         []Effort      `json:"-"`
	Options         []ModelOption `json:"-"`
}

// Effort is one thinking level a model takes.
type Effort struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ModelOption is an option a model offers beyond the model and its thinking level
// (model-options.js): a select with values, or a toggle.
type ModelOption struct {
	ID           string        `json:"id"`
	Type         string        `json:"type"` // select or toggle
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	Values       []OptionValue `json:"values,omitempty"`
	DefaultValue any           `json:"defaultValue,omitempty"`
}

// OptionValue is one value of a select. Native is what the CLI takes for it
// (Codex's tier id); it never reaches a window.
type OptionValue struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Native      any    `json:"-"`
}

// optionError is a refusal of a pick, worded for the person who made it (the JS
// host's messages).
type optionError string

func (e optionError) Error() string { return string(e) }

// ErrNoCatalog: the CLI does not list its models; only its default is offered.
var ErrNoCatalog = errors.New("this agent does not list its models")

// ListModels asks the CLI which models it serves (Codex model/list). The process
// it starts stays only while a conversation uses it.
func (e *Engine) ListModels(ctx context.Context, cwd string) ([]Model, error) {
	c, ok := e.proto.(*codexProto)
	if !ok {
		return nil, ErrNoCatalog
	}
	p, err := c.ensure(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if c.sessions() == 0 {
			_ = c.close(context.Background(), false)
		}
	}()
	reply, err := p.request(ctx, "model/list", map[string]any{}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var listed struct {
		Data   []codexModel `json:"data"`
		Models []codexModel `json:"models"`
	}
	if err := json.Unmarshal(reply, &listed); err != nil {
		return nil, err
	}
	entries := listed.Data
	if entries == nil {
		entries = listed.Models
	}
	// Service tiers are the only per-model option Codex lists; the config is read
	// only when some model has one.
	configured := ""
	for _, entry := range entries {
		if codexSpeedOption(entry, "") != nil {
			raw, err := p.request(ctx, "config/read", map[string]any{"cwd": cwd, "includeLayers": false}, 15*time.Second)
			if err == nil {
				configured = strings.TrimSpace(decode[struct {
					Config struct {
						ServiceTier string `json:"service_tier"`
					} `json:"config"`
				}](raw).Config.ServiceTier)
			}
			break
		}
	}
	models := make([]Model, 0, len(entries))
	for _, entry := range entries {
		id := firstNonEmpty(entry.ID, entry.Model)
		if id == "" || id == "default" {
			continue
		}
		model := Model{ID: id, Name: firstNonEmpty(entry.DisplayName, entry.Name, id), Description: clipText(entry.Description, 240)}
		for _, kind := range entry.InputModalities {
			if kind != "audio" {
				model.InputModalities = append(model.InputModalities, kind)
			}
		}
		if speed := codexSpeedOption(entry, configured); speed != nil {
			model.Options = []ModelOption{*speed}
		}
		// The app-server's default level is left out on purpose: sent on every turn,
		// it would override the level the user set in their own Codex config.
		for _, level := range entry.SupportedReasoningEfforts {
			if level.ReasoningEffort == "" {
				continue
			}
			model.Efforts = append(model.Efforts, Effort{ID: level.ReasoningEffort, Name: level.ReasoningEffort, Description: level.Description})
		}
		models = append(models, model)
	}
	return models, nil
}

type codexModel struct {
	ID                        string   `json:"id"`
	Model                     string   `json:"model"`
	DisplayName               string   `json:"displayName"`
	Name                      string   `json:"name"`
	Description               string   `json:"description"`
	InputModalities           []string `json:"inputModalities"`
	SupportedReasoningEfforts []struct {
		ReasoningEffort string `json:"reasoningEffort"`
		Description     string `json:"description"`
	} `json:"supportedReasoningEfforts"`
	ServiceTiers []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"serviceTiers"`
	AdditionalSpeedTiers []string `json:"additionalSpeedTiers"`
	DefaultServiceTier   *string  `json:"defaultServiceTier"`
}

// Codex names the standard tier "default" and its fast tier "priority" ("fast" is
// an alias the app-server still takes).
func tierSpeed(tier string) string {
	switch tier {
	case "default":
		return "standard"
	case "priority", "fast":
		return "fast"
	}
	return tier
}

func clipText(text string, max int) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > max {
		return string(runes[:max])
	}
	return text
}

// codexSpeedOption is a Codex model's speed control from its model/list entry, or
// nil when it has only the standard tier (model-options.js codexSpeedOption).
// configured is the tier the user's Codex config picks.
func codexSpeedOption(entry codexModel, configured string) *ModelOption {
	type tier struct{ native, name, description string }
	var listed []tier
	if len(entry.ServiceTiers) > 0 {
		for _, t := range entry.ServiceTiers {
			listed = append(listed, tier{clipText(t.ID, 64), clipText(t.Name, 64), clipText(t.Description, 240)})
		}
	} else {
		for _, id := range entry.AdditionalSpeedTiers {
			listed = append(listed, tier{native: clipText(id, 64)})
		}
	}
	values := []OptionValue{{ID: "standard", Name: "Standard", Native: "default"}}
	for _, t := range listed {
		id := tierSpeed(t.native)
		if id == "" || hasValue(values, id) {
			continue
		}
		name := t.name
		if name == "" {
			switch id {
			case "fast":
				name = "Fast"
			case "ultrafast":
				name = "Ultrafast"
			default:
				name = id
			}
		}
		values = append(values, OptionValue{ID: id, Name: name, Description: t.description, Native: t.native})
	}
	if len(values) < 2 {
		return nil
	}
	defaultValue := "standard"
	wanted := []string{configured}
	if entry.DefaultServiceTier != nil {
		wanted = append(wanted, *entry.DefaultServiceTier)
	}
	for _, w := range wanted {
		if w == "" {
			continue
		}
		if id := tierSpeed(w); hasValue(values, id) {
			defaultValue = id
			break
		}
	}
	return &ModelOption{ID: SpeedOption, Type: "select", Name: "Speed", Values: values, DefaultValue: defaultValue}
}

func hasValue(values []OptionValue, id string) bool {
	for _, v := range values {
		if v.ID == id {
			return true
		}
	}
	return false
}

// NativeOptions is what one turn hands the CLI for the options its model offers:
// every offered option, with the native value of the Bot's pick, nil where the Bot
// has none (model-options.js nativeOptions). Nil when the model offers none.
func NativeOptions(offered []ModelOption, picks map[string]any) map[string]any {
	if len(offered) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, option := range offered {
		pick := picks[option.ID]
		if option.Type == "toggle" {
			if b, ok := pick.(bool); ok {
				out[option.ID] = b
			} else {
				out[option.ID] = nil
			}
			continue
		}
		out[option.ID] = nil
		for _, value := range option.Values {
			if s, ok := pick.(string); ok && value.ID == s {
				if value.Native != nil {
					out[option.ID] = value.Native
				} else {
					out[option.ID] = value.ID
				}
			}
		}
	}
	return out
}

// AppliedPicks are the picks that apply to a model, by option id.
func AppliedPicks(offered []ModelOption, picks map[string]any) map[string]any {
	out := map[string]any{}
	for _, option := range offered {
		pick, ok := picks[option.ID]
		if !ok {
			continue
		}
		if option.Type == "toggle" {
			if _, isBool := pick.(bool); isBool {
				out[option.ID] = pick
			}
			continue
		}
		if s, isText := pick.(string); isText && hasValue(option.Values, s) {
			out[option.ID] = s
		}
	}
	return out
}

func normalizeName(value string) string {
	return strings.NewReplacer(" ", "", "_", "", "-", "", "\t", "").Replace(strings.ToLower(strings.TrimSpace(value)))
}

// ResolveOptionValue is one pick for one option as stored: a value id, or a
// boolean for a toggle. Names match too ("fast", "Ultrafast").
func ResolveOptionValue(option ModelOption, wanted any) (any, error) {
	if option.Type == "toggle" {
		if b, ok := wanted.(bool); ok {
			return b, nil
		}
		switch strings.ToLower(strings.TrimSpace(fmt.Sprint(wanted))) {
		case "true", "on", "yes":
			return true, nil
		case "false", "off", "no":
			return false, nil
		}
		return nil, fmt.Errorf("%s is on or off", option.Name)
	}
	key := normalizeName(fmt.Sprint(wanted))
	var found []OptionValue
	for _, value := range option.Values {
		if normalizeName(value.ID) == key || normalizeName(value.Name) == key {
			found = append(found, value)
		}
	}
	if len(found) == 1 {
		return found[0].ID, nil
	}
	names := make([]string, 0, len(option.Values))
	for _, value := range option.Values {
		names = append(names, value.Name)
	}
	return nil, fmt.Errorf("%s %v is not available. Available: %s", option.Name, wanted, strings.Join(names, ", "))
}

// PatchModelOptions is a Bot's picks after a patch: nil or "" clears a pick,
// anything else must be a value the model offers now. Picks for options the model
// does not offer stay. Nil when no pick is left.
func PatchModelOptions(current, patch map[string]any, offered []ModelOption) (map[string]any, error) {
	next := map[string]any{}
	for id, value := range current {
		next[id] = value
	}
	for id, wanted := range patch {
		if wanted == nil || wanted == "" {
			delete(next, id)
			continue
		}
		var option *ModelOption
		for i := range offered {
			if offered[i].ID == id {
				option = &offered[i]
			}
		}
		if option == nil {
			if id == SpeedOption {
				return nil, optionError("This model has no speed options")
			}
			return nil, optionError("This model has no option " + id)
		}
		value, err := ResolveOptionValue(*option, wanted)
		if err != nil {
			return nil, err
		}
		next[id] = value
	}
	if len(next) == 0 {
		return nil, nil
	}
	return next, nil
}
