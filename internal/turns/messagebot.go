package turns

// message_bot (core/tools.js): a Bot's message to another Bot. It goes into the
// persistent Bot inbox of the conversation routing picks, opens a work the reply
// settles, and is refused when the target already waits for the caller's work
// (SEM-WORK-002). From a group session it calls the member in the group instead.
// A named request (request_id) is admitted once (requests.go).

import (
	"context"
	"strconv"
	"strings"
)

// MessageBotArgs are message_bot's arguments.
type MessageBotArgs struct {
	To              string `json:"to"`
	Message         string `json:"message"`
	WorkIntent      string `json:"work_intent,omitempty"`
	WorkItemID      string `json:"work_item_id,omitempty"`
	Acceptance      string `json:"acceptance,omitempty"`
	ReplyTo         string `json:"reply_to,omitempty"`
	When            string `json:"when,omitempty"`
	NewConversation bool   `json:"new_conversation,omitempty"`
	Conversation    string `json:"conversation,omitempty"`
	Title           string `json:"title,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
}

func refuse(text string) error { return ErrRefused{Text: text} }

// worksOf are the works the calling turn does: what it answers, the requests that
// joined it and the ones that steered it.
func (e *Engine) worksOf(sessionID string) []string {
	entry := e.live[sessionID]
	if entry == nil {
		return nil
	}
	var infos []*Source
	infos = append(infos, entry.info)
	for i := range entry.joined {
		infos = append(infos, &entry.joined[i].Info)
	}
	for _, s := range e.inboxSteered(sessionID, entry.turn, false) {
		s := s
		infos = append(infos, &s)
	}
	var out []string
	for _, info := range infos {
		if work := workOf(info); work != "" {
			out = append(out, work)
		}
	}
	return out
}

func (e *Engine) whereIs(sessionID string) string {
	owner := e.owner(sessionID)
	if owner.Kind == GroupMember {
		return `group "` + owner.RoomName + `"`
	}
	if owner.Background {
		return "another of its conversations"
	}
	return "its own chat"
}

// activeElsewhere lists where a Bot runs a turn now, other than sessionID.
func (e *Engine) activeElsewhere(botID, sessionID string) []string {
	if e.cfg.Team == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, id := range e.cfg.Team.SessionsOf(botID) {
		if id == sessionID || seen[id] {
			continue
		}
		seen[id] = true
		if entry := e.live[id]; entry != nil && entry.hasTurn {
			out = append(out, e.whereIs(id))
		}
	}
	return out
}

// upstreamRefusal answers a message to a Bot that waits for the caller's work: it
// is not sent; when it can stand as the answer to the turn's work it is kept as
// what the Bot said for it.
func (e *Engine) upstreamRefusal(sessionID, senderID, targetID, targetName, said string, args MessageBotArgs) string {
	plain := "Not sent: " + targetName + " is waiting for the result of the work you are doing, and your answer reaches it by itself once everything you handed on is back."
	entry := e.live[sessionID]
	var work string
	if entry != nil {
		work = workOf(entry.info)
	}
	asker := ""
	if e.ownsWork(senderID, work) {
		asker = e.works[work].From
	}
	answers := asker != "" && args.ReplyTo != "user" && args.When != "queue" && e.upstreamOf([]string{work})[targetID]
	if !answers || entry == nil {
		return plain + " Finish the work and end your turn; to ask " + targetName + " something, end your turn with the question."
	}
	askerName := e.botName(asker)
	to := targetName
	if asker != targetID {
		to = askerName + " as your answer, and reaches " + targetName + " with " + askerName + "'s answer"
	}
	if strings.TrimSpace(strings.Join(entry.texts[min(entry.shown, len(entry.texts)):], "")) != "" {
		return plain + " Your message was not kept: this turn already wrote text, and that goes up to " + to + ". Write the message in your final answer."
	}
	before := e.keptUp[sessionID]
	again := before != nil && before.turn == entry.turn && before.work == work
	replaced := !again && e.works[work].Held != ""
	text := said
	if again {
		text = before.text + "\n\n" + said
	}
	for id, kept := range e.keptUp {
		if other := e.live[id]; other == nil || !other.hasTurn || other.turn != kept.turn {
			delete(e.keptUp, id)
		}
	}
	e.keptUp[sessionID] = &keptMessage{turn: entry.turn, work: work, text: headOf(text, textKept+1)}
	e.holdWork(work, text)
	cut := textLen(text) > textKept
	var kept string
	switch {
	case again && cut:
		kept = "Your message was kept as your answer, after what was kept before in this turn, but only the first " + strconv.Itoa(textKept) + " characters of all of it."
	case again:
		kept = "Your message was kept as your answer, after what was kept before in this turn."
	default:
		kept = "Your message was"
		if cut {
			kept = "Only its first " + strconv.Itoa(textKept) + " characters were"
		}
		kept += " kept as your answer"
		if replaced {
			kept += ", in place of what was kept for this work before this turn"
		}
		kept += "."
	}
	whole := ""
	if cut {
		whole = " To send all of it, write it in full as your answer."
	}
	it := "it"
	if cut {
		it = "that part"
	}
	return plain + " " + kept + whole + " If you end your turn without writing any text, " + it + " goes up to " + to + "; any text you write for this work from now on goes up instead."
}

type keptMessage struct {
	turn       int64
	work, text string
}

func tooLong(text string) string {
	return "Not sent: the message has " + strconv.Itoa(textLen(text)) + " characters, more than " + strconv.Itoa(MessageInlineMax) +
		", and this DeepSeek Harness cannot send it as a file. Write it to a file in your working folder and send its path instead."
}

// attachLong is a message as it goes out: inline, or as a file when it is long; ok
// false when it is too long and cannot go as a file.
func (e *Engine) attachLong(text, name string) (LongText, bool) {
	if utf16Len(text) <= MessageInlineMax {
		return LongText{Text: text}, true
	}
	return e.hooks.AttachLong(text, name)
}

// MessageBot runs message_bot for the session that calls it. A refusal is an
// ErrRefused (the tool failed); any other answer is the tool's result.
func (e *Engine) MessageBot(ctx context.Context, sessionID string, args MessageBotArgs) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.messageBot(ctx, sessionID, args)
}

func (e *Engine) messageBot(ctx context.Context, sessionID string, args MessageBotArgs) (string, error) {
	if args.ReplyTo == "user" {
		if watcher, ok := e.hooks.(WorkWatcher); ok {
			if entry := e.live[sessionID]; entry != nil && watcher.WorkTracked(workOf(entry.info)) {
				return "", refuse("CI delegations require a tracked reply to the requesting Bot")
			}
		}
	}
	senderID := e.selfOf(sessionID)
	sender, ok := e.botOf(senderID)
	if !ok {
		return "Only Bots on the team can use message_bot.", nil
	}
	target, ok := e.cfg.Team.FindBot(args.To)
	if !ok {
		var names []string
		for _, bot := range e.cfg.Team.Bots() {
			names = append(names, bot.Name)
		}
		return "No Bot named " + args.To + ". Team: " + strings.Join(names, ", "), nil
	}
	if target.ID == sender.ID {
		return "You cannot message yourself.", nil
	}
	if strings.TrimSpace(args.Message) == "" {
		return "Write a message to send.", nil
	}
	name := strings.TrimSpace(args.RequestID)
	if n := textLen(name); n > RequestNameMax {
		return "The request_id is " + strconv.Itoa(n) + " characters long; a request name is at most " + strconv.Itoa(RequestNameMax) + ".", nil
	}
	text := args.Message
	owner := e.owner(sessionID)
	room := ""
	if owner.Kind == GroupMember {
		room = owner.RoomID
	}
	newConversation := room == "" && args.NewConversation
	given := strings.TrimSpace(args.Conversation)
	if given != "" && room != "" {
		return "", refuse("Not sent: conversation applies only when you message from your own chat. In a group, call the member there.")
	}
	if given != "" && newConversation {
		return "", refuse("Not sent: conversation names an existing conversation and new_conversation asks for a new one. Send with only one of them.")
	}
	var request *RequestIdentity
	if name != "" {
		context := "chat"
		if room != "" {
			context = "room:" + room
		}
		payload := requestPayload{To: target.ID, Message: strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(args.Message, "\r\n", "\n"), "\r", "\n")),
			ReplyTo: "me", When: "now", WorkIntent: args.WorkIntent, WorkItemID: args.WorkItemID, Acceptance: args.Acceptance,
			NewConversation: newConversation, Conversation: given}
		if args.ReplyTo == "user" {
			payload.ReplyTo = "user"
		}
		if args.When == "queue" {
			payload.When = "queue"
		}
		request = requestIdentity(sender.ID, context, name, payload)
	}
	answer := func(outcome RequestOutcome) (string, error) {
		switch outcome.Status {
		case "conflict":
			return "", refuse(`Not sent: request_id "` + name + `" was already used for a different request. A request_id names one request; send this one under a new name.`)
		case "uncertain":
			return "", refuse(`Not sent again: the outcome of request_id "` + name + `" is not known (the delivery failed, or Godbot restarted while it was in flight), so it was not sent again. Check whether ` + target.Name + ` got it before sending it under a new name.`)
		case "expired":
			return `Nothing was sent again: request_id "` + name + `" was admitted before, but its receipt is no longer kept, so only the fact that it was sent is left. Send the work under a new request_id if it must be done again.`, nil
		case "readonly":
			return "", refuse(`Not sent: this window cannot save the Bot team, so it cannot record the request_id "` + name + `". Send it from the window that owns the team.`)
		}
		return outcome.Receipt, nil
	}
	if request != nil {
		if seen := e.knownRequest(request); seen != nil {
			return answer(*seen)
		}
	}
	namedPart := ""
	if given != "" {
		namedPart = e.conversationHead(target.ID, given)
		if namedPart == "" {
			namedPart = e.conversationHead(target.ID, strings.ToLower(given))
		}
		if namedPart == "" {
			shown := given
			if runes := []rune(given); len(runes) > 80 {
				shown = string(runes[:80]) + "…"
			}
			return "", refuse("Not sent: " + shown + " is not one of " + target.Name + "'s conversations. Check the session ID, or leave conversation out to let Godbot choose.")
		}
	}
	if room != "" {
		if members, ok := e.cfg.Team.(interface {
			RoomMembers(roomID string) []string
			IsAdminOf(roomID, botID string) bool
		}); ok {
			in := false
			for _, id := range members.RoomMembers(room) {
				in = in || id == target.ID
			}
			if !in {
				add := ""
				if sender.Main || members.IsAdminOf(room, sender.ID) {
					add = ", or add it yourself with update_group first"
				}
				return "", refuse("Not sent: " + target.Name + ` is not in "` + owner.RoomName + `", and work for this group stays in it. Ask the user to add ` + target.Name + " to the group" + add + ".")
			}
		}
		send := func() (string, error) {
			call := "@" + target.Name
			line := strings.TrimSpace(text)
			if !strings.HasPrefix(line, call) {
				line = call + " " + line
			}
			info := Source{}
			if entry := e.live[sessionID]; entry != nil && entry.info != nil {
				info = *entry.info
			}
			e.hooks.RoomStepText(sessionID, info, line, false)
			return "Called " + target.Name + ` in "` + owner.RoomName + `" with your message, as writing "` + call + `" there does: it works on it in the group, and you answer its result there. Nothing went to its own chat.`, nil
		}
		if request == nil {
			return send()
		}
		outcome, err := e.admitRequest(request, send)
		if err != nil {
			return "", err
		}
		return answer(outcome)
	}
	if args.WorkIntent == "follow-up" && args.WorkItemID == "" {
		return "", refuse("Choose the existing work item for this follow-up.")
	}
	// A follow-up goes to the conversation its work item runs in.
	if tracker, ok := e.hooks.(WorkTracker); ok && args.WorkIntent == "follow-up" {
		part, err := tracker.FollowUpPart(args.WorkItemID, sender.ID, target.ID)
		if err != nil {
			return "", refuse(err.Error())
		}
		bound := e.conversationHead(target.ID, part)
		if bound == "" || newConversation || (namedPart != "" && namedPart != bound) {
			return "", refuse("The work item belongs to a different conversation. Send the follow-up to its existing conversation.")
		}
		namedPart = bound
	}
	works := e.worksOf(sessionID)
	if e.upstreamOf(works)[target.ID] {
		return e.upstreamRefusal(sessionID, sender.ID, target.ID, target.Name, strings.TrimSpace(text), args), nil
	}
	send := func() (string, error) {
		toUser := args.ReplyTo == "user"
		work := ""
		if !toUser && len(works) > 0 {
			work = works[0]
		}
		fromPart := ""
		if owner.Kind != GroupMember {
			fromPart = sessionID
		}
		var dest *destination
		if !newConversation {
			dest = e.botMessageDestination(sender.ID, target.ID, fromPart, namedPart, text)
		}
		originPart := ""
		if dest != nil {
			originPart = dest.part
		}
		filename := "Message from " + sender.Name + ".txt"
		original, ok := e.attachLong(text, filename)
		if !ok {
			if request != nil {
				request.Unsent = true
			}
			return tooLong(text), nil
		}
		title := strings.TrimSpace(args.Title)
		steer := args.When != "queue" && !toUser
		from := fromPart
		if from == "" {
			from = e.chatOf(sender.ID)
		}
		initiator := e.origin.delegate(from, sender.ID)
		e.inboxBoot()
		where, err := e.route(ctx, target.ID, routeMessage{text: text, title: title, fromID: sender.ID, fromPart: fromPart,
			originPart: originPart, work: work, newConversation: newConversation, toUser: toUser, steer: steer})
		if err != nil {
			return "", err
		}
		var earlier *InboxRow
		if originPart == "" && args.WorkIntent != "delegate" && args.WorkItemID == "" {
			earlier = e.unread(where.sessionID, unreadMatch{From: sender.ID, FromPart: fromPart, To: target.ID, Work: work,
				ToUser: toUser, Steer: steer, Text: text, Initiator: initiator})
		}
		var combined string
		var merged *LongText
		if earlier != nil {
			previous := earlier.FullText
			if previous == "" {
				previous = earlier.Args.Text
			}
			combined = previous + "\n\n" + text
			if long, ok := e.attachLong(combined, filename); ok {
				merged = &long
			}
		}
		place := "its conversation for this work"
		switch {
		case where.created:
			place = "a new conversation"
		case dest != nil && dest.by == "named":
			place = "the conversation you named"
		case dest != nil && dest.by == "mentioned":
			place = "the conversation your message names by session ID"
		}
		reply := "Its reply will arrive back in this conversation as a new message. Do not wait for it."
		if toUser {
			reply = "It will answer the user in that conversation. Point the user to " + target.Name + "'s chat."
		}
		asker := ""
		if e.ownsWork(sender.ID, work) {
			if bot, ok := e.botOf(e.works[work].From); ok {
				asker = bot.Name
			}
		}
		elsewhere := e.activeElsewhere(target.ID, where.sessionID)
		receipt := func(joins bool) string {
			parts := []string{"For " + target.Name + " in " + place + ".", reply}
			if joins {
				parts = append(parts, "Your update was added to the earlier unread message.")
			}
			if asker != "" {
				parts = append(parts, "When you have handed on everything, end your turn. Each reply brings you back to this work, and your answer goes to "+asker+" once all of it is back.")
			}
			if len(elsewhere) > 0 {
				parts = append(parts, "Its other work continues in "+strings.Join(elsewhere, " and ")+".")
			}
			return strings.Join(parts, " ")
		}
		argsOf := func(exchangeID string, body LongText) Delivery {
			d := Delivery{From: sender.ID, To: target.ID, SessionID: where.sessionID, FromPart: fromPart, Text: body.Text, Files: body.Files,
				Length: body.Length, Role: "request", Steer: where.steer, ExchangeID: exchangeID, Title: title, WorkIntent: args.WorkIntent,
				OpensConversation: where.created, Initiator: initiator}
			if toUser {
				d.Audience = "user"
			}
			if !where.created && dest != nil {
				d.Addressed = dest.by
			}
			return d
		}
		if merged != nil {
			d := earlier.Args
			d.Text, d.Files, d.Length = merged.Text, merged.Files, merged.Length
			full := ""
			if merged.Length != 0 {
				full = combined
			}
			row, err := e.enqueue(d, EnqueueOptions{Previous: earlier, FullText: full, Request: request, Receipt: receipt(true)})
			if err != nil {
				return "", err
			}
			if row != nil {
				return e.inboxReceipt(row.ID, receipt(true)), nil
			}
		}
		exchangeID := e.cfg.NewID()
		delivery := argsOf(exchangeID, original)
		opt := EnqueueOptions{Request: request, Receipt: receipt(false)}
		if original.Length != 0 {
			opt.FullText = text
		}
		if !toUser {
			opt.OpenWork = &Work{From: sender.ID, To: target.ID, Parent: work, FromPart: fromPart}
		}
		tracker, tracking := e.hooks.(WorkTracker)
		tracked := false
		if tracking && args.WorkIntent != "" {
			card := delivery
			card.Text = text
			if tracked, err = tracker.TrackDelegation(card, sessionID, args.Acceptance, args.WorkItemID, args.WorkIntent); err != nil {
				return "", err
			}
		}
		row, err := e.enqueue(delivery, opt)
		if err != nil {
			if tracked {
				tracker.TrackAdmissionFailed(exchangeID)
			}
			return "", err
		}
		return e.inboxReceipt(row.ID, receipt(false)), nil
	}
	if request == nil {
		return send()
	}
	outcome, err := e.admitRequest(request, send)
	if err != nil {
		return "", err
	}
	return answer(outcome)
}
