package host

import (
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
)

func TestBundledOfficeSkillsUseNativeCommands(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	bot, err := r.createBot(ctx, botOptions{name: "Office fixture"})
	if err != nil {
		t.Fatal(err)
	}
	id := (teamView{r}).ChatOf(str(bot["id"]))
	catalog := r.skillCatalog(id)
	if !strings.Contains(catalog, "`office`") || !strings.Contains(catalog, "`office-tools`") {
		t.Fatalf("bundled Office skill names are absent: %s", catalog)
	}
	call := agent.ToolCall{SessionID: id, Arguments: mustJSON(object{"name": "office-tools"})}
	body, err := r.loadSkill(ctx, call)
	text := string(mustJSON(body))
	if err != nil || !strings.Contains(text, "godbot office docx read") || !strings.Contains(text, "godbot office sheet") ||
		strings.Contains(text, "office/cli.js") {
		t.Fatalf("unexpected bundled Office skill: %s %v", text, err)
	}
	call.SessionID = "unrelated"
	if _, err := r.loadSkill(ctx, call); err == nil {
		t.Fatal("an unrelated session received a Bot's skill")
	}
	modelInstructions := object{"name": "office-tools", "content": "Use our attached workbook process."}
	merged := appendOfficeSkills([]object{modelInstructions})
	if len(merged) != 2 || merged[0]["content"] != modelInstructions["content"] {
		t.Fatalf("a bundled default replaced the explicitly attached skill: %+v", merged)
	}
}
