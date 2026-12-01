package turns

// Bot-to-Bot conversation routing (core/conversation-routing.js, threads.js): which
// of a recipient's conversations a message belongs to. The strongest evidence
// wins: the conversation the sender named, the handoff the sender's part answers
// or opened, the one conversation the text names by session ID, an unanswered
// request from the same conversation, then shared task words; otherwise the
// recipient's unused chat, else a new background conversation.

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/session"
)

// Conversation is one of a Bot's own conversations (threads.js ownConversations):
// ID is its first part, SessionID its head, the part it goes on in.
type Conversation struct {
	ID         string
	SessionID  string
	Parts      []string
	EndedAt    int64
	Current    bool
	Background bool
}

// Conversations is what Bot-to-Bot routing asks of a team (optional on Team).
// Methods are called with the engine's lock held and must not call the engine.
type Conversations interface {
	// Conversations lists a Bot's own conversations: the open ones first (the
	// current, then the background ones newest first), then the archived ones,
	// latest ended first.
	Conversations(botID string) []Conversation
	// ConversationHead is the part a conversation goes on in, for any of its parts;
	// "" for a part that is none of the Bot's own.
	ConversationHead(botID, part string) string
	// OpenConversation reopens the archived conversation a part belongs to beside
	// the current one and returns its head; "" when the part is no conversation of
	// the Bot.
	OpenConversation(ctx context.Context, botID, part string) (string, error)
	// NewBackgroundConversation opens a new conversation beside the current one.
	NewBackgroundConversation(ctx context.Context, botID, title string) (string, error)
	// PartTalked reports whether a part has any talk yet.
	PartTalked(ctx context.Context, sessionID string) bool
}

func (e *Engine) conversations(botID string) []Conversation {
	if c, ok := e.cfg.Team.(Conversations); ok {
		return c.Conversations(botID)
	}
	chat := e.chatOf(botID)
	if chat == "" {
		return nil
	}
	return []Conversation{{ID: chat, SessionID: chat, Parts: []string{chat}, Current: true}}
}

func (e *Engine) conversationHead(botID, part string) string {
	if part == "" {
		return ""
	}
	if c, ok := e.cfg.Team.(Conversations); ok {
		return c.ConversationHead(botID, part)
	}
	if part == e.chatOf(botID) {
		return part
	}
	return ""
}

func (e *Engine) openConversation(ctx context.Context, botID, part string) (string, error) {
	if c, ok := e.cfg.Team.(Conversations); ok {
		return c.OpenConversation(ctx, botID, part)
	}
	return e.conversationHead(botID, part), nil
}

func (e *Engine) newConversation(ctx context.Context, botID, title string) (string, error) {
	if c, ok := e.cfg.Team.(Conversations); ok {
		return c.NewBackgroundConversation(ctx, botID, title)
	}
	return e.cfg.Team.NewConversation(ctx, botID, title)
}

func (e *Engine) partTalked(ctx context.Context, sessionID string) bool {
	if c, ok := e.cfg.Team.(Conversations); ok {
		return c.PartTalked(ctx, sessionID)
	}
	return true
}

// --- topics ----------------------------------------------------------------------

const (
	conversationsMax = 12
	promptsMax       = 4
	topicChars       = 3000
	matchMargin      = 0.08
)

var commonWords = map[string]bool{}

func init() {
	for _, word := range strings.Fields("about after again also and are ask been before bot but can could current did does done for from get give had has " +
		"have help here how into just let make more need new now only our out please reply report send should some take " +
		"than that the their them then there these they this those through time too use want was were what when where " +
		"which who will with work would you your 更新 这个 那个 可以 需要 麻烦 帮忙 请问 一下 现在 继续 处理 回复") {
		commonWords[word] = true
	}
}

var notTasks = map[string]bool{"AES": true, "CRC": true, "ECMA": true, "GLM": true, "GPT": true, "IEEE": true, "ISO": true,
	"MPEG": true, "PEP": true, "RFC": true, "RSA": true, "SHA": true, "UTF": true}

var taskKeyShape = regexp.MustCompile(`([A-Z]{2,10})-\d{1,10}`)

type topicOf struct {
	terms  map[string]bool
	phrase string
	issues map[string]bool
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '\''
}

func isHan(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// words segments text roughly the way Intl.Segmenter's word granularity does:
// runs of letters and digits, and Han runs as overlapping pairs.
func words(text string) []string {
	var out []string
	runes := []rune(text)
	for i := 0; i < len(runes); {
		r := runes[i]
		switch {
		case isHan(r):
			j := i
			for j < len(runes) && isHan(runes[j]) {
				j++
			}
			run := runes[i:j]
			if len(run) == 1 {
				out = append(out, string(run))
			}
			for k := 0; k+1 < len(run); k++ {
				out = append(out, string(run[k:k+2]))
			}
			i = j
		case isWordRune(r):
			j := i
			for j < len(runes) && isWordRune(runes[j]) && !isHan(runes[j]) {
				j++
			}
			out = append(out, strings.Trim(string(runes[i:j]), "'"))
			i = j
		default:
			i++
		}
	}
	return out
}

func taskKeys(read string) map[string]bool {
	issues := map[string]bool{}
	for _, at := range taskKeyShape.FindAllStringSubmatchIndex(read, -1) {
		start, end := at[0], at[1]
		project := read[at[2]:at[3]]
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(read[:start])
			if prev == '_' || prev == '-' || unicode.IsLetter(prev) || unicode.IsDigit(prev) {
				continue
			}
		}
		if end < len(read) {
			next, size := utf8.DecodeRuneInString(read[end:])
			if next == '_' || unicode.IsLetter(next) || unicode.IsDigit(next) {
				continue
			}
			if next == '.' || next == '-' {
				if after, _ := utf8.DecodeRuneInString(read[end+size:]); unicode.IsDigit(after) {
					continue
				}
			}
		}
		if !notTasks[project] {
			issues[read[start:end]] = true
		}
	}
	return issues
}

func topic(text string) topicOf {
	read := headOf(text, topicChars)
	normalized := strings.ToLower(read)
	t := topicOf{terms: map[string]bool{}, issues: taskKeys(read)}
	var terms []string
	for _, word := range words(normalized) {
		hasLetter := strings.IndexFunc(word, unicode.IsLetter) >= 0
		nonASCII := strings.IndexFunc(word, func(r rune) bool { return r > unicode.MaxASCII }) >= 0
		if word == "" || !hasLetter || commonWords[word] || (!nonASCII && len(word) <= 2) {
			continue
		}
		terms = append(terms, word)
		t.terms[word] = true
	}
	t.phrase = strings.Join(terms, " ")
	return t
}

func similarity(query, prior topicOf) float64 {
	sameIssue := false
	for issue := range query.issues {
		if prior.issues[issue] {
			sameIssue = true
		}
	}
	if len(query.issues) > 0 && len(prior.issues) > 0 && !sameIssue {
		return 0
	}
	matches := 0
	for term := range query.terms {
		if prior.terms[term] {
			matches++
		}
	}
	if matches >= 2 && query.phrase == prior.phrase {
		return 1
	}
	if sameIssue {
		return 0.95
	}
	coverage := 2 * float64(matches) / float64(len(query.terms)+len(prior.terms))
	if matches >= 3 && coverage >= 0.6 {
		return coverage
	}
	return 0
}

// RelatedBotMessages reports two messages about the same task.
func RelatedBotMessages(message, previous string) bool {
	return similarity(topic(message), topic(previous)) > 0
}

var sessionIDShape = regexp.MustCompile(`(?i)session-[\da-f]{8}-[\da-f]{4}-[\da-f]{4}-[\da-f]{4}-[\da-f]{12}`)

// mentionedConversation is the one conversation of a Bot a text names by session ID.
func (e *Engine) mentionedConversation(botID, text string) string {
	heads := map[string]bool{}
	for _, at := range sessionIDShape.FindAllStringIndex(text, -1) {
		if at[0] > 0 {
			if prev, _ := utf8.DecodeLastRuneInString(text[:at[0]]); prev == '-' || prev == '_' || unicode.IsLetter(prev) || unicode.IsDigit(prev) {
				continue
			}
		}
		if at[1] < len(text) {
			if next, _ := utf8.DecodeRuneInString(text[at[1]:]); next == '-' || next == '_' || unicode.IsLetter(next) || unicode.IsDigit(next) {
				continue
			}
		}
		if head := e.conversationHead(botID, strings.ToLower(text[at[0]:at[1]])); head != "" {
			heads[head] = true
		}
	}
	if len(heads) != 1 {
		return ""
	}
	for head := range heads {
		return head
	}
	return ""
}

// conversationOpeningFrom: a conversation another Bot opened has a lasting
// origin while that Bot sent work to it from one conversation only.
func (e *Engine) conversationOpeningFrom(bot, peer, part string) string {
	head := e.conversationHead(bot, part)
	if head == "" {
		return ""
	}
	origin, opening := "", ""
	for _, args := range e.inboxOrigins(bot, peer) {
		if args.FromPart == "" || e.conversationHead(bot, args.SessionID) != head {
			continue
		}
		source := e.conversationHead(peer, args.FromPart)
		if source == "" {
			source = args.FromPart
		}
		if origin != "" && source != origin {
			return ""
		}
		origin = source
		if args.OpensConversation {
			opening = args.FromPart
		}
	}
	return opening
}

// botMessageOrigin is the handoff a sender's part answers or opened.
func (e *Engine) botMessageOrigin(sender, target, fromPart string) string {
	if entry := e.live[fromPart]; entry != nil && entry.info != nil && entry.info.Kind == KindBot && entry.info.Role == "request" {
		request := entry.info
		if request.SenderSessionID == target && request.SenderRoomID == "" && request.SenderPart != "" {
			return request.SenderPart
		}
		return ""
	}
	return e.conversationOpeningFrom(sender, target, fromPart)
}

type destination struct{ part, by string }

func (e *Engine) botMessageDestination(sender, target, fromPart, named, text string) *destination {
	if named != "" {
		return &destination{named, "named"}
	}
	if origin := e.botMessageOrigin(sender, target, fromPart); origin != "" {
		return &destination{part: origin}
	}
	if mentioned := e.mentionedConversation(target, text); mentioned != "" {
		return &destination{mentioned, "mentioned"}
	}
	return nil
}

// promptOf is a user prompt or a Bot's request in a log, without its header.
func promptOf(event session.Event) string {
	if event.Type != session.TypeUserMessage {
		return ""
	}
	m := userMessageOf(event)
	s := sourceOf(m)
	text := textOf(m.Content)
	if s.Kind == "" || s.Kind == KindUser {
		return text
	}
	if s.Kind == KindBot && s.Role == "request" && !s.Handoff && !s.Resumed {
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			return rest
		}
		return text
	}
	return ""
}

func (e *Engine) recentPrompts(ctx context.Context, c Conversation) []string {
	var prompts []string
	parts := c.Parts[max(0, len(c.Parts)-2):]
	for i := len(parts) - 1; i >= 0 && len(prompts) < promptsMax; i-- {
		events, err := e.cfg.Log.Read(ctx, parts[i], 0)
		if err != nil {
			continue
		}
		for j := len(events) - 1; j >= 0 && len(prompts) < promptsMax; j-- {
			if text := promptOf(events[j]); text != "" {
				prompts = append(prompts, text)
			}
		}
	}
	return prompts
}

// unreadOf lists the deliveries waiting for a session: its inbox rows not yet
// answered and the relays in its session inbox.
func (e *Engine) unreadOf(sessionID string) []Delivery {
	out := e.pendingBotDeliveries(sessionID)
	if a := e.agents[sessionID]; a != nil {
		for _, m := range slices.Concat(a.nextStep, a.nextTurn) {
			if s := sourceOf(m); s.relay() {
				out = append(out, Delivery{From: s.SenderSessionID, Role: s.Role, ExchangeID: s.ExchangeID, Text: withoutHeader(textOf(m.Content))})
			}
		}
	}
	return out
}

type match struct {
	sessionID string
	score     float64
	steer     bool
}

// choose picks a conversation by the work or the topic it shares.
func (e *Engine) choose(ctx context.Context, botID string, m routeMessage) *match {
	conversations := e.conversations(botID)
	if m.work != "" && m.steer {
		var same []Conversation
		for _, c := range conversations {
			entry := e.live[c.SessionID]
			if c.EndedAt != 0 || entry == nil || entry.info == nil {
				continue
			}
			info := entry.info
			if info.Role == "request" && info.SenderSessionID == m.fromID && info.SenderPart == m.fromPart && e.sameWork(info.ExchangeID, m.work) {
				same = append(same, c)
			}
		}
		if len(same) == 1 {
			return &match{sessionID: same[0].SessionID, steer: true}
		}
	}
	query := topic(m.text)
	if len(query.terms) < 2 && len(query.issues) == 0 {
		return nil
	}
	var ranked []match
	for _, c := range conversations[:min(conversationsMax, len(conversations))] {
		prompts := e.recentPrompts(ctx, c)
		var scores []float64
		for _, p := range prompts {
			scores = append(scores, similarity(query, topic(p)))
		}
		active := 0.0
		if len(scores) > 0 {
			active = scores[0]
		}
		read := active
		if entry := e.live[c.SessionID]; entry == nil || !entry.hasTurn {
			read = 0
			for _, s := range scores {
				read = max(read, s)
			}
		}
		score := read
		var requests []Delivery
		for _, args := range e.unreadOf(c.SessionID) {
			if args.Role == "request" {
				requests = append(requests, args)
			}
		}
		for _, args := range requests[max(0, len(requests)-promptsMax):] {
			score = max(score, similarity(query, topic(args.Text)))
		}
		ranked = append(ranked, match{sessionID: c.SessionID, score: score, steer: m.steer && active > 0})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	if len(ranked) == 0 || ranked[0].score <= 0 {
		return nil
	}
	second := 0.0
	if len(ranked) > 1 {
		second = ranked[1].score
	}
	if ranked[0].score-second >= matchMargin {
		return &ranked[0]
	}
	return nil
}

type routeMessage struct {
	text, title, fromID, fromPart, originPart, work string
	newConversation, toUser, steer                  bool
}

type routed struct {
	sessionID      string
	steer, created bool
}

var errBotGone = errors.New("The receiving Bot no longer exists.")

// route finds the recipient's conversation for a message (conversation-routing.js route).
func (e *Engine) route(ctx context.Context, botID string, m routeMessage) (routed, error) {
	linked := m.originPart != ""
	var found *match
	switch {
	case linked:
		found = &match{sessionID: m.originPart}
	case !m.newConversation:
		if head, exchangeID := e.inboxOutstanding(m.fromID, botID, m.fromPart); head != "" {
			entry := e.live[head]
			steered := false
			if m.steer && entry != nil && entry.hasTurn {
				steered = slices.ContainsFunc(e.inboxSteered(head, entry.turn, true), func(s Source) bool { return s.ExchangeID == exchangeID })
			}
			sameTurn := entry != nil && entry.hasTurn && entry.info != nil && entry.info.ExchangeID == exchangeID
			found = &match{sessionID: head, steer: m.steer && (sameTurn || steered)}
		} else {
			found = e.choose(ctx, botID, m)
		}
	}
	if _, ok := e.botOf(botID); !ok {
		return routed{}, errBotGone
	}
	if found != nil {
		sessionID, err := e.openConversation(ctx, botID, found.sessionID)
		if err != nil {
			return routed{}, err
		}
		if sessionID != "" {
			return routed{sessionID: sessionID, steer: found.steer}, nil
		}
	}
	if !linked && !m.newConversation {
		current := e.chatOf(botID)
		conversations := e.conversations(botID)
		onlyPart := len(conversations) > 0 && len(conversations[0].Parts) == 1
		entry := e.live[current]
		idle := entry == nil || !entry.hasTurn
		if onlyPart && idle && len(e.unreadOf(current)) == 0 && !e.partTalked(ctx, current) {
			if a, err := e.agentLocked(ctx, current); err == nil && !a.running && !a.hasPending() && !e.hooks.Switching(botID) {
				return routed{sessionID: current}, nil
			}
		}
	}
	title := strings.TrimSpace(m.title)
	if title == "" {
		title = conversationTitle(m.text)
	}
	sessionID, err := e.newConversation(ctx, botID, title)
	if err != nil {
		return routed{}, err
	}
	if sessionID == "" {
		return routed{}, errBotGone
	}
	return routed{sessionID: sessionID, created: true}, nil
}

// conversationTitle names a conversation by the first line of its request.
func conversationTitle(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.Join(strings.Fields(line), " ")
	if runes := []rune(line); len(runes) > 80 {
		line = strings.TrimRightFunc(string(runes[:79]), unicode.IsSpace) + "…"
	}
	return line
}
