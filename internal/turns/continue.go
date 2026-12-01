package turns

// Going on after a fix (turns.md §7; core/turns.js unblockBots, goOn, resumeBot).

import (
	"context"
	"slices"
)

type continuationState struct {
	// goingOn: Bots told to go on whose turn has not ended yet. wentOn: Bots the
	// host went on with after a fix, with no turn failed since.
	goingOn map[string]bool
	wentOn  map[string]bool
}

func (c *continuationState) init() { c.goingOn, c.wentOn = map[string]bool{}, map[string]bool{} }

// Fix is what the user fixed (unblockBots): a key set for Ref (KeyRefs names the
// key each provider reads), a sign-in, the providers a key now exists for, or a
// local agent CLI signed in.
type Fix struct {
	Ref           string
	KeyRefs       map[string]string
	SignedIn      bool
	Keyed         []string
	LocalSignedIn string
}

var (
	keyCodes    = []string{"MISSING_CREDENTIAL", "INVALID_CREDENTIAL", "AUTH"}
	signInCodes = []string{"ACCOUNT_SIGN_IN_REQUIRED", "ACCOUNT_SIGNED_OUT", "ACCOUNT_TOKEN_INVALID"}
)

func (f Fix) fixes(b Block) bool {
	if f.SignedIn && slices.Contains(signInCodes, b.Code) {
		return true
	}
	if f.Ref != "" && slices.Contains(keyCodes, b.Code) {
		ref, ok := f.KeyRefs[b.Provider]
		if !ok || ref == f.Ref {
			return true
		}
	}
	if b.Code == "MISSING_CREDENTIAL" && b.Provider != "" && slices.Contains(f.Keyed, b.Provider) {
		return true
	}
	return f.LocalSignedIn != "" && b.Code == "LOCAL_AGENT_SIGNIN" && (b.Provider == "" || b.Provider == f.LocalSignedIn)
}

// UnblockBots lifts the blocking failures a fix can fix and wakes the Bots' inboxes;
// a local agent's sign-in also goes on with the user's message a Bot failed on
// (SEM-ROUTE-014, 015). A read-only host leaves it to the one that runs the team.
func (e *Engine) UnblockBots(fix Fix) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readOnly() || e.cfg.Team == nil {
		return
	}
	type lifted struct {
		id    string
		block Block
	}
	var all []lifted
	for _, bot := range e.cfg.Team.Bots() {
		state := e.botState(bot.ID)
		if state.Blocked == nil || !fix.fixes(*state.Blocked) {
			continue
		}
		all = append(all, lifted{bot.ID, *state.Blocked})
		state.Blocked = nil
		e.saveBotState(bot.ID, state)
		e.hooks.WakeBotInbox(bot.ID)
	}
	for _, l := range all {
		goesOn := fix.LocalSignedIn != "" && l.block.Code == "LOCAL_AGENT_SIGNIN" && l.block.Answering
		if goesOn {
			e.continue_.wentOn[l.id] = true
		}
		if e.hooks.ReleaseKickoff(l.id) {
			continue
		}
		if goesOn {
			if err := e.goOn(l.id, l.block.Code); err != nil {
				e.warn("godbot: %s did not go on after the fix: %s", l.id, err)
			}
		}
	}
}

// goOn asks a Bot to answer the user's last message, which is not sent again. A
// greeting on its way, a turn under way in its chat or a go-on not yet ended
// answers already.
func (e *Engine) goOn(botID, code string) error {
	if e.continue_.goingOn[botID] || e.hooks.GreetingOut(botID) {
		return nil
	}
	if entry := e.live[e.chatOf(botID)]; entry != nil && entry.hasTurn {
		return nil
	}
	e.continue_.goingOn[botID] = true
	text := "Your last turn failed"
	if code != "" {
		text += " (" + code + ")"
	}
	text += " and the user has fixed it. Answer the user's last unanswered message."
	if _, err := e.deliverLocked(context.Background(), Delivery{To: botID, Role: "continue", Text: text}); err != nil {
		delete(e.continue_.goingOn, botID)
		return err
	}
	return nil
}

// ErrBackupActive refuses a Retry while a backup Bot handles the task.
var ErrBackupActive = ErrRefused{"A backup Bot is still handling this task."}

// ResumeBot is the repair card's Retry: a greeting that failed goes out again;
// otherwise the Bot goes on with the user's last message, unless the host went on
// after the fix.
func (e *Engine) ResumeBot(botID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.handoffActive(e.chatOf(botID)) {
		return ErrBackupActive
	}
	if e.hooks.ReleaseKickoff(botID) || e.continue_.wentOn[botID] {
		return nil
	}
	code := ""
	if blocked := e.botState(botID).Blocked; blocked != nil {
		code = blocked.Code
	}
	return e.goOn(botID, code)
}
