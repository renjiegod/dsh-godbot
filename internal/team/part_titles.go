package team

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	titleLink = regexp.MustCompile(`(?i)\bhttps?://[\w.\-~:/?#\[\]@!$&'()*+,;=%]+`)
	longNote  = regexp.MustCompile(`^\[A long message: \d+ characters\.[^\]\n]*\]\n`)
	lineMarks = regexp.MustCompile(`^\s*(?:(?:#{1,6}|[>*•·-])\s+)+`)
	leadTitle = regexp.MustCompile(`^[【\[]([^【】\[\]]{2,})[】\]]`)
	taskTitle = regexp.MustCompile(`(?i)^(?:任务|Task)\s*(?:[:：]\s*(.+)|「([^」]+)」|“([^”]+)”|"([^"]+)")$`)
)

func partTitle(text string) string {
	text = titleLink.ReplaceAllStringFunc(text, func(match string) string {
		address := strings.TrimRight(match, ".,;:!?'\")]")
		u, err := url.Parse(address)
		if err != nil || u.Host == "" {
			return match
		}
		var parts []string
		for part := range strings.SplitSeq(u.EscapedPath(), "/") {
			if part != "" && part != "-" {
				parts = append(parts, part)
			}
		}
		title := strings.TrimPrefix(u.Hostname(), "www.")
		if n := len(parts); n != 0 {
			title = strings.Join(parts[max(0, n-2):], "/")
			if plain, err := url.PathUnescape(title); err == nil {
				title = plain
			}
		}
		return title + match[len(address):]
	})
	line := strings.Join(strings.Fields(text), " ")
	chars := []rune(line)
	if len(chars) > 80 {
		return strings.TrimRightFunc(string(chars[:79]), unicode.IsSpace) + "…"
	}
	return line
}

func requestTitle(text, explicit string) string {
	if title := partTitle(explicit); title != "" {
		return title
	}
	if _, prompt, ok := strings.Cut(text, "\n"); ok {
		text = prompt
	}
	text = longNote.ReplaceAllString(text, "")
	markdown := strings.NewReplacer("**", "", "__", "", "`", "")
	var line string
	for row := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(lineMarks.ReplaceAllString(markdown.Replace(row), ""))
		if line != "" {
			break
		}
	}
	if lead := leadTitle.FindStringSubmatch(line); lead != nil {
		title := strings.TrimSpace(lead[1])
		if utf8.RuneCountInString(title) >= 10 || strings.TrimSpace(line[len(lead[0]):]) == "" {
			return partTitle(title)
		}
	}
	chars := []rune(line)
	depth := 0
	for i, r := range chars {
		switch {
		case strings.ContainsRune("「『“‘（([【《〈", r):
			depth++
		case strings.ContainsRune("」』”’）)]】》〉", r) && depth > 0:
			depth--
		}
		if depth > 0 {
			continue
		}
		spaced := i+1 == len(chars) || unicode.IsSpace(chars[i+1])
		sentence := strings.ContainsRune("。！？", r) || spaced && strings.ContainsRune(".!?", r)
		label := strings.ContainsRune("：｜", r) || spaced && strings.ContainsRune(":|", r)
		if sentence || label {
			phrase := strings.TrimSpace(string(chars[:i]))
			length := utf8.RuneCountInString(phrase)
			if sentence && length >= 4 || label && length >= 10 {
				return namedTask(phrase)
			}
		}
	}
	return namedTask(strings.TrimRightFunc(line, func(r rune) bool {
		return strings.ContainsRune("，,、：:；;。．.!！?？", r) || unicode.IsSpace(r)
	}))
}

func namedTask(line string) string {
	if match := taskTitle.FindStringSubmatch(line); match != nil {
		for _, name := range match[1:] {
			if name != "" {
				line = name
				break
			}
		}
	}
	return partTitle(line)
}
