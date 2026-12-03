// Scheduling and automation on the writable host (plan step P4.4): the team's
// side of the one scheduler (internal/schedule). It delivers due reminders into
// Bot and group sessions, serves the conversation schedule endpoints
// (schedules, schedule-create, schedule-delete), the Automation page's
// godbot/dispatch actions (automation.setup.*, team-workspace.schedule*,
// automation.routine.*, automation.*), the Bots' automation tool, and moves a
// part's schedules on when its conversation does. Ported from Godbot 0.2.71
// src/host/team-runtime/core/schedules.js, src/host/team-schedules.js and
// src/host/automation-setup.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	maxScheduleTitle = 120
	setupCollection  = "automationSetupRequests"
	reportPrompt     = "Check and report what you find. Leave external systems and files unchanged."
	everyMaxMinutes  = 7 * 24 * 60
)

// newScheduler builds the one scheduler over the runtime.
func (r *Runtime) newScheduler() *schedule.Scheduler {
	runs := r.cfg.Runs
	if runs == nil {
		// Runs start on the host's work board (board_automation.go).
		runs = boardRuns{r}
	}
	// A writable host can opt in with a dedicated local listener. The frozen
	// release fixture also exercises the previous same-listener configuration.
	var sharing schedule.People
	isolated, _ := r.cfg.LookupEnv("GODBOT_TEST")
	compatibility, _ := r.cfg.LookupEnv("GODBOT_TEST_SHARE")
	if r.cfg.ShareListener != "" || (isolated == "1" && compatibility == "1") {
		sharing = newPeople(r)
	}
	return schedule.New(schedule.Config{
		People: sharing,
		Home:   r.home, Deliver: schedDeliverer{r}, Team: schedTeam{r}, Runs: runs,
		Now: r.cfg.Now, NewID: r.cfg.NewID, Warn: r.warn, GitHubAPI: r.cfg.GitHubAPI,
		AutomationListen: r.cfg.AutomationListen, ShareListener: r.cfg.ShareListener, CommitGate: r.cfg.CommitGate,
	})
}

// Scheduler is the host's scheduler (tests drive it).
func (r *Runtime) Scheduler() *schedule.Scheduler { return r.sched }

// --- delivery -----------------------------------------------------------------------

type schedDeliverer struct{ r *Runtime }

// groupRoundsRun reports that this host runs group rounds (P4.1), so a reminder
// may reach a group's own session.
func (r *Runtime) groupRoundsRun() bool { return r.rounds != nil }

func (d schedDeliverer) Deliver(ctx context.Context, sessionID, text string) (string, <-chan struct{}, error) {
	r := d.r
	if owner := (teamView{r}).Owner(sessionID); owner.Kind == turns.GroupRoom && !r.groupRoundsRun() {
		return "", nil, refusal{"bot/unavailable", "Group chats run on a later Godbot host; this one runs Bots' own chats."}
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return "", nil, err
	}
	message := turns.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)},
		Source: mustJSON(turns.Source{Kind: turns.KindSchedule})}
	if err := r.engine.Followup(ctx, sessionID, message); err != nil {
		return "", nil, err
	}
	return message.ID, r.idle(sessionID), nil
}

// idle closes when a session's Agent is next idle (or the host stops).
func (r *Runtime) idle(sessionID string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.engine.WaitIdle(r.ctx, sessionID)
	}()
	return done
}

func (d schedDeliverer) Outstanding(ctx context.Context, sessionID, messageID string) (bool, <-chan struct{}, error) {
	r := d.r
	nextStep, nextTurn, err := r.engine.Pending(ctx, sessionID)
	if err != nil {
		return false, nil, err
	}
	at := slices.IndexFunc(append(nextStep, nextTurn...), func(m turns.Message) bool { return m.ID == messageID })
	if at < 0 {
		return false, nil, nil
	}
	if !r.engine.Running(sessionID) {
		// A restored inbox does not wake an idle Agent: the same message goes to the
		// tail of the next turn, so it runs once.
		message := append(nextStep, nextTurn...)[at]
		if _, err := r.engine.Remove(ctx, sessionID, messageID); err != nil {
			return false, nil, err
		}
		if err := r.engine.Followup(ctx, sessionID, message); err != nil {
			return false, nil, err
		}
	}
	return true, r.idle(sessionID), nil
}

func (d schedDeliverer) Check(ctx context.Context, sessionID string) error {
	r := d.r
	var named bool
	r.read(func(st *teamState) { _, named = st.idx.places[sessionID] })
	if named {
		return nil
	}
	var archived int
	var parent *string
	err := r.home.Main.QueryRowContext(ctx, "SELECT archived, parent_id FROM sessions WHERE id = ?", sessionID).Scan(&archived, &parent)
	switch {
	case err != nil:
		return &schedule.InputError{Code: schedule.CodeInvalidRule, Message: "Session " + sessionID + " does not exist."}
	case archived != 0:
		return &schedule.InputError{Code: schedule.CodeInvalidRule, Message: "Session " + sessionID + " is archived."}
	case parent != nil && *parent != "":
		return &schedule.InputError{Code: "subagent_session", Message: "This Session belongs to subagent routing, which never receives reminder delivery."}
	}
	return nil
}

func (d schedDeliverer) Archived(sessionID string) bool {
	var archived int
	err := d.r.home.Main.QueryRow("SELECT archived FROM sessions WHERE id = ?", sessionID).Scan(&archived)
	return err == nil && archived != 0
}

func (d schedDeliverer) Notify(ctx context.Context, sessionID, text string) {
	r := d.r
	if !r.engine.Loaded(sessionID) {
		return
	}
	message := turns.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)},
		Source: mustJSON(turns.Source{Kind: turns.KindSchedule})}
	if err := r.engine.Inject(ctx, sessionID, message); err != nil {
		r.warn("schedule: could not notify Session %q: %s", sessionID, err)
	}
}

// --- the roster as the scheduler reads it -------------------------------------------------

type schedTeam struct{ r *Runtime }

// Member is teamMember over the live roster: a public Bot by id, or by name
// ignoring case.
func (t schedTeam) Member(address string) (string, bool) {
	var id string
	t.r.read(func(st *teamState) {
		var public []object
		for _, bot := range st.all("bots") {
			if !yes(bot["private"]) {
				public = append(public, bot)
			}
		}
		for _, bot := range public {
			if str(bot["id"]) == address {
				id = address
				return
			}
		}
		for _, bot := range public {
			if strings.EqualFold(str(bot["name"]), address) {
				id = str(bot["id"])
				return
			}
		}
	})
	return id, id != ""
}

func (t schedTeam) Lead() string {
	var lead string
	t.r.read(func(st *teamState) {
		public := map[string]bool{}
		var first string
		for _, bot := range st.all("bots") {
			if !yes(bot["private"]) {
				public[str(bot["id"])] = true
				if first == "" {
					first = str(bot["id"])
				}
			}
		}
		for _, id := range st.mainBotIDs() {
			if public[id] {
				lead = id
				return
			}
		}
		lead = first
	})
	return lead
}

func (t schedTeam) Targets() []map[string]any {
	out := []map[string]any{}
	t.r.read(func(st *teamState) {
		public := map[string]bool{}
		for _, bot := range st.all("bots") {
			if !yes(bot["private"]) {
				public[str(bot["id"])] = true
				out = append(out, map[string]any{"id": "bot/" + str(bot["id"]), "name": bot["name"]})
			}
		}
		for _, room := range st.all("rooms") {
			visible := !yes(room["private"])
			for _, member := range strs(room["members"]) {
				visible = visible && public[member]
			}
			if visible {
				out = append(out, map[string]any{"id": "room/" + str(room["id"]), "name": room["name"]})
			}
		}
	})
	return out
}

// --- conversations of a Bot's own chat (threads.js) -------------------------------------

func segmentEndsConversation(segment object) bool {
	return yes(segment["manual"]) || yes(segment["cut"]) || str(segment["fallback"]) == "manual"
}

// chatThreadSegments is threadOf: the earlier parts of the thread whose current part
// is part; ok false when part heads no thread.
func chatThreadSegments(bot object, part string) ([]object, bool) {
	if bot == nil || part == "" {
		return nil, false
	}
	if currentPart(bot) == part {
		return objects(bot["segments"]), true
	}
	for _, open := range objects(bot["openParts"]) {
		if str(open["sessionId"]) == part {
			return objects(open["segments"]), true
		}
	}
	return nil, false
}

// liveChatHead is the part one of a Bot's conversations goes on in now,
// for any of its parts; "" for a part of a closed conversation or outside the
// Bot's own chat.
func liveChatHead(bot object, part string) string {
	if bot == nil || part == "" {
		return ""
	}
	if _, ok := chatThreadSegments(bot, part); ok {
		return part
	}
	find := func(segments []object, current string) (string, bool) {
		at := slices.IndexFunc(segments, func(s object) bool { return str(s["sessionId"]) == part })
		if at < 0 {
			return "", false
		}
		for _, segment := range segments[at:] {
			if segmentEndsConversation(segment) {
				return str(segment["sessionId"]), true
			}
		}
		return current, true
	}
	head, ok := find(objects(bot["segments"]), currentPart(bot))
	if !ok {
		for _, open := range objects(bot["openParts"]) {
			if head, ok = find(objects(open["segments"]), str(open["sessionId"])); ok {
				break
			}
		}
	}
	if _, live := chatThreadSegments(bot, head); !ok || !live {
		return ""
	}
	return head
}

// conversation is one of a Bot's own conversations: named by its first part,
// going on in its head.
type chatConversation struct {
	id, head string
	parts    []string
}

func chatConversations(bot object) []chatConversation {
	if bot == nil {
		return nil
	}
	var open, archived []chatConversation
	threads := []object{bot}
	openParts := objects(bot["openParts"])
	for i := len(openParts) - 1; i >= 0; i-- {
		threads = append(threads, openParts[i])
	}
	for i, thread := range threads {
		var parts []string
		for _, segment := range objects(thread["segments"]) {
			parts = append(parts, str(segment["sessionId"]))
			if !segmentEndsConversation(segment) {
				continue
			}
			archived = append(archived, chatConversation{id: parts[0], head: str(segment["sessionId"]), parts: parts})
			parts = nil
		}
		head := str(thread["sessionId"])
		if i == 0 {
			head = currentPart(bot)
		}
		parts = append(parts, head)
		open = append(open, chatConversation{id: parts[0], head: head, parts: parts})
	}
	return append(open, archived...)
}

func chatConversationOf(bot object, part string) (chatConversation, bool) {
	if part == "" {
		return chatConversation{}, false
	}
	for _, c := range chatConversations(bot) {
		if slices.Contains(c.parts, part) {
			return c, true
		}
	}
	return chatConversation{}, false
}

// partOfOwnChat reports a part of the Bot's own chat, current or earlier.
func partOfOwnChat(bot object, part string) bool {
	if _, ok := chatThreadSegments(bot, part); ok {
		return true
	}
	for _, segment := range objects(bot["segments"]) {
		if str(segment["sessionId"]) == part {
			return true
		}
	}
	for _, open := range objects(bot["openParts"]) {
		for _, segment := range objects(open["segments"]) {
			if str(segment["sessionId"]) == part {
				return true
			}
		}
	}
	return false
}

// --- the conversation schedules endpoint (schedules.js) -----------------------------------

// scheduleOwner is whose a session is: a Bot's chat, a group's own session, or a
// Bot's session in a group; ok false outside the team.
func (r *Runtime) scheduleOwner(sessionID string) (botID, roomID string, ok bool) {
	r.read(func(st *teamState) {
		owner, found := st.idx.owners[sessionID]
		if !found {
			return
		}
		botID, roomID = owner.BotID, owner.RoomID
		if owner.Kind == turns.GroupRoom {
			botID = ""
		}
		if roomID != "" {
			ok = st.room(roomID) != nil
		} else {
			ok = st.bot(botID) != nil
		}
	})
	return botID, roomID, ok
}

// schedulesView lists the team's tasks with the Bot or group each speaks for.
func (r *Runtime) schedulesView() object {
	tasks := []any{}
	now := r.now()
	for _, task := range r.sched.Tasks.Catalog() {
		sessionID := task.SessionTarget()
		if sessionID == "" {
			continue
		}
		botID, roomID, ok := r.scheduleOwner(sessionID)
		if !ok {
			continue
		}
		entry := r.sched.Tasks.Entry(task)
		entry["sessionId"] = sessionID
		if botID != "" {
			entry["botId"] = botID
		}
		if roomID != "" {
			entry["roomId"] = roomID
		}
		state := "finished"
		switch task.Status {
		case schedule.StatusActive:
			state = "scheduled"
			if at, ok := schedule.ParseInstant(task.Record.ScheduledAt); ok && now >= at {
				state = "overdue"
			}
		case schedule.StatusPaused:
			state = "paused"
		}
		entry["state"] = state
		tasks = append(tasks, entry)
	}
	return object{"available": true, "tasks": tasks}
}

var timeOfDay = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d(:[0-5]\d)?$`)

func withSeconds(t string) string {
	if len(t) == 5 {
		return t + ":00"
	}
	return t
}

// selectorOf is the settings form's timing for schedule-create (schedules.js).
func selectorOf(when object, now int64) (schedule.Timing, error) {
	zone := str(when["timeZone"])
	if zone == "" {
		zone = "UTC"
	}
	switch str(when["kind"]) {
	case "at":
		at, ok := schedule.ParseInstant(str(when["at"]))
		if !ok {
			return schedule.Timing{}, invalid("Pick a date and time")
		}
		if at <= now {
			return schedule.Timing{}, invalid("Pick a time in the future")
		}
		return schedule.Timing{Kind: "at", At: schedule.FormatInstant(at)}, nil
	case "daily":
		if !timeOfDay.MatchString(str(when["time"])) {
			return schedule.Timing{}, invalid("Pick a time of day")
		}
		return schedule.Timing{Kind: "daily", Daily: &schedule.CalendarSpec{Time: withSeconds(str(when["time"])), TimeZone: zone}}, nil
	case "weekly":
		if !timeOfDay.MatchString(str(when["time"])) {
			return schedule.Timing{}, invalid("Pick a time of day")
		}
		seen := map[int]bool{}
		var days []int
		for _, value := range listOf(when["weekdays"]) {
			day, ok := integer(value)
			if ok && day >= 1 && day <= 7 && !seen[int(day)] {
				seen[int(day)] = true
				days = append(days, int(day))
			}
		}
		if len(days) == 0 {
			return schedule.Timing{}, invalid("Pick at least one day")
		}
		slices.Sort(days)
		return schedule.Timing{Kind: "weekly", Weekly: &schedule.CalendarSpec{Time: withSeconds(str(when["time"])), TimeZone: zone, Weekdays: days}}, nil
	case "every":
		minutes, ok := integer(when["minutes"])
		if !ok || minutes < 1 || minutes > everyMaxMinutes {
			return schedule.Timing{}, invalid("Repeat every 1 minute to 7 days")
		}
		seconds := minutes * 60
		return schedule.Timing{Kind: "every", EverySeconds: &seconds}, nil
	}
	return schedule.Timing{}, invalid("Pick when it runs")
}

// scheduleEndpoint serves schedules, schedule-create and schedule-delete.
func (r *Runtime) scheduleEndpoint(ctx context.Context, endpoint string, body object) (any, error) {
	switch endpoint {
	case "schedule-create":
		var sessionID string
		var known bool
		r.read(func(st *teamState) {
			if bot := st.bot(str(body["target"])); bot != nil {
				sessionID, known = currentPart(bot), true
			} else if room := st.room(str(body["target"])); room != nil {
				sessionID, known = roomPart(room), true
			}
		})
		if !known {
			return nil, invalid("No such Bot or group chat")
		}
		title := strings.TrimSpace(str(body["title"]))
		prompt := strings.TrimSpace(str(body["prompt"]))
		if title == "" {
			return nil, invalid("Give the task a name")
		}
		if jsLength(title) > maxScheduleTitle {
			return nil, invalid(fmt.Sprintf("Keep the name under %d characters", maxScheduleTitle))
		}
		if prompt == "" {
			return nil, invalid("Say what the Bot should do")
		}
		timing, err := selectorOf(obj(body["when"]), r.now())
		if err != nil {
			return nil, err
		}
		if _, err := r.sched.Tasks.Create(ctx, schedule.CreateRequest{Title: title, Prompt: prompt, Timing: timing, SessionID: sessionID}); err != nil {
			return nil, scheduleError(err)
		}
	case "schedule-delete":
		id, sessionID := str(body["id"]), str(body["sessionId"])
		if _, _, ok := r.scheduleOwner(sessionID); !ok {
			return nil, invalid("No such task")
		}
		task, ok := r.sched.Tasks.Get(id)
		if !ok || task.SessionTarget() != sessionID {
			return nil, invalid("No such task")
		}
		if _, err := r.sched.Tasks.Edit(ctx, schedule.EditRequest{ID: id, Delete: true}); err != nil {
			return nil, scheduleError(err)
		}
	}
	return r.schedulesView(), nil
}

func jsLength(s string) int {
	n := 0
	for _, c := range s {
		if c >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// scheduleError maps the scheduler's refusals onto team channel replies; a
// lookup miss reads as the Automation page's message (team-schedules.js checked).
func scheduleError(err error) error {
	var miss *schedule.Miss
	if errors.As(err, &miss) {
		messages := map[string]string{
			schedule.CodeNotFound:         "任务已删除，请刷新列表。",
			schedule.CodeConflict:         "任务已更改，请刷新后重新操作。",
			schedule.CodeExecutionPending: "此任务仍在执行或等待下一次允许投递的时间。",
			schedule.CodeCursorNotFound:   "这页投递记录已过期，请重新打开历史。",
		}
		if message, ok := messages[miss.Code]; ok {
			return refused(message)
		}
		return refused(miss.Code)
	}
	var input *schedule.InputError
	if errors.As(err, &input) {
		return invalid(input.Message)
	}
	var refusalErr *schedule.Refusal
	if errors.As(err, &refusalErr) {
		return refused(refusalErr.Message)
	}
	var status *schedule.StatusError
	if errors.As(err, &status) {
		return refused(status.Message)
	}
	var known refusal
	if errors.As(err, &known) {
		return err
	}
	return refused(err.Error())
}

// --- team-workspace.schedule* (team-schedules.js) -----------------------------------------

// deliverySession is where a task for a Bot or a group delivers: a group's own
// session, or the Bot conversation sessionID belongs to while it is live, else
// the Bot's current conversation. exact refuses a conversation that moved on.
func (r *Runtime) deliverySession(target, sessionID string, exact bool) (string, error) {
	var head, fallback string
	var found bool
	r.read(func(st *teamState) {
		if bot := st.bot(target); bot != nil {
			found = true
			head = liveChatHead(bot, sessionID)
			fallback = currentPart(bot)
		} else if room := st.room(target); room != nil {
			found = true
			head = roomPart(room)
		}
	})
	if !found {
		return "", refused("请选择工作区内的 Bot 或群聊。")
	}
	if exact && (head == "" || head != sessionID) {
		return "", refused("This conversation moved or closed. Reopen it and try again.")
	}
	if head == "" {
		head = fallback
	}
	return head, nil
}

// messageTiming is a message task's timing as the scheduler takes it
// (team-schedules.js timing).
func messageTiming(when object) (schedule.Timing, error) {
	switch kind := str(when["kind"]); kind {
	case "at":
		return schedule.Timing{Kind: "at", At: str(when["at"])}, nil
	case "every":
		minutes, ok := integer(when["minutes"])
		if !ok || minutes < 1 {
			return schedule.Timing{}, refused("重复间隔须为正整数分钟。")
		}
		seconds := minutes * 60
		return schedule.Timing{Kind: "every", EverySeconds: &seconds}, nil
	case "daily", "weekly":
		clock := str(when["time"])
		if regexp.MustCompile(`^\d{2}:\d{2}$`).MatchString(clock) {
			clock += ":00"
		}
		spec := &schedule.CalendarSpec{Time: clock, TimeZone: str(when["timeZone"])}
		if kind == "weekly" {
			for _, value := range listOf(when["weekdays"]) {
				day, ok := integer(value)
				if !ok {
					return schedule.Timing{}, invalid("weekly.weekdays must be ISO weekday numbers.")
				}
				spec.Weekdays = append(spec.Weekdays, int(day))
			}
			return schedule.Timing{Kind: kind, Weekly: spec}, nil
		}
		return schedule.Timing{Kind: kind, Daily: spec}, nil
	case "cron":
		return schedule.Timing{Kind: "cron", Cron: &schedule.CronSpec{Expression: str(when["expression"]), TimeZone: str(when["timeZone"])}}, nil
	case "rrule":
		return schedule.Timing{Kind: "rrule", RRule: str(when["rrule"])}, nil
	}
	return schedule.Timing{}, refused("请选择任务的执行时间。")
}

// schedulePatch is team-schedules.js patchOf.
type schedulePatch struct {
	title, prompt, session *string
	timing                 *schedule.Timing
}

func (r *Runtime) patchOf(req object) (schedulePatch, error) {
	var p schedulePatch
	if value, ok := req["title"]; ok && value != nil {
		title := strings.TrimSpace(str(value))
		if title == "" {
			return p, refused("请输入任务名称。")
		}
		p.title = &title
	}
	if value, ok := req["prompt"]; ok && value != nil {
		prompt := strings.TrimSpace(str(value))
		if prompt == "" {
			return p, refused("请输入任务指令。")
		}
		p.prompt = &prompt
	}
	if value, ok := req["target"]; ok && value != nil {
		session, err := r.deliverySession(str(value), str(req["sessionId"]), req["exactSession"] == true)
		if err != nil {
			return p, err
		}
		p.session = &session
	}
	if when := obj(req["when"]); when != nil {
		timing, err := messageTiming(when)
		if err != nil {
			return p, err
		}
		p.timing = &timing
	}
	return p, nil
}

func (r *Runtime) checkIn(id string) bool {
	var on bool
	r.read(func(st *teamState) { on = yes(obj(st.fields["scheduleCheckIns"])[id]) })
	return on
}

func (r *Runtime) setCheckIn(ctx context.Context, id string, on bool) error {
	return r.change(ctx, func(st *teamState) error {
		checkIns := st.objectField("scheduleCheckIns")
		if on {
			checkIns[id] = true
		} else {
			if _, ok := checkIns[id]; !ok {
				return nil
			}
			delete(checkIns, id)
		}
		st.touch("scheduleCheckIns")
		return nil
	})
}

// createTeamSchedule creates a message task (team-schedules.js createTeamSchedule).
func (r *Runtime) createTeamSchedule(ctx context.Context, req object) (schedule.Task, error) {
	p, err := r.patchOf(req)
	if err != nil {
		return schedule.Task{}, err
	}
	if p.title == nil || p.prompt == nil || p.session == nil || p.timing == nil {
		return schedule.Task{}, refused("请填写任务名称、指令、执行目标和时间。")
	}
	prompt := *p.prompt
	checkOnly := req["checkOnly"] == true
	if checkOnly {
		// The scheduler can deliver a task that comes due before its id is saved here.
		prompt = turns.CheckOnlyMarker + prompt
	}
	task, err := r.sched.Tasks.Create(ctx, schedule.CreateRequest{Title: *p.title, Prompt: prompt, Timing: *p.timing, SessionID: *p.session})
	if err != nil {
		return schedule.Task{}, scheduleError(err)
	}
	if checkOnly {
		if err := r.setCheckIn(ctx, task.Record.ID, true); err != nil {
			if _, derr := r.sched.Tasks.Edit(ctx, schedule.EditRequest{ID: task.Record.ID, Delete: true}); derr != nil {
				return schedule.Task{}, errMayExist{err}
			}
			return schedule.Task{}, err
		}
	}
	return task, nil
}

// errMayExist is a failed create whose task may still be stored.
type errMayExist struct{ error }

func (e errMayExist) Unwrap() error { return e.error }

// teamScheduleAction serves team-workspace.schedule*.
func (r *Runtime) teamScheduleAction(ctx context.Context, req object) (any, error) {
	action := str(req["action"])
	if action == "team-workspace.scheduleList" {
		return r.schedulesView(), nil
	}
	if action == "team-workspace.scheduleCreate" {
		if _, err := r.createTeamSchedule(ctx, req); err != nil {
			return nil, err
		}
		return r.schedulesView(), nil
	}
	// The scheduler also holds tasks of sessions outside the team.
	task, ok := r.sched.Tasks.Get(str(req["id"]))
	if ok {
		_, _, owned := r.scheduleOwner(task.SessionTarget())
		ok = owned && task.SessionTarget() == str(req["sessionId"])
	}
	if !ok {
		return nil, refused("在指定的 Bot 或群聊中找不到此任务。")
	}
	id := task.Record.ID
	if action == "team-workspace.scheduleHistory" {
		limit := 20
		if n, ok := integer(req["limit"]); ok {
			limit = int(n)
		}
		page, err := r.sched.Tasks.History(id, limit, str(req["before"]))
		if err != nil {
			return nil, scheduleError(err)
		}
		return page, nil
	}
	if action == "team-workspace.scheduleRun" {
		if _, err := r.sched.Tasks.Run(ctx, id); err != nil {
			return nil, scheduleError(err)
		}
		return r.schedulesView(), nil
	}
	expected := task.UpdatedAt
	if value, present := req["expectedUpdatedAt"]; present {
		expected = str(value)
	}
	edit := schedule.EditRequest{ID: id, ExpectedUpdatedAt: &expected}
	switch action {
	case "team-workspace.scheduleEdit":
		p, err := r.patchOf(req)
		if err != nil {
			return nil, err
		}
		edit.Patch.Title, edit.Patch.Timing = p.title, p.timing
		if p.session != nil && *p.session != task.SessionTarget() {
			edit.Patch.Target = &schedule.Target{Kind: "session", SessionID: *p.session}
		}
		if p.prompt != nil {
			prompt := *p.prompt
			if !strings.HasPrefix(prompt, turns.CheckOnlyMarker) &&
				(strings.HasPrefix(task.Record.Prompt, turns.CheckOnlyMarker) || r.checkIn(id)) {
				prompt = turns.CheckOnlyMarker + prompt
			}
			edit.Patch.Prompt = &prompt
		}
	case "team-workspace.schedulePause", "team-workspace.scheduleResume":
		active := action == "team-workspace.scheduleResume"
		edit.Patch.Active = &active
	case "team-workspace.scheduleDelete":
		edit.Delete = true
	default:
		return nil, refused("未知的计划任务操作。")
	}
	if _, err := r.sched.Tasks.Edit(ctx, edit); err != nil {
		return nil, scheduleError(err)
	}
	if edit.Delete && r.checkIn(id) {
		if err := r.setCheckIn(ctx, id, false); err != nil {
			return nil, err
		}
	}
	return r.schedulesView(), nil
}

// --- the Automation page (automation-setup.js) -----------------------------------------

func workTarget(row object) object {
	if row["workflowId"] != nil {
		return object{"kind": "workflow", "id": row["workflowId"], "name": row["workflowName"], "revision": row["workflowRevision"]}
	}
	return object{"kind": "task", "id": row["ownerId"]}
}

// messageItem is one conversation schedule as the Automation page lists it.
func (r *Runtime) messageItem(task object) object {
	var when object
	switch str(task["kind"]) {
	case "after", "at":
		when = object{"kind": "once", "at": task["scheduledAt"]}
	case "every":
		seconds, _ := integer(task["everySeconds"])
		when = object{"kind": "interval", "minutes": float64(seconds) / 60, "seconds": seconds}
	case "daily", "weekly":
		when = object{"kind": task["kind"], "time": task["time"], "timeZone": task["timeZone"]}
		if task["weekdays"] != nil {
			when["weekdays"] = task["weekdays"]
		}
	case "cron":
		when = object{"kind": "cron", "timeZone": task["timeZone"], "expression": task["expression"]}
	case "rrule":
		when = object{"kind": "rrule", "rrule": task["rrule"]}
	}
	prompt := str(task["prompt"])
	marked := strings.HasPrefix(prompt, turns.CheckOnlyMarker)
	instructions := prompt
	if marked {
		instructions = strings.TrimPrefix(prompt, turns.CheckOnlyMarker)
	}
	target := firstString(task["roomId"], task["botId"])
	item := object{"source": "message", "id": task["id"], "title": task["title"],
		"target": object{"kind": "message", "id": target}, "trigger": object{"kind": "schedule", "when": when},
		"status": task["state"], "instructions": instructions, "checkOnly": marked || r.checkIn(str(task["id"])),
		"nextAt": nil, "sessionId": task["sessionId"], "updatedAt": nil}
	if str(task["status"]) == schedule.StatusActive {
		item["nextAt"] = task["scheduledAt"]
	}
	if task["updatedAt"] != nil {
		item["updatedAt"] = task["updatedAt"]
	}
	if task["executionActive"] != nil {
		item["executionActive"] = task["executionActive"]
	}
	if task["deliveryFloorEndsAt"] != nil {
		item["deliveryFloorEndsAt"] = task["deliveryFloorEndsAt"]
	}
	return item
}

func routineItem(row object) object {
	return object{"source": "routine", "id": row["id"], "title": row["title"], "target": workTarget(row),
		"trigger": object{"kind": "schedule", "when": row["schedule"]}, "status": row["status"],
		"instructions": row["criteria"], "checkOnly": row["checkOnly"] == true,
		"revision": row["revision"], "nextAt": row["nextAt"], "issue": row["lastError"]}
}

func eventItem(source string, row object, listener string) object {
	trigger := object{"kind": source}
	if source == "webhook" {
		if listener != "" {
			trigger["url"] = listener + "/hooks/" + str(row["id"])
		}
	} else {
		trigger["repo"], trigger["eventType"] = row["repo"], row["eventType"]
	}
	status := "active"
	if row["paused"] == true {
		status = "paused"
	}
	item := object{"source": source, "id": row["id"], "title": row["label"], "target": workTarget(row), "trigger": trigger,
		"status": status, "checkOnly": row["checkOnly"] == true}
	for _, key := range []string{"issue", "lastChecked", "lastRunId"} {
		if value, ok := row[key]; ok {
			item[key] = value
		}
	}
	return item
}

// tasksOf decodes the schedules view's task list.
func tasksOf(view object) []object {
	var out []object
	for _, task := range listOf(view["tasks"]) {
		raw, _ := json.Marshal(task)
		var decoded object
		_ = json.Unmarshal(raw, &decoded)
		out = append(out, decoded)
	}
	return out
}

func (r *Runtime) setupView(ctx context.Context, scope object) (any, error) {
	view := r.schedulesView()
	if scope != nil {
		id, sessionID := strings.TrimSpace(str(scope["id"])), strings.TrimSpace(str(scope["sessionId"]))
		if id == "" {
			return nil, refused("会话对象 is required")
		}
		if sessionID == "" {
			return nil, refused("会话 ID is required")
		}
		items := []any{}
		for _, task := range tasksOf(view) {
			if firstString(task["roomId"], task["botId"]) == id && str(task["sessionId"]) == sessionID {
				items = append(items, r.messageItem(task))
			}
		}
		return object{"version": 1, "available": true, "workflows": []any{}, "items": items}, nil
	}
	items := []any{}
	for _, task := range tasksOf(view) {
		items = append(items, r.messageItem(task))
	}
	listed, err := r.sched.Routines.Owner(ctx, map[string]any{"action": "automation.routine.list"})
	if err != nil {
		return nil, err
	}
	routines := obj(listed)
	for _, row := range listOfMaps(routines["routines"]) {
		items = append(items, routineItem(row))
	}
	events, err := r.sched.API.Owner(ctx, map[string]any{"action": "automation.list"})
	if err != nil {
		return nil, err
	}
	for _, row := range listOfMaps(obj(events)["hooks"]) {
		items = append(items, eventItem("webhook", row, str(obj(events)["url"])))
	}
	for _, row := range listOfMaps(obj(events)["sources"]) {
		items = append(items, eventItem("github", row, ""))
	}
	return object{"version": 1, "available": true, "workflows": routines["workflows"], "items": items}, nil
}

func listOfMaps(value any) []object {
	var out []object
	switch list := value.(type) {
	case []map[string]any:
		out = append(out, list...)
	case []any:
		for _, item := range list {
			if m := obj(item); m != nil {
				out = append(out, m)
			}
		}
	}
	return out
}

// planAutomation reads a create request into the action that makes it.
func (r *Runtime) planAutomation(req object) (object, error) {
	target, trigger := obj(req["target"]), obj(req["trigger"])
	targetKind, triggerKind := str(target["kind"]), str(trigger["kind"])
	if !slices.Contains([]string{"message", "task", "workflow"}, targetKind) || !slices.Contains([]string{"schedule", "webhook", "github"}, triggerKind) {
		return nil, refused("请选择自动化执行对象和触发方式")
	}
	checkOnly := req["checkOnly"] == true
	workflow, message := targetKind == "workflow", targetKind == "message"
	title := strings.TrimSpace(str(req["title"]))
	if title == "" {
		return nil, refused("任务名称 is required")
	}
	if message && jsLength(title) > maxScheduleTitle {
		return nil, refused("任务名称最多 120 字")
	}
	targetID := strings.TrimSpace(str(target["id"]))
	if targetID == "" {
		label := map[bool]string{true: "工作流", false: "Bot"}[workflow]
		if message {
			label = "会话"
		}
		return nil, refused(label + " is required")
	}
	var scope object
	if conversation, ok := req["conversation"]; ok && conversation != nil {
		c := obj(conversation)
		id, sessionID := strings.TrimSpace(str(c["id"])), strings.TrimSpace(str(c["sessionId"]))
		if id == "" {
			return nil, refused("会话对象 is required")
		}
		if sessionID == "" {
			return nil, refused("会话 ID is required")
		}
		scope = object{"id": id, "sessionId": sessionID}
		if !message || triggerKind != "schedule" || id != targetID {
			return nil, refused("请选择当前会话。")
		}
	}
	description := ""
	if !workflow {
		description = strings.TrimSpace(str(req["instructions"]))
		if description == "" {
			return nil, refused(map[bool]string{true: "指令", false: "验收条件"}[message] + " is required")
		}
	}
	instructions := description
	if checkOnly {
		instructions = strings.Join(slices.DeleteFunc([]string{reportPrompt, description}, func(s string) bool { return s == "" }), "\n\n")
	}
	revision, revisionOK := integer(target["revision"])
	if workflow && (!revisionOK || revision < 1) {
		return nil, refused("请选择工作流版本")
	}
	fields := object{"ownerId": targetID, "criteria": instructions}
	if workflow {
		fields = object{"workflowId": targetID, "workflowRevision": revision}
	}
	with := func(base object) object {
		for key, value := range fields {
			base[key] = value
		}
		return base
	}
	if triggerKind == "schedule" {
		when := obj(trigger["when"])
		if message {
			switch str(when["kind"]) {
			case "once":
				when = object{"kind": "at", "at": when["at"]}
			case "interval":
				when = object{"kind": "every", "minutes": when["minutes"]}
			}
			if !slices.Contains([]string{"at", "every", "daily", "weekly", "cron", "rrule"}, str(when["kind"])) {
				return nil, refused("请选择执行时间")
			}
			plan := object{"action": "team-workspace.scheduleCreate", "title": title, "prompt": instructions, "target": targetID,
				"when": when, "checkOnly": checkOnly}
			if scope != nil {
				plan["sessionId"], plan["exactSession"] = scope["sessionId"], true
			} else if session := str(target["sessionId"]); session != "" {
				plan["sessionId"] = session
			}
			return plan, nil
		}
		timing, err := schedule.NormalizeRoutineTiming(when)
		if err != nil {
			return nil, refused(err.Error())
		}
		kind := "member"
		if workflow {
			kind = "workflow"
		}
		return with(object{"action": "automation.routine.create", "title": title, "schedule": timing, "target": kind, "checkOnly": checkOnly}), nil
	}
	if message {
		return nil, refused("事件触发器可派工或运行已保存的工作流")
	}
	if triggerKind == "webhook" {
		return with(object{"action": "automation.hook", "title": title, "label": title, "checkOnly": checkOnly}), nil
	}
	return with(object{"action": "automation.githubCreate", "title": title, "label": title, "repo": trigger["repo"],
		"eventType": trigger["eventType"], "includeLatest": trigger["includeLatest"] == true, "checkOnly": checkOnly}), nil
}

var setupRequestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,120}$`)

// setupCreates are the creates in progress by request id.
type setupCreates struct {
	mu   sync.Mutex
	work map[string]*setupCreate
}

type setupCreate struct {
	fingerprint string
	done        chan struct{}
	result      object
	err         error
}

// createOnce makes one automation per request id: a repeat answers the first
// result, a different plan under the same id is refused.
func (r *Runtime) createOnce(ctx context.Context, req object) (any, error) {
	requestID := str(req["requestId"])
	if !setupRequestID.MatchString(requestID) {
		return nil, refused("请提供稳定的创建请求 ID")
	}
	plan, err := r.planAutomation(req)
	if err != nil {
		return nil, err
	}
	id := schedule.TeamID + "/" + requestID
	routine := str(plan["action"]) == "automation.routine.create"
	sum := sha256.Sum256([]byte(canonical(plan)))
	fingerprint := hex.EncodeToString(sum[:])
	r.creates.mu.Lock()
	if r.creates.work == nil {
		r.creates.work = map[string]*setupCreate{}
	}
	if running, ok := r.creates.work[id]; ok {
		r.creates.mu.Unlock()
		if running.fingerprint != fingerprint {
			return nil, refused("此请求 ID 已用于另一项自动化")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-running.done:
			return running.result, running.err
		}
	}
	raw, found, err := r.home.ReadRecord(ctx, setupCollection, id)
	if err != nil {
		r.creates.mu.Unlock()
		return nil, err
	}
	if found {
		var same struct {
			Fingerprint   string `json:"fingerprint"`
			Result        object `json:"result"`
			AtomicRoutine bool   `json:"atomicRoutine"`
		}
		_ = json.Unmarshal(raw, &same)
		if same.Fingerprint != fingerprint {
			r.creates.mu.Unlock()
			return nil, refused("此请求 ID 已用于另一项自动化")
		}
		if same.Result != nil {
			r.creates.mu.Unlock()
			same.Result["replayed"] = true
			return same.Result, nil
		}
		// New routines store their own receipt with the task. Re-entering
		// the scheduler safely completes either side of an interrupted create.
		// Older reservations can be resumed if the scheduler wrote a receipt.
		canRetry := same.AtomicRoutine
		if !canRetry && routine {
			canRetry, err = r.sched.Routines.HasReceipt(ctx, requestID)
			if err != nil {
				r.creates.mu.Unlock()
				return nil, err
			}
		}
		if !canRetry {
			r.creates.mu.Unlock()
			return nil, refused("上次创建的结果待核对，请查看自动化列表")
		}
	}
	work := &setupCreate{fingerprint: fingerprint, done: make(chan struct{})}
	r.creates.work[id] = work
	r.creates.mu.Unlock()
	defer func() {
		r.creates.mu.Lock()
		delete(r.creates.work, id)
		r.creates.mu.Unlock()
		close(work.done)
	}()
	put := func(doc object) error {
		data, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		return r.home.Write(ctx, func(w *store.WriteTx) error { return w.PutRecord(setupCollection, id, data) })
	}
	if !found {
		reservation := object{"id": id, "fingerprint": fingerprint}
		if routine {
			reservation["atomicRoutine"] = true
		}
		if err := put(reservation); err != nil {
			work.err = err
			return nil, err
		}
	}
	result, err := r.createPlanned(ctx, plan, requestID)
	if err != nil {
		var mayExist errMayExist
		if !found && !errors.As(err, &mayExist) {
			_ = r.home.Write(context.WithoutCancel(ctx), func(w *store.WriteTx) error { return w.DeleteRecord(setupCollection, id) })
		}
		work.err = err
		return nil, err
	}
	public := object{}
	for key, value := range result {
		if key != "secret" {
			public[key] = value
		}
	}
	if err := put(object{"id": id, "fingerprint": fingerprint, "result": public}); err != nil {
		r.warn("godbot: the automation create receipt %s was not saved: %s", id, err)
	}
	work.result = result
	return result, nil
}

// canonical is JSON with sorted keys, for fingerprints.
func canonical(value any) string {
	raw, _ := json.Marshal(value)
	var decoded any
	_ = json.Unmarshal(raw, &decoded)
	out, _ := json.Marshal(decoded)
	return string(out)
}

func (r *Runtime) createPlanned(ctx context.Context, plan object, requestID string) (object, error) {
	req := object{"teamId": schedule.TeamID, "requestId": requestID}
	for key, value := range plan {
		req[key] = value
	}
	var id, url, secret string
	var mode string
	switch str(plan["action"]) {
	case "team-workspace.scheduleCreate":
		mode = "messages"
		task, err := r.createTeamSchedule(ctx, req)
		if err != nil {
			return nil, err
		}
		id = task.Record.ID
	case "automation.routine.create":
		mode = "routines"
		result, err := r.sched.Routines.Owner(ctx, req)
		if err != nil {
			return nil, scheduleError(err)
		}
		id = str(obj(result)["id"])
	default:
		mode = "events"
		result, err := r.sched.API.Owner(ctx, req)
		if err != nil {
			return nil, scheduleError(err)
		}
		id, url, secret = str(obj(result)["id"]), str(obj(result)["url"]), str(obj(result)["secret"])
	}
	out := object{"version": 1, "mode": mode, "id": id}
	if url != "" {
		out["url"] = url
	}
	if secret != "" {
		out["secret"] = secret
	}
	return out, nil
}

// setupChange serves automation.setup.change.
func (r *Runtime) setupChange(ctx context.Context, req object) (any, error) {
	source, operation, id := str(req["source"]), str(req["operation"]), str(req["id"])
	if !slices.Contains([]string{"update", "run", "pause", "resume", "delete", "poll"}, operation) {
		return nil, refused("未知自动化操作。")
	}
	if source == "message" && operation != "poll" {
		actions := map[string]string{"update": "Edit", "run": "Run", "pause": "Pause", "resume": "Resume", "delete": "Delete"}
		call := object{"action": "team-workspace.schedule" + actions[operation], "id": id, "sessionId": req["sessionId"]}
		if value, ok := req["updatedAt"]; ok {
			call["expectedUpdatedAt"] = value
		}
		if operation == "update" {
			call["title"], call["prompt"] = req["title"], req["instructions"]
			if target := obj(req["target"]); target != nil {
				call["target"] = target["id"]
			}
			if when := obj(req["when"]); when != nil {
				switch str(when["kind"]) {
				case "once":
					when = object{"kind": "at", "at": when["at"]}
				case "interval":
					when = object{"kind": "every", "minutes": when["minutes"]}
				}
				if !slices.Contains([]string{"at", "every", "daily", "weekly", "cron", "rrule"}, str(when["kind"])) {
					return nil, refused("请选择执行时间")
				}
				call["when"] = when
			}
		}
		return r.teamScheduleAction(ctx, call)
	}
	if source == "routine" && operation != "poll" {
		call := map[string]any{"action": "automation.routine." + operation, "teamId": schedule.TeamID, "id": id,
			"revision": req["revision"], "requestId": req["requestId"]}
		if operation == "update" {
			call["title"], call["criteria"], call["schedule"] = req["title"], req["instructions"], req["when"]
			target := obj(req["target"])
			switch str(target["kind"]) {
			case "workflow":
				call["target"], call["workflowId"], call["workflowRevision"] = "workflow", target["id"], target["revision"]
			case "task":
				call["target"], call["ownerId"] = "member", target["id"]
			default:
				return nil, refused("请选择派工对象或工作流。")
			}
		}
		result, err := r.sched.Routines.Owner(ctx, call)
		return result, scheduleErrorOrNil(err)
	}
	if source == "github" && operation == "poll" {
		result, err := r.sched.API.Owner(ctx, map[string]any{"action": "automation.githubPoll", "teamId": schedule.TeamID, "id": id})
		return result, scheduleErrorOrNil(err)
	}
	if (source == "github" || source == "webhook") && (operation == "pause" || operation == "resume") {
		action := "automation.pauseHook"
		if source == "github" {
			action = "automation.githubPause"
		}
		result, err := r.sched.API.Owner(ctx, map[string]any{"action": action, "teamId": schedule.TeamID, "id": id, "paused": operation == "pause"})
		return result, scheduleErrorOrNil(err)
	}
	return nil, refused("此自动化不支持这个操作。")
}

func scheduleErrorOrNil(err error) error {
	if err == nil {
		return nil
	}
	return scheduleError(err)
}

// setupHistory serves automation.setup.history.
func (r *Runtime) setupHistory(ctx context.Context, req object) (any, error) {
	switch str(req["source"]) {
	case "routine":
		result, err := r.sched.Routines.Owner(ctx, map[string]any{"action": "automation.routine.history", "teamId": schedule.TeamID, "id": req["id"]})
		return result, scheduleErrorOrNil(err)
	case "message":
	default:
		return nil, refused("无法读取此自动化的运行记录。")
	}
	value, err := r.teamScheduleAction(ctx, object{"action": "team-workspace.scheduleHistory", "id": req["id"],
		"sessionId": req["sessionId"], "before": req["before"]})
	if err != nil {
		return nil, err
	}
	page := value.(schedule.HistoryPage)
	items := []any{}
	for _, row := range page.Records {
		prompt := str(row["prompt"])
		item := object{"id": row["messageId"], "at": row["deliveredAt"], "state": "delivered", "sessionId": row["targetSessionId"]}
		if _, ok := row["prompt"]; ok {
			item["prompt"] = strings.TrimPrefix(prompt, turns.CheckOnlyMarker)
		}
		items = append(items, item)
	}
	out := object{"items": items, "earlierRecordsUnavailable": page.EarlierRecordsUnavailable, "earlierRecordsPruned": page.EarlierRecordsPruned}
	if page.NextBefore != "" {
		out["nextBefore"] = page.NextBefore
	}
	return out, nil
}

// --- godbot/dispatch ---------------------------------------------------------------------

// automationDispatch serves the Automation page's actions; handled false leaves
// an action to the other pages.
func (r *Runtime) automationDispatch(ctx context.Context, req object) (any, bool, error) {
	action := str(req["action"])
	switch {
	case action == "team-workspace.management":
		value, err := r.botTaskWorkspace(ctx)
		return value, true, err
	case strings.HasPrefix(action, "team-workspace.schedule"):
		value, err := r.teamScheduleAction(ctx, req)
		return value, true, err
	case !strings.HasPrefix(action, "automation."):
		return nil, false, nil
	}
	if team := req["teamId"]; team != nil && str(team) != schedule.TeamID {
		return nil, true, refused("请选择当前 Bot 团队。")
	}
	scoped := map[string]any{}
	for key, value := range req {
		scoped[key] = value
	}
	scoped["teamId"] = schedule.TeamID
	switch {
	case action == "automation.setup.view":
		value, err := r.setupView(ctx, obj(req["conversation"]))
		return value, true, err
	case action == "automation.setup.create":
		value, err := r.createOnce(ctx, scoped)
		return value, true, err
	case action == "automation.setup.change":
		value, err := r.setupChange(ctx, scoped)
		return value, true, err
	case action == "automation.setup.history":
		value, err := r.setupHistory(ctx, scoped)
		return value, true, err
	case strings.HasPrefix(action, "automation.setup."):
		return nil, true, refused("未知自动化设置操作")
	case strings.HasPrefix(action, "automation.routine."):
		value, err := r.sched.Routines.Owner(ctx, scoped)
		return value, true, scheduleErrorOrNil(err)
	}
	value, err := r.sched.API.Owner(ctx, scoped)
	return value, true, scheduleErrorOrNil(err)
}

// botTaskWorkspace is the task board's view of the one Bot team
// (bot-task-workspace.js botWorkspaceSnapshot): its public Bots, the groups all
// of whose members they are, and the stored tasks and messages. The Automation
// page's CI credentials live on that board. Assigning and reviewing tasks is the
// work board step's (P4.3).
func (r *Runtime) botTaskWorkspace(ctx context.Context) (object, error) {
	bots := []any{}
	rooms := []any{}
	var lead any
	r.read(func(st *teamState) {
		public := map[string]bool{}
		for _, bot := range st.all("bots") {
			if yes(bot["private"]) {
				continue
			}
			id := str(bot["id"])
			public[id] = true
			member := object{"id": id, "teamId": schedule.TeamID, "name": bot["name"], "role": firstString(bot["role"]),
				"model": firstString(bot["model"], bot["appliedModel"]), "sessionId": currentPart(bot),
				"cwd": bot["workDir"], "accountProfileId": nil}
			if profile, ok := bot["accountProfileId"]; ok {
				member["accountProfileId"] = profile
			}
			bots = append(bots, member)
		}
		for _, id := range st.mainBotIDs() {
			if public[id] {
				lead = id
				break
			}
		}
		if lead == nil && len(bots) > 0 {
			lead = bots[0].(object)["id"]
		}
		for _, room := range st.all("rooms") {
			visible := !yes(room["private"])
			for _, member := range strs(room["members"]) {
				visible = visible && public[member]
			}
			if visible {
				rooms = append(rooms, object{"id": room["id"], "name": room["name"], "members": room["members"]})
			}
		}
	})
	records := func(collection string) ([]any, error) {
		rows, err := r.home.ReadRecords(ctx, collection)
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, row := range rows {
			var doc object
			if json.Unmarshal(row.Data, &doc) == nil && str(doc["teamId"]) == schedule.TeamID {
				doc["seq"] = row.Seq
				out = append(out, doc)
			}
		}
		return out, nil
	}
	tasks, err := records("tasks")
	if err != nil {
		return nil, err
	}
	messages, err := records("messages")
	if err != nil {
		return nil, err
	}
	workspace := object{"id": schedule.TeamID, "name": "Bot 团队", "leadId": lead, "stopped": false}
	return object{"workspace": workspace, "teamId": schedule.TeamID, "mainBotId": lead, "readOnly": false,
		"bots": bots, "rooms": rooms, "tasks": tasks, "messages": messages}, nil
}

// --- moving a part's schedules on ----------------------------------------------------------

// moveSchedules hands the tasks of a part that moved on to the part its thread
// goes on in, then stops what is left there, before the part is archived
// (parts.js moveSchedules and archiveSession's stop).
func (r *Runtime) moveSchedules(ctx context.Context, part string) error {
	if r.sched == nil {
		return nil
	}
	var next string
	r.read(func(st *teamState) { next = st.threadCurrent(part) })
	if next != "" && next != part {
		if err := r.sched.Tasks.Retarget(ctx, part, next); err != nil {
			return err
		}
	}
	return r.sched.Tasks.StopSession(ctx, part)
}

// --- the Bots' automation tool (schedules.js) --------------------------------------------

var automationActions = []string{"create", "list", "update", "pause", "resume", "run", "delete"}

const (
	otherChatRefusal = "This automation belongs to another chat. A Bot sees and changes only the automations of its own chat."
	weekdayNames     = "Mon Tue Wed Thu Fri Sat Sun"
)

func toolInvalid(message string) error {
	return &agent.ToolError{Name: "Error", Code: "bot/invalid", Message: message}
}

// hostZone is this computer's IANA zone.
func hostZone() string {
	if zone := os.Getenv("TZ"); zone != "" {
		if _, err := time.LoadLocation(zone); err == nil {
			return zone
		}
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if _, zone, ok := strings.Cut(filepath.ToSlash(target), "zoneinfo/"); ok {
			if _, err := time.LoadLocation(zone); err == nil {
				return zone
			}
		}
	}
	return "UTC"
}

// localTime is a time the way the user reads it on this computer.
func localTime(iso string) string {
	at, ok := schedule.ParseInstant(iso)
	if !ok {
		return iso
	}
	zone := hostZone()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		loc, zone = time.UTC, "UTC"
	}
	return time.UnixMilli(at).In(loc).Format("2006-01-02 15:04") + " " + zone
}

func timingText(when object) string {
	switch str(when["kind"]) {
	case "once":
		return "once at " + localTime(str(when["at"]))
	case "interval":
		minutes, _ := integer(when["minutes"])
		if minutes%60 == 0 {
			hours := minutes / 60
			if minutes == 60 {
				return "every 1 hour"
			}
			return fmt.Sprintf("every %d hours", hours)
		}
		return fmt.Sprintf("every %d minutes", minutes)
	case "daily":
		return "daily at " + str(when["time"]) + " " + str(when["timeZone"])
	case "weekly":
		names := strings.Fields(weekdayNames)
		var days []string
		for _, value := range listOf(when["weekdays"]) {
			day, _ := integer(value)
			if day >= 1 && day <= 7 {
				days = append(days, names[day-1])
			} else {
				days = append(days, fmt.Sprint(value))
			}
		}
		return strings.Join(days, ", ") + " at " + str(when["time"]) + " " + str(when["timeZone"])
	case "cron":
		return `cron "` + str(when["expression"]) + `" ` + str(when["timeZone"])
	case "rrule":
		return "rrule " + str(when["rrule"])
	}
	return "on its own timing"
}

// automationLine is one automation as a list line.
func automationLine(item object, where string) string {
	next := "no next run"
	if at := str(item["nextAt"]); at != "" {
		next = "next " + localTime(at)
	}
	line := fmt.Sprintf(`- %s · "%s" · %s · %s · %s`, str(item["id"]), str(item["title"]),
		timingText(obj(obj(item["trigger"])["when"])), str(item["status"]), next)
	if yes(item["checkOnly"]) {
		line += " · check only"
	}
	if where != "" {
		line += " · " + where
	}
	return line
}

func toolZone(value any) (string, error) {
	zone := strings.TrimSpace(fmt.Sprint(value))
	if value == nil || zone == "" {
		return hostZone(), nil
	}
	if _, err := schedule.LoadZone(zone); err != nil {
		return "", toolInvalid("time_zone " + zone + " is not an IANA time zone such as Asia/Shanghai")
	}
	return zone, nil
}

// toolWhen is the one timing a create or update names (schedules.js whenOf).
func (r *Runtime) toolWhen(args object, required bool) (object, error) {
	present := func(key string) bool {
		value, ok := args[key]
		return ok && value != nil && value != ""
	}
	var given []string
	for _, key := range []string{"every_minutes", "at", "time", "cron"} {
		if present(key) {
			given = append(given, key)
		}
	}
	var days []any
	if raw, ok := args["weekdays"]; ok && raw != nil {
		if list, ok := raw.([]any); ok {
			days = list
		} else {
			days = []any{raw}
		}
	}
	if len(given) == 0 {
		if len(days) > 0 {
			return nil, toolInvalid("weekdays go with time")
		}
		if required {
			return nil, toolInvalid("Say when it runs: every_minutes, at, time (with weekdays for chosen days), or cron")
		}
		return nil, nil
	}
	if len(given) > 1 {
		return nil, toolInvalid("Give one timing, not " + strings.Join(given, " and "))
	}
	if len(days) > 0 && given[0] != "time" {
		return nil, toolInvalid("weekdays go with time")
	}
	switch given[0] {
	case "every_minutes":
		minutes, ok := integer(args["every_minutes"])
		if !ok || minutes < 1 || minutes > everyMaxMinutes {
			return nil, toolInvalid(fmt.Sprintf("every_minutes is a whole number from 1 to %d", everyMaxMinutes))
		}
		return object{"kind": "every", "minutes": minutes}, nil
	case "at":
		at, ok := schedule.ParseInstant(fmt.Sprint(args["at"]))
		if !ok {
			return nil, toolInvalid("at is a date and time such as 2026-11-29T09:00:00+08:00")
		}
		if at <= r.now() {
			return nil, toolInvalid("at must be in the future")
		}
		return object{"kind": "at", "at": schedule.FormatInstant(at)}, nil
	case "time":
		clock := strings.TrimSpace(fmt.Sprint(args["time"]))
		if !timeOfDay.MatchString(clock) {
			return nil, toolInvalid("time is HH:MM in 24-hour form")
		}
		zone, err := toolZone(args["time_zone"])
		if err != nil {
			return nil, err
		}
		if len(days) == 0 {
			return object{"kind": "daily", "time": clock, "timeZone": zone}, nil
		}
		seen := map[int64]bool{}
		var weekdays []any
		for _, value := range days {
			day, ok := integer(value)
			if !ok || day < 1 || day > 7 {
				return nil, toolInvalid("weekdays are numbers from 1 (Monday) to 7 (Sunday)")
			}
			if !seen[day] {
				seen[day] = true
				weekdays = append(weekdays, day)
			}
		}
		slices.SortFunc(weekdays, func(a, b any) int { return int(a.(int64) - b.(int64)) })
		return object{"kind": "weekly", "time": clock, "timeZone": zone, "weekdays": weekdays}, nil
	}
	expression := strings.TrimSpace(fmt.Sprint(args["cron"]))
	if len(strings.Fields(expression)) != 5 {
		return nil, toolInvalid(`cron is a 5-field expression such as "7 * * * *"`)
	}
	zone, err := toolZone(args["time_zone"])
	if err != nil {
		return nil, err
	}
	return object{"kind": "cron", "expression": expression, "timeZone": zone}, nil
}

// requestIDOf keys a create by its tool call, so a retried call makes one.
func requestIDOf(callID string) string {
	id := regexp.MustCompile(`[^a-zA-Z0-9_-]`).ReplaceAllString(callID, "_")
	if len(id) > 120 {
		id = id[len(id)-120:]
	}
	return id
}

// automationTool is the automation team tool.
func (r *Runtime) automationTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args object
	_ = json.Unmarshal(call.Arguments, &args)
	if args == nil {
		args = object{}
	}
	botID := r.botOfSession(call.SessionID)
	var bot object
	r.read(func(st *teamState) {
		if b := st.bot(botID); b != nil {
			raw, _ := json.Marshal(b)
			_ = json.Unmarshal(raw, &bot)
		}
	})
	if bot == nil {
		return agent.TextResult("Only Bots on the team can use automation."), nil
	}
	action := str(args["action"])
	if !slices.Contains(automationActions, action) {
		return agent.ToolResult{}, toolInvalid("action is one of " + strings.Join(automationActions, ", "))
	}
	view := func() ([]object, error) {
		value, err := r.setupView(ctx, nil)
		if err != nil {
			return nil, err
		}
		return listOfMaps(obj(value)["items"]), nil
	}
	own := func(item object) bool {
		target := obj(item["target"])
		return str(item["source"]) == "message" && str(target["kind"]) == "message" && str(target["id"]) == botID
	}
	here, hereOK := chatConversationOf(bot, call.SessionID)
	whereOf := func(item object) string {
		c, ok := chatConversationOf(bot, str(item["sessionId"]))
		if !ok {
			return ""
		}
		if hereOK && c.id == here.id {
			return "runs in this conversation"
		}
		return "runs in conversation " + c.id
	}
	toolError := func(err error) (agent.ToolResult, error) {
		var te *agent.ToolError
		if errors.As(err, &te) {
			return agent.ToolResult{}, te
		}
		var known refusal
		if errors.As(err, &known) {
			return agent.ToolResult{}, toolInvalid(known.message)
		}
		return agent.ToolResult{}, toolInvalid(err.Error())
	}
	switch action {
	case "list":
		items, err := view()
		if err != nil {
			return toolError(err)
		}
		lines := []string{"Your automations:"}
		for _, item := range items {
			if own(item) {
				lines = append(lines, automationLine(item, whereOf(item)))
			}
		}
		if len(lines) == 1 {
			return agent.TextResult("You have no automations."), nil
		}
		return agent.TextResult(strings.Join(lines, "\n")), nil
	case "create":
		title := strings.TrimSpace(fmt.Sprint(valueOr(args["title"], "")))
		instructions := strings.TrimSpace(fmt.Sprint(valueOr(args["instructions"], "")))
		if title == "" {
			return toolError(toolInvalid("Give the automation a title"))
		}
		if jsLength(title) > maxScheduleTitle {
			return toolError(toolInvalid(fmt.Sprintf("Keep the title under %d characters", maxScheduleTitle)))
		}
		if instructions == "" {
			return toolError(toolInvalid("Say in instructions what to do each time"))
		}
		when, err := r.toolWhen(args, true)
		if err != nil {
			return toolError(err)
		}
		target := object{"kind": "message", "id": botID}
		if partOfOwnChat(bot, call.SessionID) {
			target["sessionId"] = call.SessionID
		}
		requestID := requestIDOf(call.CallID)
		if requestID == "" {
			requestID = r.cfg.NewID()
		}
		created, err := r.createOnce(ctx, object{"teamId": schedule.TeamID, "requestId": requestID, "target": target,
			"trigger": object{"kind": "schedule", "when": when}, "title": title, "instructions": instructions,
			"checkOnly": args["check_only"] == true})
		if err != nil {
			return toolError(err)
		}
		id := str(obj(created)["id"])
		items, err := view()
		if err != nil {
			return toolError(err)
		}
		var item object
		for _, entry := range items {
			if own(entry) && str(entry["id"]) == id {
				item = entry
			}
		}
		line, where := id, ""
		if item != nil {
			line, where = strings.TrimPrefix(automationLine(item, ""), "- "), whereOf(item)
		}
		runs := "It runs in your own chat"
		if where == "runs in this conversation" {
			runs = "It runs in this conversation"
		}
		return agent.TextResult("Created: " + line + ". " + runs + "; the user sees it under Automation."), nil
	}
	id := strings.TrimSpace(fmt.Sprint(valueOr(args["id"], "")))
	if id == "" {
		return toolError(toolInvalid(action + " takes the id of one of your automations; list shows them"))
	}
	items, err := view()
	if err != nil {
		return toolError(err)
	}
	var item object
	for _, entry := range items {
		if str(entry["source"]) == "message" && str(entry["id"]) == id {
			item = entry
		}
	}
	if item == nil {
		return toolError(toolInvalid("No automation " + id + ". list shows yours."))
	}
	if !own(item) {
		return toolError(toolInvalid(otherChatRefusal))
	}
	change := object{"action": "automation.setup.change", "source": "message", "operation": action, "id": id,
		"sessionId": item["sessionId"], "updatedAt": item["updatedAt"]}
	if action == "update" {
		when, err := r.toolWhen(args, false)
		if err != nil {
			return toolError(err)
		}
		_, hasTitle := args["title"]
		_, hasInstructions := args["instructions"]
		if !hasTitle && !hasInstructions && when == nil {
			return toolError(toolInvalid("update takes a new title, instructions or timing"))
		}
		if hasTitle {
			title := strings.TrimSpace(fmt.Sprint(args["title"]))
			if title == "" || jsLength(title) > maxScheduleTitle {
				return toolError(toolInvalid(fmt.Sprintf("Keep the title between 1 and %d characters", maxScheduleTitle)))
			}
			change["title"] = title
		}
		if hasInstructions {
			instructions := strings.TrimSpace(fmt.Sprint(args["instructions"]))
			if instructions == "" {
				return toolError(toolInvalid("instructions cannot be empty"))
			}
			change["instructions"] = instructions
		}
		if when != nil {
			change["when"] = when
		}
	}
	if _, err := r.setupChange(ctx, change); err != nil {
		return toolError(err)
	}
	if action == "delete" {
		return agent.TextResult("Deleted " + id + "."), nil
	}
	items, err = view()
	if err != nil {
		return toolError(err)
	}
	line := id
	for _, entry := range items {
		if own(entry) && str(entry["id"]) == id {
			line = strings.TrimPrefix(automationLine(entry, whereOf(entry)), "- ")
		}
	}
	done := map[string]string{"update": "Updated", "pause": "Paused", "resume": "Resumed", "run": "Started a run of"}[action]
	return agent.TextResult(done + ": " + line + "."), nil
}

func valueOr(value, fallback any) any {
	if value == nil {
		return fallback
	}
	return value
}
