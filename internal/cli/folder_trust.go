// Claude Code's folder trust prompt, adapted from Godbot 0.2.71
// src/host/claude-folder-trust.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"regexp"
	"strings"
)

const (
	trustHeading  = "Accessing workspace:"
	trustQuestion = "Quick safety check: Is this a project you created or one you trust? (Like your own code, a well-known open source project, or work from your team). If not, take a moment to review what's in this folder first."
	trustNotice   = "Claude Code'll be able to read, edit, and execute files here."
	trustFooter   = "Enter to confirm · Esc to cancel"
)

var spaces = regexp.MustCompile(`\s+`)

// FolderTrustAction reads Claude Code's ordinary startup dialog from the live
// screen: "select" when "No, exit" is chosen, "confirm" once "Yes, I trust this
// folder" is, "stop" when the screen is something else or names another folder,
// and "" while it is still being drawn. cwd is the folder the host launched in,
// never text a client supplied.
func FolderTrustAction(lines []string, cwd string) string {
	if len(lines) == 0 || (lines[0] != trustHeading && strings.HasPrefix(trustHeading, lines[0])) {
		return ""
	}
	if lines[0] != trustHeading {
		return "stop"
	}
	if lines[len(lines)-1] != trustFooter {
		return ""
	}
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "Quick safety check:") {
			start = i
			break
		}
	}
	if start < 2 || !matchesFolder(lines[1:start], cwd) {
		return "stop"
	}
	body := spaces.ReplaceAllString(strings.Join(lines[start:len(lines)-1], " "), " ")
	description := trustQuestion + " " + trustNotice + " Security guide "
	switch body {
	case description + "❯ No, exit Yes, I trust this folder":
		return "select"
	case description + "No, exit ❯ Yes, I trust this folder":
		return "confirm"
	}
	return "stop"
}

// matchesFolder compares the lines the folder was drawn on with the launch path
// itself: Ink may wrap a long path anywhere, or at a space between words.
func matchesFolder(lines []string, cwd string) bool {
	offset := 0
	for _, line := range lines {
		if offset > 0 && offset < len(cwd) && cwd[offset] == ' ' && !strings.HasPrefix(cwd[offset:], line) {
			offset++
		}
		if !strings.HasPrefix(cwd[offset:], line) {
			return false
		}
		offset += len(line)
	}
	return offset == len(cwd)
}
