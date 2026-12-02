package host

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/team"
)

const legacyBrowserNote = "The user is controlling this browser."

type legacyBrowserHold struct {
	holder  string
	reason  string
	expires time.Time
}

func legacyBrowserHolder(ctx context.Context, caller team.Caller) string {
	switch caller {
	case team.BrowserOwner:
		return "profile-browser"
	case team.PhoneOwner:
		if id := team.PhoneDevice(ctx); id != "" {
			return "paired-phone:" + id
		}
	}
	return ""
}

func (r *Runtime) legacyBrowserEndpoint(ctx context.Context, caller team.Caller, endpoint string, body object) team.Reply {
	holder := legacyBrowserHolder(ctx, caller)
	if holder == "" {
		return team.Failure("bot/refused", "Browser control requires the profile owner.")
	}
	botID := str(body["botId"])
	partID := (teamView{r}).ChatOf(botID)
	if !browserProfileID.MatchString(botID) || partID == "" {
		return team.Failure("bot/not-found", "Unknown Bot")
	}
	if endpoint == "browser-give-back" {
		if value, present := body["outcome"]; present && !slices.Contains([]string{"done", "skip", "returned"}, str(value)) {
			return team.Failure("bot/invalid", "Nothing to send")
		}
		if _, present := body["callId"]; present {
			return team.Failure("bot/stale", "This handoff is no longer open")
		}
	}
	if !r.BrowserViewerAvailable() {
		if endpoint == "browser-stop" {
			return reply(true, r.stopBrowserWork(ctx, botID, partID))
		}
		return team.Failure("bot/browser-off", "Bot browsers are off on this host")
	}
	entry, err := r.browsers.entry(botID)
	if err != nil {
		return reply(nil, err)
	}
	result := r.browsers.legacyOperation(ctx, entry, endpoint, holder, botID, partID)
	if !result.OK || endpoint != "browser-stop" {
		return result
	}
	return reply(true, r.stopBrowserWork(ctx, botID, partID))
}

func (v *browserViews) legacyOperation(ctx context.Context, entry *browserView, endpoint, holder, botID, partID string) team.Reply {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if (teamView{v.r}).ChatOf(botID) != partID {
		return team.Failure("bot/stale", "The Bot has changed conversations")
	}
	if err := v.bindSession(ctx, entry, botID, partID); err != nil {
		return reply(nil, err)
	}
	if !entry.isOpen() {
		if endpoint == "browser-stop" {
			return team.Success(true)
		}
		return team.Failure("bot/not-found", "This Bot has no open browser")
	}
	hold := entry.legacyHold.Load()
	mine := hold != nil && hold.holder == holder
	if endpoint == "browser-frame" {
		frame, err := v.frame(ctx, entry, object{}, mine)
		if err != nil {
			return reply(nil, err)
		}
		if mine {
			entry.legacyHold.Store(&legacyBrowserHold{holder, hold.reason, entry.leaseUntil})
		}
		return team.Success(object{"mime": "image/jpeg", "data": frame["data"], "url": frame["url"], "title": frame["title"]})
	}
	if endpoint == "browser-give-back" {
		if !mine {
			return team.Failure("bot/forbidden", "This browser is not held by this client")
		}
		entry.lease = ""
		entry.legacyHold.Store(nil)
		v.r.liveChanged()
		return team.Success(true)
	}
	if entry.lease != "" && !mine {
		return team.Failure("bot/forbidden", "Another client is controlling this browser")
	}
	reason := "takeover"
	if endpoint == "browser-stop" {
		reason = "stopped"
	}
	if entry.lease == "" {
		entry.lease = uuid.NewString()
	}
	entry.leaseUntil, entry.expired = time.Now().Add(v.leaseTime), false
	entry.legacyHold.Store(&legacyBrowserHold{holder, reason, entry.leaseUntil})
	v.r.liveChanged()
	return team.Success(true)
}

// BrowserViewerAvailable reports whether this host has a Bot browser environment.
func (r *Runtime) BrowserViewerAvailable() bool {
	return r.browsers.executable != "" || r.browsers.image != ""
}

func (v *browserViews) legacyHolds() object {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out object
	now := time.Now()
	for botID, entry := range v.byBot {
		hold := entry.legacyHold.Load()
		if hold == nil || !now.Before(hold.expires) {
			continue
		}
		if out == nil {
			out = object{}
		}
		out[botID] = object{"by": "user", "reason": hold.reason, "note": legacyBrowserNote}
	}
	return out
}

func (r *Runtime) stopBrowserWork(ctx context.Context, botID, partID string) error {
	if r.engine.Running(partID) {
		if _, err := r.engine.StopChat(ctx, botID, partID); err != nil {
			return err
		}
	}
	var roomIDs []string
	r.read(func(st *teamState) {
		for _, room := range st.all("rooms") {
			if slices.Contains(strs(room["members"]), botID) {
				roomIDs = append(roomIDs, str(room["id"]))
			}
		}
	})
	for _, roomID := range roomIDs {
		r.stopMemberWork(ctx, roomID, botID)
	}
	return nil
}
