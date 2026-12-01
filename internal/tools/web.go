package tools

// web_fetch (dsh-tool-web): GET one http(s) URL and return it as text. A
// $DSH_SECRET_<NAME> in the URL becomes the Bot's secret, URL-encoded; the
// result never carries a stored value back. web_search is the host's (Search).

import (
	"context"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
)

// WebFetchMaxBytes bounds a fetched body.
const WebFetchMaxBytes = 5 << 20

// WebFetchMaxText bounds the text a fetch returns.
const WebFetchMaxText = 100_000

var (
	dropElements = regexp.MustCompile(`(?is)<(script|style|noscript|template|svg|head)\b[^>]*>.*?</(script|style|noscript|template|svg|head)>`)
	blockTags    = regexp.MustCompile(`(?i)</?(p|div|br|li|ul|ol|h[1-6]|tr|table|section|article|header|footer|pre|blockquote)\b[^>]*>`)
	anyTag       = regexp.MustCompile(`(?s)<[^>]*>`)
	blankLines   = regexp.MustCompile(`\n[ \t]*\n(?:[ \t]*\n)+`)
	inlineSpace  = regexp.MustCompile(`[ \t]+`)
)

// htmlText turns a page into readable text.
func htmlText(page string) string {
	page = dropElements.ReplaceAllString(page, "")
	page = blockTags.ReplaceAllString(page, "\n")
	page = anyTag.ReplaceAllString(page, "")
	page = html.UnescapeString(page)
	page = inlineSpace.ReplaceAllString(page, " ")
	page = blankLines.ReplaceAllString(page, "\n\n")
	lines := strings.Split(page, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func (s *Set) webFetch(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := decode(mustSchema("web_fetch"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	target := s.expandURL(ctx, call.SessionID, strings.TrimSpace(args.URL))
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return agent.ToolResult{}, argsError([]string{fmt.Sprintf("url must be an http(s) URL, got %q", args.URL)})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return agent.ToolResult{}, err
	}
	req.Header.Set("Accept", "text/html,text/plain,application/json;q=0.9,*/*;q=0.5")
	req.Header.Set("User-Agent", "Godbot web_fetch")
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return agent.ToolResult{}, toolError("WebFetchError", "FETCH_FAILED", err.Error())
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, WebFetchMaxBytes+1))
	if err != nil {
		return agent.ToolResult{}, toolError("WebFetchError", "FETCH_FAILED", err.Error())
	}
	truncated := len(raw) > WebFetchMaxBytes
	if truncated {
		raw = raw[:WebFetchMaxBytes]
	}
	if resp.StatusCode >= 400 {
		return agent.ToolResult{}, toolError("WebFetchError", "HTTP_STATUS", fmt.Sprintf("HTTP %d fetching %s", resp.StatusCode, args.URL))
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !utf8.Valid(raw) && !strings.HasPrefix(mediaType, "text/") && mediaType != "application/json" {
		return agent.ToolResult{}, toolError("WebFetchError", "UNSUPPORTED_CONTENT", fmt.Sprintf("%s is %s, not text", args.URL, mediaType))
	}
	text := strings.ToValidUTF8(string(raw), "�")
	if mediaType == "text/html" || mediaType == "application/xhtml+xml" || (mediaType == "" && strings.Contains(strings.ToLower(text[:min(len(text), 512)]), "<html")) {
		text = htmlText(text)
	}
	if utf8.RuneCountInString(text) > WebFetchMaxText {
		text = string([]rune(text)[:WebFetchMaxText])
		truncated = true
	}
	if truncated {
		text += "\n[content truncated]"
	}
	return agent.ToolResult{Content: textBlocks(text), Meta: mustJSON(map[string]any{"url": args.URL, "status": resp.StatusCode, "contentType": mediaType})}, nil
}
