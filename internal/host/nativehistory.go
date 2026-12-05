// Native history adapted from Godbot 0.2.71 src/host/team-runtime/execution-history.js
// (nativeTurns) and claude-execution-history.js / codex-execution-history.js. See
// THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/team"
)

var _ team.NativeHistory = (*Runtime)(nil)

// nativeCacheFor is how long a read of a CLI's own record stands (the JS host's
// 10 s nativeCache).
const nativeCacheFor = 10 * time.Second

type nativeCache struct {
	mu      sync.Mutex
	entries map[string]nativeEntry
}

type nativeEntry struct {
	until time.Time
	turns []team.NativeTurn
}

// NativeTurns reads the turns a conversation's CLI recorded itself: Claude Code's
// transcript file, Codex's thread/read. Reading never resumes the conversation.
func (r *Runtime) NativeTurns(ctx context.Context, sessionID string) []team.NativeTurn {
	var route, nativeID, cwd string
	r.read(func(st *teamState) {
		record := obj(obj(obj(st.fields["localAgents"])["sessions"])[sessionID])
		route, nativeID, cwd = str(record["route"]), firstString(record["cliSessionId"], record["nativeId"]), str(record["cwd"])
	})
	if nativeID == "" || cwd == "" || (route != "local-claude-code" && route != "local-codex-cli") {
		return nil
	}
	key := sessionID + "\x00" + route + "\x00" + nativeID + "\x00" + cwd
	c := &r.natives
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && time.Now().Before(entry.until) {
		c.mu.Unlock()
		return entry.turns
	}
	c.mu.Unlock()
	def, ok := cli.Lookup(route, nil)
	if !ok {
		return nil
	}
	engine, err := cli.NewEngine(def, r.local.launch())
	if err != nil {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	history, err := engine.ReadHistory(readCtx, nativeID, cwd)
	_ = engine.Close(context.Background())
	if err != nil {
		history = nil
	}
	turns := make([]team.NativeTurn, 0, len(history))
	for _, turn := range history {
		native := team.NativeTurn{}
		if at, err := time.Parse(time.RFC3339Nano, turn.StartedAt); err == nil {
			native.StartedAt = at
		}
		for _, event := range turn.Events {
			native.Events = append(native.Events, nativeRow(event))
		}
		turns = append(turns, native)
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]nativeEntry{}
	}
	c.entries[key] = nativeEntry{until: time.Now().Add(nativeCacheFor), turns: turns}
	c.mu.Unlock()
	return turns
}

// nativeRow is one recorded step as an execution row.
func nativeRow(event cli.HistoryEvent) map[string]any {
	row := map[string]any{"type": event.Type}
	if event.Text != "" {
		row["text"] = event.Text
	}
	tool := event.Tool
	if event.Type != "tool" || tool == nil {
		return row
	}
	row["id"] = tool.ID
	row["name"] = cli.ToolName(cli.ToolEvent{Name: tool.Name})
	if tool.Status != "" {
		row["status"] = tool.Status
	}
	for field, raw := range map[string]json.RawMessage{"input": tool.Input, "output": tool.Output, "locations": tool.Locations} {
		if value := rawValue(raw); value != nil {
			row[field] = value
		}
	}
	if tool.ExitCode != nil {
		row["exitCode"] = *tool.ExitCode
	}
	if tool.Kind != "" {
		row["activityKind"] = tool.Kind
	}
	if agent := nativeAgent(tool.Agent); agent != nil {
		row["agent"] = agent
		if tool.Target != "" {
			row["target"] = tool.Target
		}
	}
	if tool.Cwd != "" {
		row["cwd"] = tool.Cwd
	}
	return row
}

var _ team.RunningTurns = (*Runtime)(nil)

// TurnRunning reports the turn a session runs now, for a work process read while
// it runs.
func (r *Runtime) TurnRunning(sessionID string, turn int64) bool {
	if r.engine == nil {
		return false
	}
	view, running := r.engine.Turn(sessionID)
	return running && view.Turn == turn && turn != 0
}
