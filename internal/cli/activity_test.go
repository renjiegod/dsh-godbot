package cli

import (
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
)

// A CLI's own call leaves an activity line, with its id, where it ran
// (tool-activity.js toolActivity, toolReference).
func TestActivityLine(t *testing.T) {
	line, ok := ActivityLine(ToolEvent{ID: "followup-shell", Name: "commandExecution", Status: "running", Target: "cat"})
	if !ok || line != "▸ Shell · cat · 调用\ttool=\"followup-shell\"" {
		t.Fatalf("line %q", line)
	}
	if line, _ := ActivityLine(ToolEvent{ID: "e1", Name: "fileChange", Status: "completed"}); line != "▸ Edit · 完成\ttool=\"e1\"" {
		t.Fatalf("line %q", line)
	}
	if _, ok := ActivityLine(ToolEvent{ID: "x", Name: "commandExecution", Status: "updated"}); ok {
		t.Fatal("an output update is no status")
	}
}

// Each message of the CLI is a text block of its own, and a call between two of
// them stands in the reasoning between them (adapter.js drain).
func TestTurnStreamSplitsMessagesAroundCalls(t *testing.T) {
	x := &Executor{cfg: ExecutorConfig{}}
	lt := newLiveTurn("s1", "t1", 1)
	s := &turnStream{x: x, lt: lt}
	s.open, s.text, s.thought = true, -1, -1
	for _, e := range []Event{
		{Type: EventText, Text: "The release verification ", TextKey: "a"},
		{Type: EventText, Text: "is still running.", TextKey: "a"},
		{Type: EventTool, Tool: &ToolEvent{ID: "shell", Name: "commandExecution", Status: "running", Target: "cat"}},
		{Type: EventTool, Tool: &ToolEvent{ID: "shell", Status: "updated", OutputDelta: "Web verified"}},
		{Type: EventTool, Tool: &ToolEvent{ID: "shell", Name: "commandExecution", Status: "completed", Target: "cat"}},
		{Type: EventText, Text: "The Web checks passed.", TextKey: "b"},
	} {
		s.read(item{event: e})
	}
	blocks := map[int]*strings.Builder{}
	kinds := map[int]llm.BlockType{}
	var order []int
	for _, c := range s.out {
		switch c.Type {
		case llm.ChunkBlockStart:
			blocks[c.Index], kinds[c.Index] = &strings.Builder{}, c.BlockType
			order = append(order, c.Index)
		case llm.ChunkTextDelta, llm.ChunkReasoningDelta:
			blocks[c.Index].WriteString(c.Text)
		}
	}
	var got []string
	for _, index := range order {
		got = append(got, string(kinds[index])+":"+blocks[index].String())
	}
	want := []string{
		"text:The release verification is still running.",
		"reasoning:▸ Shell · cat · 调用\ttool=\"shell\"\n▸ Shell · cat · 完成\ttool=\"shell\"\n",
		"text:The Web checks passed.",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("blocks %q", got)
	}
}
