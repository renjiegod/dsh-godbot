package host

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

const agentSessionTitleLimit = 80

// The DSH title service strips terminal and directional controls before it
// folds whitespace and applies the base profile's UTF-8 byte limit.
var agentTitleControls = []*regexp.Regexp{
	regexp.MustCompile(`(?s)(?:\x{001B}\]|\x{009D}).*?(?:\x{0007}|\x{001B}\\|$)`),
	regexp.MustCompile(`(?:\x{001B}\[|\x{009B})[0-?]*[ -/]*[@-~]`),
	regexp.MustCompile(`\x{001B}[@-_]`),
	regexp.MustCompile(`[\x{0000}-\x{0008}\x{000B}\x{000C}\x{000E}-\x{001F}\x{007F}-\x{009F}\x{200B}\x{200E}\x{200F}\x{202A}-\x{202E}\x{2060}-\x{2064}\x{2066}-\x{206F}\x{FEFF}]`),
}

func agentTitleInput(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case map[string]any:
		return "[object Object]"
	case []any:
		parts := make([]string, len(value))
		for i, part := range value {
			parts[i] = agentTitleInput(part)
		}
		return strings.Join(parts, ",")
	default:
		return jsStringify(value)
	}
}

func cleanAgentSessionTitle(title string) string {
	// agents.js clips the trimmed request to 80 UTF-16 units. The DSH title
	// service then normalizes it and clips it again, this time in UTF-8 bytes.
	title = headOfText(title, agentSessionTitleLimit)
	for _, controls := range agentTitleControls {
		title = controls.ReplaceAllString(title, "")
	}
	title = team.FlattenNoticeText(title)
	if len(title) > agentSessionTitleLimit {
		limit := agentSessionTitleLimit
		for !utf8.RuneStart(title[limit]) {
			limit--
		}
		title = strings.TrimRight(title[:limit], " ")
	}
	return title
}

func (r *Runtime) renameAgentSession(ctx context.Context, agentID, id string, title any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent := r.st.entity("agents", agentID)
	if agent == nil {
		return refused("Unknown DSH Agent")
	}
	if id == "" || !slices.Contains(strs(agent["sessions"]), id) || r.st.idx.owners[id].Kind != turns.NotTeam {
		return refused("Session does not belong to the DSH Agent")
	}
	text := strings.TrimFunc(agentTitleInput(title), func(c rune) bool {
		return c == '\uFEFF' || (c != '\u0085' && unicode.IsSpace(c))
	})
	if text == "" {
		return refused("A session needs a title")
	}
	text = cleanAgentSessionTitle(text)
	if text == "" {
		return refused("session title must contain visible characters")
	}
	if err := r.db.RenameRoot(ctx, id, text); err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return refused("Unknown DSH Agent session")
		}
		return err
	}
	r.conversations.Add(1)
	r.liveChanged()
	return nil
}
