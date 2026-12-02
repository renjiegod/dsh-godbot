package team

// The group side of a member session's turns: the turn engine's hooks (called with
// the engine's lock held, so nothing here calls the engine but from a goroutine of
// its own), the posts members make outside a round, and the user's stops.

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

var _ turns.RoomHooks = (*Rounds)(nil)

// memberIn is the group and member of a member session.
func (r *Rounds) memberIn(sessionID string, info turns.Source) (RoundRoom, RoundMember, bool) {
	botID, roomID := r.cfg.Store.Owner(sessionID)
	if roomID == "" {
		roomID = info.RoomID
	}
	room, ok := r.cfg.Store.Room(roomID)
	if !ok || botID == "" || !room.has(botID) {
		return RoundRoom{}, RoundMember{}, false
	}
	member, ok := r.cfg.Store.Member(botID)
	return room, member, ok
}

func (r *Rounds) owner(sessionID string) (string, string) { return r.cfg.Store.Owner(sessionID) }

// RoomWaiter resolves the call a member's turn answered: its text, its failure, or
// nothing when it was stopped. False when the round no longer waits for it.
func (r *Rounds) RoomWaiter(exchangeID string, text *string, failure *turns.Failure) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case failure != nil:
		return r.finish(exchangeID, reply{failure: failure})
	case text != nil:
		t := *text
		return r.finish(exchangeID, reply{text: &t})
	}
	return r.finish(exchangeID, reply{stopped: true})
}

// TouchRoomTurn: any event of a member session restarts its calls' waits.
func (r *Rounds) TouchRoomTurn(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.waitersOf(sessionID, r.owner) {
		r.touch(w)
	}
}

// WorkRoomTurn: a tool that is not the team's own starts the work grace.
func (r *Rounds) WorkRoomTurn(sessionID, tool string) {
	if teamTools[tool] {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.waitersOf(sessionID, r.owner) {
		r.work(w)
	}
}

// TouchRoomWaiter restarts one call's wait.
func (r *Rounds) TouchRoomWaiter(exchangeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.waiters[exchangeID]; w != nil {
		r.touch(w)
	}
}

// FailRoomTurn fails the calls a session answers.
func (r *Rounds) FailRoomTurn(sessionID string, failure turns.Failure) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	waiters := r.waitersOf(sessionID, r.owner)
	for _, w := range waiters {
		f := failure
		r.finishWaiter(w, reply{failure: &f})
	}
	return len(waiters) > 0
}

// WorkingRoomWaiter lets the round go on without a member whose input waits for
// its usage limit (bot-budget.js roomWaiters resolve working): the member posts
// its answer when the input is released.
func (r *Rounds) WorkingRoomWaiter(exchangeID string) bool {
	if exchangeID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finish(exchangeID, reply{working: true})
}

// YieldRoomTurn: a member that waits for the user's approval gives up its place
// in the round (SEM-ROOM-003); its turn goes on and posts when it ends.
func (r *Rounds) YieldRoomTurn(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.waitersOf(sessionID, r.owner) {
		r.finishWaiter(w, reply{approval: true})
	}
}

// CallsRoomMember reports a reply that calls another member.
func (r *Rounds) CallsRoomMember(sessionID string, info turns.Source, text string) bool {
	room, member, ok := r.memberIn(sessionID, info)
	if !ok {
		return false
	}
	_, named := mentions(stripOwnName(member.Name, text), r.members(room))
	for _, m := range named {
		if m.ID != member.ID {
			return true
		}
	}
	return false
}

// RoomResumed posts that a member picks up work a restart cut.
func (r *Rounds) RoomResumed(roomID, botID string) {
	room, ok := r.cfg.Store.Room(roomID)
	member, okMember := r.cfg.Store.Member(botID)
	if !ok || !okMember || !room.has(botID) {
		return
	}
	r.postToRoom(room, member, Post{Resumed: true, Quiet: true})
}

// HelperFailed posts one row for a member's background helper that did not finish
// (SEM-SUB-005), whichever ending names it first.
func (r *Rounds) HelperFailed(sessionID, child, stopReason, helper, closing string) {
	r.mu.Lock()
	if child == "" || r.helperNoted[child] {
		r.mu.Unlock()
		return
	}
	r.helperNoted[child] = true
	r.mu.Unlock()
	room, member, ok := r.memberIn(sessionID, turns.Source{})
	if !ok {
		return
	}
	reason := stopReason
	if reason == "" {
		reason = "error"
	}
	summary := "subagent ended (" + headOf(reason, 40) + ")"
	if closing != "" {
		summary += ": " + headOf(collapse(closing), 240)
	}
	detail := summary
	line := Line{"who": "Godbot", "kind": "notice", "reason": "helper-failed", "names": []string{member.Name}, "about": member.ID,
		"stopReason": headOf(reason, 40)}
	if helper != "" {
		helper = headOf(collapse(helper), 120)
		detail = helper + " — " + summary
		line["helper"] = helper
	}
	line["detail"] = detail
	r.cfg.Store.Say(room.ID, line)
}

func collapse(text string) string {
	out := []rune{}
	space := false
	for _, c := range text {
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			space = true
			continue
		}
		if space && len(out) > 0 {
			out = append(out, ' ')
		}
		space = false
		out = append(out, c)
	}
	return string(out)
}

// RoomStepText is what a member says while it works: into its round's call when
// the round still waits for it, else into the group.
func (r *Rounds) RoomStepText(sessionID string, info turns.Source, raw string, first bool) {
	room, member, ok := r.memberIn(sessionID, info)
	if !ok {
		return
	}
	text := stripOwnName(member.Name, raw)
	if isPass(text) {
		return
	}
	r.mu.Lock()
	var w *waiter
	if info.Role == "room" {
		w = r.waiters[info.ExchangeID]
	}
	r.mu.Unlock()
	if w != nil {
		w.say(text)
		return
	}
	calls := r.CallsRoomMember(sessionID, info, text)
	r.mu.Lock()
	running := r.running[room.ID]
	r.mu.Unlock()
	work := r.workOf(sessionID)
	if !calls && running != nil {
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "text": text}, work))
		return
	}
	r.postToRoom(room, member, Post{Text: text, Progress: true, Quiet: !calls, Work: work})
}

// LateRoomReply posts what a member's turn ended with after its round moved on:
// the member that asked for it, and anyone it names, answer it.
func (r *Rounds) LateRoomReply(sessionID string, info turns.Source, text string, shown bool, _ int) {
	room, member, ok := r.memberIn(sessionID, info)
	if !ok {
		return
	}
	text = stripOwnName(member.Name, text)
	askedBy := info.AskedBy
	work := r.workOf(sessionID)
	if isPass(text) {
		if (shown && askedBy != "") || r.hasWorkspaceReview(work) {
			r.postToRoom(room, member, Post{Late: true, Done: true, AskedBy: askedBy, Work: work})
		}
		return
	}
	r.postToRoom(room, member, Post{Text: text, Late: true, AskedBy: askedBy, Work: work})
}

// LateRoomFailure: a member the round left behind failed.
func (r *Rounds) LateRoomFailure(sessionID string, info turns.Source, failure turns.Failure) {
	room, member, ok := r.memberIn(sessionID, info)
	if !ok {
		return
	}
	r.noteFailure(room, member, failure)
	f := failure
	r.postToRoom(room, member, Post{Text: "Could not finish: its model call failed (" + failureText(failure) + ").", Late: true, Quiet: true, Failed: &f})
}

// postToRoom is a member's post: into the running round at once, else into the
// group's own session, which relays it as a new round.
func (r *Rounds) postToRoom(room RoundRoom, sender RoundMember, post Post) {
	post.BotID, post.Name = sender.ID, sender.Name
	r.mu.Lock()
	rd := r.running[room.ID]
	if rd != nil && !rd.closed && rd.ctx.Err() == nil {
		r.sayPost(room, sender, post)
		r.callPost(room, rd, sender, post)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if room.Session == "" {
		return
	}
	source := map[string]any{"kind": turns.KindBot, "form": "relay", "role": "post", "exchangeId": r.cfg.NewID(), "senderName": sender.Name,
		"senderSessionId": sender.ID, "roomId": room.ID}
	for key, on := range map[string]bool{"member": post.Member, "late": post.Late, "progress": post.Progress, "quiet": post.Quiet,
		"resumed": post.Resumed, "stopped": post.Stopped, "done": post.Done} {
		if on {
			source[key] = true
		}
	}
	if post.Failed != nil {
		source["failed"] = post.Failed
	}
	if post.AskedBy != "" {
		source["askedBy"] = post.AskedBy
	}
	if post.Work != nil {
		source["work"] = post.Work
	}
	raw, _ := json.Marshal(source)
	content := []llm.Block{llm.Text("[Group post from " + sender.Name + "]\n" + post.Text)}
	for _, file := range post.Files {
		content = append(content, llm.Block{Type: llm.BlockFile, Attachment: file})
	}
	m := turns.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: content, Source: raw}
	r.async(func() {
		if err := r.cfg.Engine.Followup(context.Background(), room.Session, m); err != nil {
			r.cfg.Warn("godbot: post from %s to %s failed: %s", sender.Name, room.Name, err)
		}
	})
}

// Greet opens a new group with its admin asking what the group is for.
func (r *Rounds) Greet(roomID string) {
	room, ok := r.cfg.Store.Room(roomID)
	if !ok || room.Session == "" {
		return
	}
	source, _ := json.Marshal(map[string]any{"kind": turns.KindBot, "form": "relay", "role": "kickoff", "exchangeId": r.cfg.NewID(),
		"senderName": "You", "roomId": room.ID})
	m := turns.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text("[Bot team setup]\n")}, Source: source}
	r.async(func() {
		if err := r.cfg.Engine.Followup(context.Background(), room.Session, m); err != nil {
			r.cfg.Warn("godbot: greeting %s failed: %s", room.Name, err)
		}
	})
}

// RoomFailoverInput is the task the call exchangeID offers a backup Bot: the
// user's message that opened its round, for a call no Bot made.
func (r *Rounds) RoomFailoverInput(exchangeID string) (string, []json.RawMessage, []json.RawMessage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.waiters[exchangeID]
	if w == nil || w.failover == nil {
		return "", nil, nil, false
	}
	return w.failover.Text, w.failover.Images, w.failover.Files, true
}

// InRound reports a member the round running in a group still has a call for
// (one that did not fail or was not stopped): a backup Bot is never one of them.
func (r *Rounds) InRound(roomID, botID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rd := r.running[roomID]
	if rd == nil || rd.closed {
		return false
	}
	return slices.ContainsFunc(rd.slots, func(s *slot) bool {
		return s.id == botID && s.status != "failed" && s.status != "cancelled"
	})
}

// Active reports a round running or finishing in a group.
func (r *Rounds) Active(roomID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[roomID] != nil || r.finalizing[roomID]
}

// GroupRoundStatus is the live portion of a round's reads. A finalizing round
// is still active for the open rows, but it no longer has a progress entry.
type GroupRoundStatus struct {
	Active   bool
	CallID   string
	From     int64
	Speaking []string
}

// Status returns the relay call and speakers from the same point in a round.
func (r *Rounds) Status(roomID string) GroupRoundStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	rd := r.running[roomID]
	out := GroupRoundStatus{Active: rd != nil || r.finalizing[roomID], Speaking: []string{}}
	if rd == nil {
		return out
	}
	out.CallID, out.From = rd.callID, rd.startSeq
	for _, s := range rd.slots {
		if s.status == "speaking" {
			out.Speaking = append(out.Speaking, s.id)
		}
	}
	return out
}

// StopRound stops the round running in a group, with the member turns it started.
func (r *Rounds) StopRound(roomID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rd := r.running[roomID]
	if rd != nil {
		rd.cancel()
	}
	if r.finalizing[roomID] {
		r.stoppedFin[roomID] = true
	}
	return rd != nil || r.finalizing[roomID]
}

// StopMemberWork stops a member's work in a group: its running turn there, and
// says so in the group.
func (r *Rounds) StopMemberWork(ctx context.Context, roomID, botID, sessionID string) bool {
	room, ok := r.cfg.Store.Room(roomID)
	member, okMember := r.cfg.Store.Member(botID)
	if !ok || !okMember || sessionID == "" || !r.cfg.Engine.Busy(sessionID) {
		return false
	}
	_ = r.cfg.Engine.Cancel(ctx, sessionID, turns.Cause{Kind: turns.CauseUser}, false)
	r.postToRoom(room, member, Post{Quiet: true, Stopped: true})
	return true
}
