// Learning cards adapted from Godbot 0.2.71 core/learning.js (answer, applySkill,
// applyAgents). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/memory"
)

// Learning proposals (learning.js) wait in <home>/learning/state.json as cards in
// a Bot's chat: a team skill to create or update, or an edit of a project's
// AGENTS.md. The user's answer settles a card: approving a skill saves it in the
// capability library and attaches it to the Bot; approving an AGENTS.md edit
// writes the file when it is still as the proposal read it; declining remembers
// the idea so it does not come back. The read path draws the cards from the same
// file. The background review that writes proposals is a later step.

const learningDeclinedMax = 20

type learningStore struct {
	r  *Runtime
	mu sync.Mutex
}

func (l *learningStore) path() string { return filepath.Join(l.r.home.Dir, "learning", "state.json") }

func (l *learningStore) load() (map[string]any, error) {
	data, err := os.ReadFile(l.path())
	state := map[string]any{}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			l.r.warn("godbot: unreadable learning state %s: %s", l.path(), err)
			state = map[string]any{}
		}
	}
	for _, key := range []string{"pending", "cursors", "proposals", "settled", "learned", "agentsPending"} {
		if obj(state[key]) == nil {
			state[key] = map[string]any{}
		}
	}
	if _, ok := state["declined"].([]any); !ok {
		state["declined"] = []any{}
	}
	return state, nil
}

func (l *learningStore) save(state map[string]any) error {
	data, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		return err
	}
	return memory.WriteFile(l.path(), string(data))
}

func hashOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:16]
}

// answer is learning-answer: the user's answer to a card.
func (l *learningStore) answer(ctx context.Context, id string, approve bool) (any, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state, err := l.load()
	if err != nil {
		return nil, err
	}
	proposals := obj(state["proposals"])
	proposal := obj(proposals[id])
	if proposal == nil {
		return nil, refusal{"bot/stale", "This proposal is no longer open"}
	}
	settle := func(outcome string) {
		delete(proposals, id)
		kept := map[string]any{}
		for k, v := range proposal {
			if k != "saved" {
				kept[k] = v
			}
		}
		kept["sessionId"] = teamView{l.r}.ChatOf(str(proposal["botId"]))
		kept["outcome"], kept["settledAt"] = outcome, l.r.now()
		obj(state["settled"])[id] = kept
	}
	if !approve {
		settle("declined")
		decline := map[string]any{"name": proposal["name"], "description": proposal["description"], "at": l.r.now()}
		if str(proposal["kind"]) == "agents" {
			var edits []any
			for _, edit := range objects(proposal["edits"]) {
				edits = append(edits, map[string]any{"op": edit["op"], "text": edit["text"], "old": edit["old"]})
			}
			decline = map[string]any{"kind": "agents", "folder": proposal["folder"], "edits": edits, "at": l.r.now()}
		}
		declined := append(listOf(state["declined"]), decline)
		if len(declined) > learningDeclinedMax {
			declined = declined[len(declined)-learningDeclinedMax:]
		}
		state["declined"] = declined
		return map[string]any{"applied": false}, l.save(state)
	}
	// A failed approval keeps the card, so the user can still decline it.
	if str(proposal["kind"]) == "agents" {
		err = l.applyAgents(proposal)
	} else {
		err = l.applySkill(ctx, state, proposal)
	}
	if err != nil {
		_ = l.save(state)
		return nil, refused(err.Error())
	}
	settle("approved")
	return map[string]any{"applied": true}, l.save(state)
}

func (l *learningStore) applySkill(ctx context.Context, state, proposal map[string]any) error {
	botID := str(proposal["botId"])
	var bot object
	l.r.read(func(st *teamState) { bot = cloneObject(st.bot(botID)) })
	if bot == nil {
		return refused("The Bot that learned this skill is gone")
	}
	if ref := firstString(bot["model"], bot["appliedModel"]); isLocalRef(ref) || strings.HasPrefix(ref, "remote-agent/") {
		return refusedf("%s runs on an agent that does not read team skills. Decline this proposal, or move the Bot back to one of Godbot's models first.", str(bot["name"]))
	}
	name := str(proposal["name"])
	var current object
	l.r.read(func(st *teamState) { current = cloneObject(obj(st.capabilityItems()[name])) })
	learn := func() {
		learned := obj(state["learned"])
		names := strs(learned[botID])
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
		learned[botID] = anyList(names)
	}
	save := func() error {
		_, err := l.r.saveCapability(ctx, map[string]any{"name": name, "kind": "skill", "description": proposal["description"], "content": proposal["content"]}, botID, false)
		return err
	}
	switch str(proposal["action"]) {
	case "create":
		if proposal["saved"] == true {
			if current == nil || str(current["description"]) != str(proposal["description"]) || str(current["content"]) != str(proposal["content"]) {
				return fmt.Errorf("%s changed since this was proposed", name)
			}
		} else {
			if current != nil {
				return refusedf("A skill named %s exists now", name)
			}
			if err := save(); err != nil {
				return err
			}
			proposal["saved"] = true
		}
		learn()
	case "update":
		if current == nil || hashOf(str(current["description"])+"\n"+str(current["content"])) != str(proposal["base"]) {
			return fmt.Errorf("%s changed since this was proposed", name)
		}
		if err := save(); err != nil {
			return err
		}
		learn()
	}
	if !slices.Contains(strs(bot["capabilities"]), name) {
		if _, err := l.r.attachCapability(ctx, botID, name, true); err != nil {
			return err
		}
	}
	return nil
}

func (l *learningStore) applyAgents(proposal map[string]any) error {
	path := str(proposal["path"])
	folder, err := filepath.EvalSymlinks(str(proposal["folder"]))
	if err != nil || filepath.Join(folder, "AGENTS.md") != path {
		return refused("AGENTS.md changed since this was proposed")
	}
	check := func() error {
		data, err := os.ReadFile(path)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if exists != (proposal["exists"] == true) || hashOf(string(data)) != str(proposal["base"]) {
			return refused("AGENTS.md changed since this was proposed")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".AGENTS.md.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.WriteString(str(proposal["content"])); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

// forget takes a deleted capability out of the Bots' learned skills.
func (l *learningStore) forget(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state, err := l.load()
	if err != nil {
		return
	}
	changed := false
	for botID, names := range obj(state["learned"]) {
		list := strs(names)
		if slices.Contains(list, name) {
			obj(state["learned"])[botID] = anyList(slices.DeleteFunc(list, func(s string) bool { return s == name }))
			changed = true
		}
	}
	if changed {
		_ = l.save(state)
	}
}

// --- the godbot-learning context ----------------------------------------------------------

const learningSettledTold = 5
const skillHome = "the team's shared capabilities (Settings → Capabilities) and attached to you. A saved skill is not a file: there is no SKILL.md or folder on disk to point to"

func editLine(edit map[string]any) string {
	why := ""
	if text := str(edit["why"]); text != "" {
		why = " (why: " + text + ")"
	}
	quote := func(value any) string { return string(mustJSON(str(value))) }
	switch str(edit["op"]) {
	case "add":
		where := "at the end"
		if after := str(edit["after"]); after != "" {
			where = "after the line " + quote(after)
		}
		return "add " + quote(edit["text"]) + " " + where + why
	case "remove":
		return "remove " + quote(edit["old"]) + why
	}
	return "replace " + quote(edit["old"]) + " with " + quote(edit["text"]) + why
}

func toldLines(entry map[string]any, outcome, outside string) []string {
	if str(entry["kind"]) == "agents" {
		file := firstString(entry["path"], filepath.Join(str(entry["folder"]), "AGENTS.md"))
		switch outcome {
		case "approved":
			return []string{"- A change to " + file + ": approved, and the file was updated."}
		case "declined":
			return []string{"- A change to " + file + ": declined; the file is unchanged."}
		}
		lines := []string{"- A change to " + file + ", waiting for the user's answer. If approved, the file is rewritten in place with these edits:"}
		for _, edit := range objects(entry["edits"]) {
			lines = append(lines, "  - "+editLine(edit))
		}
		return lines
	}
	what := fmt.Sprintf("A new skill %q", str(entry["name"]))
	if str(entry["action"]) == "update" {
		what = fmt.Sprintf("An update to your learned skill %q", str(entry["name"]))
	}
	switch outcome {
	case "approved":
		return []string{"- " + what + ": approved. It is saved in " + skillHome + "."}
	case "declined":
		return []string{"- " + what + ": declined. Nothing was saved, and the review does not propose it again unless later work shows something new."}
	}
	lines := []string{"- " + what + ", waiting for the user's answer.", "  When to use it: " + str(entry["description"])}
	if why := str(entry["why"]); why != "" {
		lines = append(lines, "  Why it was proposed: "+why)
	}
	if outside == "" {
		lines = append(lines, "  If approved, it is saved in "+skillHome+".")
	} else {
		lines = append(lines, "  You run on "+outside+", which does not read team skills, so approving it would change nothing for you. The card says so and lets the user only decline it.")
	}
	lines = append(lines, "  Its text:")
	for _, line := range strings.Split(str(entry["content"]), "\n") {
		lines = append(lines, "    "+line)
	}
	return lines
}

// context is the godbot-learning context of a Bot's current chat: the cards it
// shows, waiting ones in full, answered ones by how they ended.
func (l *learningStore) context(sessionID string) string {
	view := teamView{l.r}
	owner := view.Owner(sessionID)
	if owner.BotID == "" || view.ChatOf(owner.BotID) != sessionID {
		return ""
	}
	l.mu.Lock()
	state, err := l.load()
	l.mu.Unlock()
	if err != nil {
		return ""
	}
	outside := ""
	l.r.read(func(st *teamState) {
		ref := firstString(st.bot(owner.BotID)["model"], st.bot(owner.BotID)["appliedModel"])
		switch {
		case strings.HasPrefix(ref, "remote-agent/"):
			outside = "a remote agent"
		case isLocalRef(ref):
			outside = "a local agent"
		}
	})
	byTime := func(rows []map[string]any, key string) []map[string]any {
		slices.SortStableFunc(rows, func(a, b map[string]any) int {
			x, _ := integer(a[key])
			y, _ := integer(b[key])
			return int(x - y)
		})
		return rows
	}
	var waiting, settled []map[string]any
	for _, value := range obj(state["proposals"]) {
		if entry := obj(value); str(entry["botId"]) == owner.BotID {
			waiting = append(waiting, entry)
		}
	}
	for _, value := range obj(state["settled"]) {
		if entry := obj(value); str(entry["botId"]) == owner.BotID && str(entry["sessionId"]) == sessionID {
			settled = append(settled, entry)
		}
	}
	if len(waiting) == 0 && len(settled) == 0 {
		return ""
	}
	waiting, settled = byTime(waiting, "at"), byTime(settled, "settledAt")
	if len(settled) > learningSettledTold {
		settled = settled[len(settled)-learningSettledTold:]
	}
	lines := []string{"## Learning cards in this chat",
		"A background review of your recent work, run apart from this conversation, proposed the changes below. The user sees each one as a card in this chat and approves or declines it there; you cannot answer a card yourself, and nothing changes until the user approves."}
	for _, entry := range waiting {
		lines = append(lines, toldLines(entry, "", outside)...)
	}
	for _, entry := range settled {
		lines = append(lines, toldLines(entry, str(entry["outcome"]), outside)...)
	}
	return "<system-reminder>\n" + sessionReminder + "\n\n" + strings.Join(lines, "\n") + "\n</system-reminder>"
}
