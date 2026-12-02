// Bot skills and the shared capability library adapted from Godbot 0.2.71
// core/bot-skills.js and core/capabilities.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"

	"crypto/sha256"
	"encoding/hex"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/turns"
	"gopkg.in/yaml.v3"
)

// A Bot's own skills are SKILL.md folders under <home>/skills/bots/<Bot>/; the
// Bot reads them with read_bot_skill and writes them with save_bot_skill, and the
// user turns each on or off in the Bot's details (bot.disabledSkills). Shared
// capabilities are the team's library (state.capabilities.items): skills, MCP
// servers and packs of them, which the user or a Bot attaches to Bots
// (bot.capabilities). An attached skill is in the Bot's skill catalog and loads
// with the skill tool; an MCP server's client is P6's connector work, so its
// status reads as not connected here.

const skillFile = "SKILL.md"
const skillMax = 64 * 1024

var (
	skillNameRE      = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	capabilityNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	frontmatterRE    = regexp.MustCompile(`(?s)^\x{FEFF}?---[ \t]*\r?\n(.*?)(?m:^)---[ \t]*(?:\r?\n|$)`)
)

func validSkillName(name string) bool { return len(name) <= 64 && skillNameRE.MatchString(name) }

func botFolder(id string) string {
	if len(id) <= 128 && regexp.MustCompile(`^[\w-]{1,128}$`).MatchString(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (r *Runtime) skillFolders(botID string) []string {
	return []string{"skills", "bots", botFolder(botID)}
}

// botSkillsDir is a Bot's skills folder.
func (r *Runtime) botSkillsDir(botID string) string {
	return filepath.Join(append([]string{r.home.Dir}, r.skillFolders(botID)...)...)
}

// checkedDir walks folders under root and never follows a link: the folders are
// the Bot's to write.
func checkedDir(root string, folders []string, create bool) (string, error) {
	dir := root
	for _, folder := range folders {
		dir = filepath.Join(dir, folder)
		if create {
			if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", refused("Bot skill directories must be ordinary directories.")
		}
	}
	return dir, nil
}

func readSkillFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", refused("Bot skill files must be ordinary files.")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", refused("Bot skill files must be ordinary files.")
	}
	data, err := io.ReadAll(io.LimitReader(f, skillMax+1))
	if err != nil {
		return "", err
	}
	if len(data) > skillMax {
		return "", refused("Bot skill files are limited to 64 KiB.")
	}
	return string(data), nil
}

type botSkill struct {
	Name         string
	Description  string
	Discoverable bool
}

// skillMeta reads a SKILL.md's frontmatter: its name must match the folder.
func skillMeta(name, markdown string) (botSkill, error) {
	m := frontmatterRE.FindStringSubmatch(markdown)
	if m == nil {
		return botSkill{}, refused("SKILL.md needs YAML frontmatter with name and description.")
	}
	var fields map[string]any
	if err := yaml.Unmarshal([]byte(m[1]), &fields); err != nil {
		return botSkill{}, refused("SKILL.md needs YAML frontmatter with name and description.")
	}
	description, _ := fields["description"].(string)
	if fields["name"] != name || strings.TrimSpace(description) == "" {
		return botSkill{}, refused("SKILL.md needs a name matching its folder and a nonempty description.")
	}
	description = strings.Join(strings.Fields(description), " ")
	if r := []rune(description); len(r) > 500 {
		description = string(r[:500])
	}
	return botSkill{Name: name, Description: description, Discoverable: fields["disable-model-invocation"] != true}, nil
}

// skillsOf lists a Bot's skills by name; an incomplete one is left out.
func (r *Runtime) skillsOf(botID string) ([]botSkill, error) {
	dir, err := checkedDir(r.home.Dir, r.skillFolders(botID), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []botSkill
	for _, entry := range entries {
		if !entry.IsDir() || !validSkillName(entry.Name()) {
			continue
		}
		skillDir, err := checkedDir(dir, []string{entry.Name()}, false)
		if err != nil {
			continue
		}
		markdown, err := readSkillFile(filepath.Join(skillDir, skillFile))
		if err != nil {
			continue
		}
		if skill, err := skillMeta(entry.Name(), markdown); err == nil {
			out = append(out, skill)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func formatSkills(skills []botSkill) string {
	var lines []string
	for _, s := range skills {
		lines = append(lines, "- "+s.Name+": "+s.Description)
	}
	return strings.Join(lines, "\n")
}

// botSkillsBot is the Bot a session belongs to and whether it keeps own skills
// (a remote Agent route keeps its own).
func (r *Runtime) skillsBot(sessionID string) (string, []string, bool) {
	var botID string
	var disabled []string
	var ok bool
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		bot := st.bot(owner.BotID)
		if bot == nil || (owner.Kind != turns.PrivateChat && owner.Kind != turns.GroupMember) {
			return
		}
		botID = owner.BotID
		disabled = strs(bot["disabledSkills"])
		ok = !strings.HasPrefix(firstString(bot["model"], bot["appliedModel"]), "remote-agent/")
	})
	return botID, disabled, ok
}

// botSkillsContext is the Bot's skills as its conversation reads them
// (bot-skills.js, the godbot-bot-skills context).
func (r *Runtime) botSkillsContext(sessionID string) string {
	botID, disabled, ok := r.skillsBot(sessionID)
	if !ok || botID == "" {
		return ""
	}
	skills, err := r.skillsOf(botID)
	if err != nil {
		return ""
	}
	var shown []botSkill
	for _, s := range skills {
		if s.Discoverable && !slices.Contains(disabled, s.Name) {
			shown = append(shown, s)
		}
	}
	if len(shown) == 0 && len(disabled) == 0 {
		return ""
	}
	lines := []string{"Skills for this Bot. Call read_bot_skill with the skill name before applying it, even if you used it in an earlier turn. Only use skills the tool currently allows."}
	if list := formatSkills(shown); list != "" {
		lines = append(lines, list)
	}
	return strings.Join(lines, "\n")
}

func toolFailure(message string) error {
	return &agent.ToolError{Name: "ToolError", Code: "bot/refused", Message: message}
}

// readBotSkill is read_bot_skill.
func (r *Runtime) readBotSkill(call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Name *string `json:"name"`
		File *string `json:"file"`
	}
	_ = json.Unmarshal(call.Arguments, &args)
	botID, disabled, ok := r.skillsBot(call.SessionID)
	if botID == "" || !ok {
		return agent.ToolResult{}, toolFailure("This tool is available in Bot conversations.")
	}
	if args.Name == nil && args.File == nil {
		skills, err := r.skillsOf(botID)
		if err != nil {
			return agent.ToolResult{}, toolFailure(err.Error())
		}
		var enabled []botSkill
		for _, s := range skills {
			if !slices.Contains(disabled, s.Name) {
				enabled = append(enabled, s)
			}
		}
		list := formatSkills(enabled)
		if list == "" {
			list = "No enabled personal skills."
		}
		return agent.TextResult("Your skills directory: " + r.botSkillsDir(botID) + "\n" + list), nil
	}
	name := ""
	if args.Name != nil {
		name = *args.Name
	}
	if !validSkillName(name) {
		return agent.ToolResult{}, toolFailure("Use the skill name, with lowercase letters, digits and single hyphens.")
	}
	if slices.Contains(disabled, name) {
		return agent.ToolResult{}, toolFailure(fmt.Sprintf("The user disabled %q in Bot Details.", name))
	}
	file := skillFile
	if args.File != nil {
		file = *args.File
	}
	parts := strings.Split(file, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\:\x00") || strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return agent.ToolResult{}, toolFailure("Use a file path relative to the skill directory.")
		}
	}
	dir, err := checkedDir(r.home.Dir, append(r.skillFolders(botID), name), false)
	missing := func(err error) (agent.ToolResult, error) {
		if errors.Is(err, fs.ErrNotExist) {
			return agent.ToolResult{}, toolFailure(fmt.Sprintf("No such file in your skill %q.", name))
		}
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	if err != nil {
		return missing(err)
	}
	markdown, err := readSkillFile(filepath.Join(dir, skillFile))
	if err != nil {
		return missing(err)
	}
	if _, err := skillMeta(name, markdown); err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	if len(parts) == 1 && parts[0] == skillFile {
		return agent.TextResult(markdown), nil
	}
	leaf := parts[len(parts)-1]
	sub, err := checkedDir(dir, parts[:len(parts)-1], false)
	if err != nil {
		return missing(err)
	}
	text, err := readSkillFile(filepath.Join(sub, leaf))
	if err != nil {
		return missing(err)
	}
	return agent.TextResult(text), nil
}

// saveBotSkill is save_bot_skill: the Bot's own SKILL.md, written whole.
func (r *Runtime) saveBotSkill(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	_ = json.Unmarshal(call.Arguments, &args)
	botID, disabled, ok := r.skillsBot(call.SessionID)
	if botID == "" || !ok {
		return agent.ToolResult{}, toolFailure("This tool is available in Bot conversations.")
	}
	if r.set != nil {
		if mode, _, err := r.set.Presets().Effective(ctx, call.SessionID); err == nil && string(mode) == "read-only" {
			return agent.ToolResult{}, toolFailure("This conversation has read-only permissions.")
		}
	}
	if !validSkillName(args.Name) {
		return agent.ToolResult{}, toolFailure("Use a skill name with lowercase letters, digits and single hyphens, up to 64 characters.")
	}
	if len(args.Content) > skillMax {
		return agent.ToolResult{}, toolFailure("Bot skill files are limited to 64 KiB.")
	}
	if _, err := skillMeta(args.Name, args.Content); err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	dir, err := checkedDir(r.home.Dir, append(r.skillFolders(botID), args.Name), true)
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	path := filepath.Join(dir, skillFile)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return agent.ToolResult{}, toolFailure("SKILL.md must be an ordinary file.")
	}
	temp, err := os.CreateTemp(dir, ".skill-*.tmp")
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	defer os.Remove(temp.Name())
	if _, err := temp.WriteString(args.Content); err != nil {
		temp.Close()
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	if err := temp.Close(); err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	if slices.Contains(disabled, args.Name) {
		return agent.TextResult("Saved " + path + ". The skill is disabled in Bot Details."), nil
	}
	return agent.TextResult("Saved " + path + ". You can read it now. The catalog refreshes in your next turn."), nil
}

var skillWrites sync.Mutex

// setBotSkill is bot-skill-set: the user turns one of a Bot's skills on or off.
func (r *Runtime) setBotSkill(ctx context.Context, body map[string]any) (any, error) {
	botID := str(body["botId"])
	name := str(body["name"])
	enabled, isBool := body["enabled"].(bool)
	skillWrites.Lock()
	defer skillWrites.Unlock()
	var remote, known bool
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		known = bot != nil
		remote = known && strings.HasPrefix(firstString(bot["model"], bot["appliedModel"]), "remote-agent/")
	})
	if !known {
		return nil, refused("Unknown Bot.")
	}
	if remote {
		return nil, refused("This Bot uses a remote Agent’s skills.")
	}
	if !validSkillName(name) || !isBool {
		return nil, refused("Choose a skill and whether to enable it.")
	}
	skills, err := r.skillsOf(botID)
	if err != nil {
		return nil, refused(err.Error())
	}
	if !slices.ContainsFunc(skills, func(s botSkill) bool { return s.Name == name }) {
		return nil, refused("This skill is no longer available. Refresh the list.")
	}
	err = r.change(ctx, func(st *teamState) error {
		bot := st.bot(botID)
		disabled := strs(bot["disabledSkills"])
		if !slices.Contains(disabled, name) == enabled {
			return nil
		}
		if enabled {
			disabled = slices.DeleteFunc(disabled, func(s string) bool { return s == name })
		} else {
			disabled = append(disabled, name)
		}
		bot["disabledSkills"] = anyList(disabled)
		st.touchEntity("bots", botID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return true, nil
}

// --- the capability library ----------------------------------------------------------

var reservedCapabilities = map[string]bool{"github": true, "mail": true}

func (st *teamState) capabilityItems() object {
	lib := obj(st.fields["capabilities"])
	if lib == nil {
		lib = object{}
		st.fields["capabilities"] = lib
	}
	items := obj(lib["items"])
	if items == nil {
		items = object{}
		lib["items"] = items
	}
	return items
}

func (st *teamState) touchCapabilities() { st.touchEntity("capabilities", "items") }

func stringList(value any, label string) ([]string, error) {
	if value == nil {
		return []string{}, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, invalid(label + " must be a list of text values.")
	}
	out := []string{}
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			return nil, invalid(label + " must be a list of text values.")
		}
		out = append(out, text)
	}
	return out, nil
}

func stringMap(value any, label string) (object, error) {
	if value == nil {
		return object{}, nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return nil, invalid(label + " must contain text values.")
	}
	out := object{}
	for k, v := range m {
		text, ok := v.(string)
		if !ok {
			return nil, invalid(label + " must contain text values.")
		}
		out[k] = text
	}
	return out, nil
}

// saveCapability is capability-save (from the settings page, ui) and
// save_capability (from a Bot).
func (r *Runtime) saveCapability(ctx context.Context, body map[string]any, botID string, ui bool) (object, error) {
	name := strings.TrimSpace(str(body["name"]))
	if len(name) > 32 || !capabilityNameRE.MatchString(name) || reservedCapabilities[name] {
		return nil, refused("Use a capability name with lowercase letters, digits, and single hyphens; connector names are reserved.")
	}
	kind := str(body["kind"])
	if kind != "mcp" && kind != "skill" && kind != "pack" {
		return nil, refused("Choose an MCP server, skill, or pack.")
	}
	var item object
	err := r.change(ctx, func(st *teamState) error {
		items := st.capabilityItems()
		previous := obj(items[name])
		if previous != nil && !ui {
			if err := capabilityEditCheck(st, previous, botID, "change"); err != nil {
				return err
			}
		}
		if previous != nil && str(previous["kind"]) != kind {
			return refused("A capability cannot change its kind. Delete it and save a new one.")
		}
		now := r.now()
		item = object{"name": name, "kind": kind, "description": clip(strings.TrimSpace(str(body["description"])), 2000),
			"createdBy": nil, "createdAt": now, "updatedAt": now}
		if !ui {
			item["createdBy"] = botID
		}
		if previous != nil {
			item["createdBy"], item["createdAt"] = previous["createdBy"], previous["createdAt"]
		}
		switch kind {
		case "mcp":
			if str(body["transport"]) == "streamable-http" {
				raw := strings.TrimSpace(str(body["url"]))
				parsed, err := url.Parse(raw)
				if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
					return refused("Enter a valid HTTP or HTTPS URL.")
				}
				headers, err := stringMap(body["headers"], "Headers")
				if err != nil {
					return err
				}
				item["transport"], item["url"], item["headers"], item["approved"] = "streamable-http", raw, headers, true
			} else {
				command := strings.TrimSpace(str(body["command"]))
				if command == "" {
					return refused("Enter a command for the MCP server.")
				}
				args, err := stringList(body["args"], "Arguments")
				if err != nil {
					return err
				}
				env, err := stringMap(body["env"], "Environment variables")
				if err != nil {
					return err
				}
				changed := previous == nil || str(previous["transport"]) != "stdio" || str(previous["command"]) != command ||
					jsStringify(nonEmpty(previous["args"], []any{})) != jsStringify(anyList(args)) || jsStringify(nonEmpty(previous["env"], object{})) != jsStringify(env)
				approved := ui || (!changed && previous["approved"] == true)
				item["transport"], item["command"], item["args"], item["env"], item["approved"] = "stdio", command, anyList(args), env, approved
			}
		case "skill":
			item["content"] = strings.TrimSpace(str(body["content"]))
		default:
			names, err := stringList(body["items"], "Arguments")
			if err != nil {
				return err
			}
			var unique []string
			for _, child := range names {
				if slices.Contains(unique, child) {
					continue
				}
				entry := obj(items[child])
				if entry == nil || (str(entry["kind"]) != "mcp" && str(entry["kind"]) != "skill") {
					return refused(fmt.Sprintf("Packs can include only saved MCP servers and skills. %s is not one.", child))
				}
				unique = append(unique, child)
			}
			item["items"] = anyList(unique)
		}
		items[name] = item
		st.touchCapabilities()
		return nil
	})
	if err == nil && (kind == "mcp" || kind == "pack") {
		go r.connectors.sync(false)
	}
	return item, err
}

func nonEmpty(value, fallback any) any {
	if value == nil {
		return fallback
	}
	return value
}

func capabilityUsedByOthers(st *teamState, name, botID string) bool {
	items := st.capabilityItems()
	for _, bot := range st.all("bots") {
		if str(bot["id"]) == botID {
			continue
		}
		for _, attached := range strs(bot["capabilities"]) {
			item := obj(items[attached])
			if attached == name || (str(item["kind"]) == "pack" && slices.Contains(strs(item["items"]), name)) {
				return true
			}
		}
	}
	return false
}

func capabilityEditCheck(st *teamState, item object, botID, verb string) error {
	name := str(item["name"])
	if !st.isMain(botID) && str(item["createdBy"]) != botID {
		who := "a Main Bot"
		if item["createdBy"] != nil {
			who = "its creator or a Main Bot"
		}
		return refused(fmt.Sprintf("Only %s can %s %s.", who, verb, name))
	}
	if !st.isMain(botID) && capabilityUsedByOthers(st, name, botID) {
		return refused(fmt.Sprintf("Another Bot uses %s, so only a Main Bot can %s it.", name, verb))
	}
	return nil
}

func (r *Runtime) deleteCapability(ctx context.Context, name, botID string, ui bool) error {
	err := r.change(ctx, func(st *teamState) error {
		items := st.capabilityItems()
		item := obj(items[name])
		if item == nil {
			return refused(fmt.Sprintf("No capability named %s.", name))
		}
		if !ui {
			if err := capabilityEditCheck(st, item, botID, "delete"); err != nil {
				return err
			}
		}
		delete(items, name)
		for _, entry := range items {
			pack := obj(entry)
			if str(pack["kind"]) == "pack" {
				pack["items"] = anyList(slices.DeleteFunc(strs(pack["items"]), func(s string) bool { return s == name }))
			}
		}
		for _, bot := range st.all("bots") {
			list := strs(bot["capabilities"])
			if slices.Contains(list, name) {
				bot["capabilities"] = anyList(slices.DeleteFunc(list, func(s string) bool { return s == name }))
				st.touchEntity("bots", str(bot["id"]))
			}
		}
		st.touchCapabilities()
		return nil
	})
	if err == nil {
		go r.connectors.sync(false)
	}
	return err
}

// attachCapability puts a capability on a Bot or takes it off.
func (r *Runtime) attachCapability(ctx context.Context, botID, name string, attached bool) ([]string, error) {
	var out []string
	err := r.change(ctx, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil {
			return refused("Unknown Bot")
		}
		if obj(st.capabilityItems()[name]) == nil {
			return refused(fmt.Sprintf("No capability named %s.", name))
		}
		list := strs(bot["capabilities"])
		if attached && !slices.Contains(list, name) {
			list = append(list, name)
		}
		if !attached {
			list = slices.DeleteFunc(list, func(s string) bool { return s == name })
		}
		bot["capabilities"] = anyList(list)
		st.touchEntity("bots", botID)
		out = list
		return nil
	})
	if out == nil {
		out = []string{}
	}
	if err == nil {
		go r.connectors.sync(false)
	}
	return out, err
}

// capabilityEndpoint serves capability-save, -delete, -approve and bot-capability.
func (r *Runtime) capabilityEndpoint(ctx context.Context, endpoint string, body map[string]any) (any, error) {
	switch endpoint {
	case "capability-save":
		return r.saveCapability(ctx, body, "", true)
	case "capability-delete":
		return true, r.deleteCapability(ctx, str(body["name"]), "", true)
	case "capability-approve":
		var item object
		err := r.change(ctx, func(st *teamState) error {
			item = obj(st.capabilityItems()[str(body["name"])])
			if item == nil || str(item["kind"]) != "mcp" || str(item["transport"]) != "stdio" {
				return refused(fmt.Sprintf("No unapproved stdio MCP named %s.", str(body["name"])))
			}
			item["approved"], item["updatedAt"] = true, r.now()
			st.touchCapabilities()
			return nil
		})
		return item, err
	case "bot-capability":
		return r.attachCapability(ctx, str(body["botId"]), str(body["name"]), body["attached"] == true)
	}
	return nil, refused("Unknown capability operation.")
}

// expandCapabilities is the skills and MCP servers a Bot's attached names give,
// packs opened.
func expandCapabilities(st *teamState, names []string) []object {
	items := st.capabilityItems()
	var out []object
	seen := map[string]bool{}
	add := func(item object) {
		if item != nil && !seen[str(item["name"])] {
			seen[str(item["name"])] = true
			out = append(out, item)
		}
	}
	for _, name := range names {
		item := obj(items[name])
		switch str(item["kind"]) {
		case "pack":
			for _, child := range strs(item["items"]) {
				if entry := obj(items[child]); str(entry["kind"]) == "mcp" || str(entry["kind"]) == "skill" {
					add(entry)
				}
			}
		case "mcp", "skill":
			add(item)
		}
	}
	return out
}

// capabilitySkills are the shared skills a session's Bot has attached.
func (r *Runtime) capabilitySkills(sessionID string) []object {
	var out []object
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		bot := st.bot(owner.BotID)
		if bot == nil || (owner.Kind != turns.PrivateChat && owner.Kind != turns.GroupMember) {
			return
		}
		for _, item := range expandCapabilities(st, strs(bot["capabilities"])) {
			if str(item["kind"]) == "skill" {
				out = append(out, item)
			}
		}
	})
	return out
}

// skillCatalog is the catalog of the shared skills a conversation may load with
// the skill tool (dsh's skill catalog, runtime source).
func (r *Runtime) skillCatalog(sessionID string) string {
	skills := r.capabilitySkills(sessionID)
	if len(skills) == 0 {
		return ""
	}
	lines := []string{"<system-reminder>", "A skill is a reusable set of task-specific instructions. The following skills are available in this session:", "", "<available_skills>"}
	for _, item := range skills {
		lines = append(lines, "- `"+str(item["name"])+"`: "+str(item["description"]))
	}
	lines = append(lines, "</available_skills>", "",
		"Use only names in this replacement catalog. If the user names a listed skill, or the task clearly matches its description, call the `skill` tool with the exact name before acting.",
		"A user may also invoke a skill directly; its <skill_content> block then appears in this conversation. Follow it, and do not call the `skill` tool again for that skill.",
		"</system-reminder>")
	return strings.Join(lines, "\n")
}

// loadSkill is the skill tool over the shared skills a session's Bot has.
func (r *Runtime) loadSkill(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(call.Arguments, &args)
	for _, item := range r.capabilitySkills(call.SessionID) {
		if str(item["name"]) == args.Name {
			return agent.TextResult("<skill_content name=\"" + args.Name + "\">\n" + str(item["content"]) + "\n</skill_content>"), nil
		}
	}
	return agent.ToolResult{}, &agent.ToolError{Name: "SkillNotFoundError", Code: "skill/not-found", Message: fmt.Sprintf("No skill named %q is available in this session.", args.Name)}
}

// capabilityStatuses is each Bot's attached capabilities' state: a skill is
// ready immediately; an HTTP MCP capability waits for its tools list.
func (r *Runtime) capabilityStatuses() map[string]any {
	out := map[string]any{}
	r.read(func(st *teamState) {
		items := st.capabilityItems()
		for _, bot := range st.all("bots") {
			statuses := map[string]any{}
			for _, name := range strs(bot["capabilities"]) {
				item := obj(items[name])
				switch str(item["kind"]) {
				case "skill":
					statuses[name] = map[string]any{"state": "ready"}
				case "mcp":
					if str(item["transport"]) == "stdio" && item["approved"] != true {
						statuses[name] = map[string]any{"state": "needs-approval"}
					} else if str(item["transport"]) == "streamable-http" && r.connectors != nil {
						statuses[name] = r.connectors.capabilityStatus(str(bot["id"]), name)
					}
				case "pack":
					for _, child := range strs(item["items"]) {
						if str(obj(items[child])["kind"]) == "skill" {
							statuses[name] = map[string]any{"state": "ready"}
						}
					}
				}
			}
			out[str(bot["id"])] = statuses
		}
	})
	return out
}

// capabilityTool runs the Bot-side capability tools.
func (r *Runtime) capabilityTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	botID := r.botOfSession(call.SessionID)
	if botID == "" {
		return agent.ToolResult{}, toolFailure("Only Bots on the team can change capabilities.")
	}
	var args map[string]any
	_ = json.Unmarshal(call.Arguments, &args)
	if args == nil {
		args = map[string]any{}
	}
	switch call.Name {
	case "list_capabilities":
		var rows []string
		r.read(func(st *teamState) {
			attached := strs(st.bot(botID)["capabilities"])
			names := make([]string, 0)
			for name := range st.capabilityItems() {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				item := obj(st.capabilityItems()[name])
				mark := ""
				if slices.Contains(attached, name) {
					mark = " (attached)"
				}
				rows = append(rows, fmt.Sprintf("- %s [%s]%s: %s", name, str(item["kind"]), mark, str(item["description"])))
			}
		})
		if len(rows) == 0 {
			return agent.TextResult("The shared capability list is empty."), nil
		}
		return agent.TextResult(strings.Join(rows, "\n")), nil
	case "save_capability":
		item, err := r.saveCapability(ctx, args, botID, false)
		if err != nil {
			return agent.ToolResult{}, toolFailure(err.Error())
		}
		return agent.TextResult(fmt.Sprintf("Saved %s %s.", str(item["kind"]), str(item["name"]))), nil
	case "delete_capability":
		if err := r.deleteCapability(ctx, str(args["name"]), botID, false); err != nil {
			return agent.ToolResult{}, toolFailure(err.Error())
		}
		return agent.TextResult("Deleted " + str(args["name"]) + "."), nil
	case "attach_capability", "detach_capability":
		target := botID
		var refusal string
		r.read(func(st *teamState) {
			if name := str(args["bot"]); name != "" {
				target = ""
				for _, bot := range st.all("bots") {
					if str(bot["name"]) == name {
						target = str(bot["id"])
					}
				}
				if target == "" {
					refusal = "No Bot named " + name + "."
				} else if target != botID && !st.isMain(botID) {
					refusal = "Only a Main Bot can change another Bot’s capabilities."
				}
			}
		})
		if refusal != "" {
			return agent.ToolResult{}, toolFailure(refusal)
		}
		attach := call.Name == "attach_capability"
		if _, err := r.attachCapability(ctx, target, str(args["name"]), attach); err != nil {
			return agent.ToolResult{}, toolFailure(err.Error())
		}
		return agent.TextResult(fmt.Sprintf("%s %s.", map[bool]string{true: "Attached", false: "Detached"}[attach], str(args["name"]))), nil
	}
	return agent.ToolResult{}, toolFailure("Unknown capability tool.")
}
