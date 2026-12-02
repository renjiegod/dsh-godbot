// Timing records of conversation schedules: the seven kinds of the dsh schedule
// service (after, at, every, daily, weekly, cron, rrule), their creation with a
// strictly future committed occurrence, edits that keep an unchanged rule's
// occurrence, and latest-only catch-up. Adapted from @deepseek-ai/dsh-schedule
// 0.2.2-rc.5 src/domain.ts and src/update.ts (MIT, Copyright (c) 2026 DeepSeek).
// See THIRD_PARTY_NOTICES.

package schedule

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/teambition/rrule-go"
)

// Input error codes (dsh ScheduleInputErrorCode).
const (
	CodeInvalidPrompt  = "invalid_prompt"
	CodeInvalidRule    = "invalid_rule"
	CodeInvalidZone    = "invalid_time_zone"
	CodeNotFuture      = "not_future"
	CodeOutOfRange     = "time_out_of_range"
	CodeFrequencyHigh  = "frequency_too_high"
	CodeInvalidTitle   = "invalid_rule"
	minEverySeconds    = 60
	maxTitleLength     = 120
	maxSafeInteger     = 1<<53 - 1
	maxEveryMillis     = maxSafeInteger
	minDeliveryFloorMs = minEverySeconds * 1000
)

// InputError is a refused schedule request (dsh ScheduleInputError).
type InputError struct {
	Code    string
	Message string
}

func (e *InputError) Error() string { return e.Message }

func inputErr(code, format string, args ...any) error {
	return &InputError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Record is a task's timing record as dsh stores it: the common fields and
// exactly the fields of its kind.
type Record struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Prompt       string `json:"prompt"`
	AfterSeconds int64  `json:"afterSeconds,omitempty"`
	EverySeconds int64  `json:"everySeconds,omitempty"`
	Expression   string `json:"expression,omitempty"`
	Time         string `json:"time,omitempty"`
	TimeZone     string `json:"timeZone,omitempty"`
	Weekdays     []int  `json:"weekdays,omitempty"`
	RRule        string `json:"rrule,omitempty"`
	ScheduledAt  string `json:"scheduledAt"`
}

// Recurring reports a rule with more than one occurrence.
func (r Record) Recurring() bool {
	switch r.Kind {
	case "every", "daily", "weekly", "cron", "rrule":
		return true
	}
	return false
}

// Timing is a typed timing selector (dsh ScheduleTiming): kind and the payload
// named after it.
type Timing struct {
	Kind         string        `json:"kind"`
	AfterSeconds *int64        `json:"after_seconds,omitempty"`
	At           string        `json:"at,omitempty"`
	EverySeconds *int64        `json:"every_seconds,omitempty"`
	Daily        *CalendarSpec `json:"daily,omitempty"`
	Weekly       *CalendarSpec `json:"weekly,omitempty"`
	Cron         *CronSpec     `json:"cron,omitempty"`
	RRule        string        `json:"rrule,omitempty"`
}

// CalendarSpec is a daily or weekly selector.
type CalendarSpec struct {
	Time     string `json:"time"`
	TimeZone string `json:"time_zone"`
	Weekdays []int  `json:"weekdays,omitempty"`
}

// CronSpec is a cron selector.
type CronSpec struct {
	Expression string `json:"expression"`
	TimeZone   string `json:"time_zone"`
}

// TitleOf trims and checks a task name: required, at most 120 characters.
func TitleOf(title string) (string, error) {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return "", inputErr(CodeInvalidTitle, "title is required and must be non-empty after trimming.")
	}
	if len(utf16.Encode([]rune(trimmed))) > maxTitleLength {
		return "", inputErr(CodeInvalidTitle, "title must be at most %d characters.", maxTitleLength)
	}
	return trimmed, nil
}

func promptOf(prompt string) (string, error) {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return "", inputErr(CodeInvalidPrompt, "prompt must be non-empty after trimming.")
	}
	return trimmed, nil
}

func futureInstant(target, now int64) (string, error) {
	if !representable(target) {
		return "", inputErr(CodeOutOfRange, "The scheduled time is outside the supported range.")
	}
	if target <= now {
		return "", inputErr(CodeNotFuture, "The scheduled time must be in the future.")
	}
	return FormatInstant(target), nil
}

func zoneOf(name string) (*time.Location, error) {
	loc, err := LoadZone(name)
	if err != nil {
		return nil, inputErr(CodeInvalidZone, "time_zone %s is not UTC or an IANA Area/Location zone.", name)
	}
	return loc, nil
}

func normalizeWeekdays(days []int) ([]int, error) {
	if len(days) == 0 {
		return nil, inputErr(CodeInvalidRule, "weekly.weekdays must be a non-empty array of ISO weekday numbers.")
	}
	seen := map[int]bool{}
	for _, d := range days {
		if d < 1 || d > 7 {
			return nil, inputErr(CodeInvalidRule, "Each weekly.weekdays entry must be an integer from 1 (Monday) through 7 (Sunday).")
		}
		if seen[d] {
			return nil, inputErr(CodeInvalidRule, "weekly.weekdays must not repeat weekday %d.", d)
		}
		seen[d] = true
	}
	out := slices.Clone(days)
	slices.Sort(out)
	return out, nil
}

func calendarOf(kind string, spec *CalendarSpec) (clock, string, *time.Location, []int, error) {
	if spec == nil {
		return 0, "", nil, nil, inputErr(CodeInvalidRule, "%s must contain time and time_zone.", kind)
	}
	c, ok := parseClock(spec.Time)
	if !ok {
		return 0, "", nil, nil, inputErr(CodeInvalidRule, "%s.time must use HH:mm:ss with optional 1-3 fractional digits, without leap seconds or 24:00.", kind)
	}
	loc, err := zoneOf(spec.TimeZone)
	if err != nil {
		return 0, "", nil, nil, err
	}
	var days []int
	if kind == "weekly" {
		if days, err = normalizeWeekdays(spec.Weekdays); err != nil {
			return 0, "", nil, nil, err
		}
	} else if spec.Weekdays != nil {
		return 0, "", nil, nil, inputErr(CodeInvalidRule, "daily must contain exactly time and time_zone.")
	}
	return c, spec.TimeZone, loc, days, nil
}

// selector checks that a timing carries exactly its kind's payload.
func (t Timing) selector() error {
	present := map[string]bool{"after": t.AfterSeconds != nil, "at": t.At != "", "every": t.EverySeconds != nil,
		"daily": t.Daily != nil, "weekly": t.Weekly != nil, "cron": t.Cron != nil, "rrule": t.RRule != ""}
	if _, known := present[t.Kind]; !known {
		return inputErr(CodeInvalidRule, "timing must contain exactly kind and its matching selector.")
	}
	for kind, has := range present {
		if has != (kind == t.Kind) {
			return inputErr(CodeInvalidRule, "timing must contain exactly kind and its matching selector.")
		}
	}
	return nil
}

// NewRecord builds a record with its first future occurrence (createScheduleRecord).
func NewRecord(id, title, prompt string, timing Timing, now int64) (Record, error) {
	if err := timing.selector(); err != nil {
		return Record{}, err
	}
	title, err := TitleOf(title)
	if err != nil {
		return Record{}, err
	}
	prompt, err = promptOf(prompt)
	if err != nil {
		return Record{}, err
	}
	r := Record{ID: id, Kind: timing.Kind, Title: title, Prompt: prompt}
	switch timing.Kind {
	case "after":
		seconds := *timing.AfterSeconds
		if seconds <= 0 || seconds > maxSafeInteger/1000 {
			return Record{}, inputErr(CodeInvalidRule, "after_seconds must be a positive safe integer.")
		}
		r.AfterSeconds = seconds
		r.ScheduledAt, err = futureInstant(now+seconds*1000, now)
	case "at":
		at, ok := ParseInstant(timing.At)
		if !ok {
			return Record{}, inputErr(CodeInvalidRule, "at must be an RFC 3339 instant with an explicit offset.")
		}
		r.ScheduledAt, err = futureInstant(at, now)
	case "every":
		seconds := *timing.EverySeconds
		if seconds > maxSafeInteger/1000 {
			return Record{}, inputErr(CodeInvalidRule, "every_seconds must be a safe integer.")
		}
		if seconds < minEverySeconds {
			return Record{}, inputErr(CodeFrequencyHigh, "every_seconds must be at least %d.", minEverySeconds)
		}
		r.EverySeconds = seconds
		r.ScheduledAt, err = futureInstant(now+seconds*1000, now)
	case "daily", "weekly":
		spec := timing.Daily
		if timing.Kind == "weekly" {
			spec = timing.Weekly
		}
		c, zone, loc, days, cerr := calendarOf(timing.Kind, spec)
		if cerr != nil {
			return Record{}, cerr
		}
		r.Time, r.TimeZone, r.Weekdays = clockText(c), zone, days
		match := dateMatch(everyDate)
		if days != nil {
			match = weekdaySet(days)
		}
		at, ok := nextMatching(c, loc, now, match, nil)
		if !ok {
			return Record{}, inputErr(CodeOutOfRange, "No future %s occurrence is representable as a four-digit-year UTC instant.", timing.Kind)
		}
		r.ScheduledAt = FormatInstant(at)
	case "cron":
		rule, cerr := ParseCron(timing.Cron.Expression, timing.Cron.TimeZone)
		if cerr != nil {
			if errors.Is(cerr, ErrZone) {
				return Record{}, inputErr(CodeInvalidZone, "cron.time_zone must be UTC or an IANA Area/Location zone.")
			}
			return Record{}, inputErr(CodeInvalidRule, "%s", strings.TrimPrefix(cerr.Error(), ErrCron.Error()+": "))
		}
		r.Expression, r.TimeZone = rule.Expression, rule.Zone()
		at, ok := rule.Next(now)
		if !ok {
			return Record{}, inputErr(CodeNotFuture, "cron must contain an occurrence strictly in the future.")
		}
		r.ScheduledAt = FormatInstant(at)
	case "rrule":
		rule, rerr := ParseRRule(timing.RRule)
		if rerr != nil {
			return Record{}, rerr
		}
		r.RRule = rule.text
		at, ok := rule.Next(now)
		if !ok {
			return Record{}, inputErr(CodeNotFuture, "rrule must contain an occurrence strictly in the future.")
		}
		r.ScheduledAt = FormatInstant(at)
	}
	if err != nil {
		return Record{}, err
	}
	return r, nil
}

// TimingOf expresses a record's rule as an editable timing; a one-shot keeps its
// committed target.
func TimingOf(r Record) Timing {
	switch r.Kind {
	case "after", "at":
		return Timing{Kind: "at", At: r.ScheduledAt}
	case "every":
		seconds := r.EverySeconds
		return Timing{Kind: "every", EverySeconds: &seconds}
	case "daily":
		return Timing{Kind: "daily", Daily: &CalendarSpec{Time: r.Time, TimeZone: r.TimeZone}}
	case "weekly":
		return Timing{Kind: "weekly", Weekly: &CalendarSpec{Time: r.Time, TimeZone: r.TimeZone, Weekdays: r.Weekdays}}
	case "cron":
		return Timing{Kind: "cron", Cron: &CronSpec{Expression: r.Expression, TimeZone: r.TimeZone}}
	}
	return Timing{Kind: "rrule", RRule: r.RRule}
}

// normalized is a timing in a form that compares equal for equivalent input.
func normalized(t Timing) (any, error) {
	if err := t.selector(); err != nil {
		return nil, err
	}
	switch t.Kind {
	case "at":
		at, ok := ParseInstant(t.At)
		if !ok {
			return nil, inputErr(CodeInvalidRule, "at must be an RFC 3339 instant with an explicit offset.")
		}
		return []any{"at", at}, nil
	case "daily", "weekly":
		spec := t.Daily
		if t.Kind == "weekly" {
			spec = t.Weekly
		}
		c, zone, _, days, err := calendarOf(t.Kind, spec)
		if err != nil {
			return nil, err
		}
		return []any{t.Kind, int64(c), zone, days}, nil
	case "cron":
		rule, err := ParseCron(t.Cron.Expression, t.Cron.TimeZone)
		if err != nil {
			return nil, inputErr(CodeInvalidRule, "%s", err.Error())
		}
		return []any{"cron", rule.Expression, rule.Zone()}, nil
	case "rrule":
		rule, err := ParseRRule(t.RRule)
		if err != nil {
			return nil, err
		}
		return []any{"rrule", rule.text}, nil
	case "after":
		return []any{"after", *t.AfterSeconds}, nil
	}
	return []any{"every", *t.EverySeconds}, nil
}

// Patch is an atomic update of a task (dsh SchedulePatch); nil keeps a field.
type Patch struct {
	Title  *string
	Prompt *string
	Timing *Timing
	Target *Target
	Active *bool
}

// UpdateRecord keeps an unchanged rule and its committed occurrence, or re-arms
// through the same constructor as creation (updateScheduleRecord).
func UpdateRecord(current Record, patch Patch, now int64, resume bool) (Record, error) {
	title := current.Title
	if patch.Title != nil {
		title = *patch.Title
	}
	title, err := TitleOf(title)
	if err != nil {
		return Record{}, err
	}
	prompt := current.Prompt
	if patch.Prompt != nil {
		prompt = *patch.Prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return Record{}, inputErr(CodeInvalidPrompt, "prompt must be non-empty after trimming.")
	}
	timing := TimingOf(current)
	changed := false
	if patch.Timing != nil {
		timing = *patch.Timing
		next, err := normalized(timing)
		if err != nil {
			return Record{}, err
		}
		old, err := normalized(TimingOf(current))
		changed = err != nil || !reflect.DeepEqual(next, old)
	}
	if changed || resume {
		r, err := NewRecord(current.ID, title, prompt, timing, now)
		var input *InputError
		if err != nil && resume && !changed && errors.As(err, &input) && input.Code == CodeNotFuture {
			return Record{}, inputErr(CodeNotFuture, "This task has no future occurrence. Set a future schedule before resuming it.")
		}
		return r, err
	}
	out := current
	out.Title, out.Prompt = title, strings.TrimSpace(prompt)
	return out, nil
}

// Occurrence is the latest due occurrence of a rule and its first future one;
// Next is empty when the rule is exhausted.
type Occurrence struct {
	At   string
	Next string
}

// Resolve decides a due record at acceptedAt without replaying a backlog: the
// latest due occurrence is delivered once and the next one committed.
func Resolve(r Record, acceptedAt int64) (Occurrence, error) {
	saved, ok := ParseInstant(r.ScheduledAt)
	if !ok {
		return Occurrence{}, fmt.Errorf("schedule %s: unreadable scheduledAt", r.ID)
	}
	if !r.Recurring() {
		return Occurrence{At: r.ScheduledAt}, nil
	}
	if acceptedAt < saved {
		return Occurrence{}, fmt.Errorf("schedule %s: dispatch cannot precede the active scheduledAt", r.ID)
	}
	var at, next int64
	var more bool
	switch r.Kind {
	case "every":
		interval := r.EverySeconds * 1000
		at = saved + (acceptedAt-saved)/interval*interval
		next, more = at+interval, representable(at+interval)
	case "daily", "weekly":
		c, ok := parseClock(r.Time)
		loc, err := LoadZone(r.TimeZone)
		if !ok || err != nil {
			return Occurrence{}, fmt.Errorf("schedule %s: unreadable %s rule", r.ID, r.Kind)
		}
		match := dateMatch(everyDate)
		if r.Kind == "weekly" {
			match = weekdaySet(r.Weekdays)
		}
		at = latestDue(c, loc, match, acceptedAt, saved)
		day := dateOf(at, loc)
		next, more = nextMatching(c, loc, acceptedAt, match, &day)
	case "cron":
		rule, err := ParseCron(r.Expression, r.TimeZone)
		if err != nil {
			return Occurrence{}, fmt.Errorf("schedule %s: %w", r.ID, err)
		}
		at = rule.latest(acceptedAt, saved)
		next, more = rule.Next(acceptedAt)
	case "rrule":
		rule, err := ParseRRule(r.RRule)
		if err != nil {
			return Occurrence{}, fmt.Errorf("schedule %s: %w", r.ID, err)
		}
		at = rule.latest(acceptedAt, saved)
		next, more = rule.Next(acceptedAt)
	}
	out := Occurrence{At: FormatInstant(at)}
	if more {
		out.Next = FormatInstant(next)
	}
	return out, nil
}

// --- RRULE -------------------------------------------------------------------------

// RRule is a bounded RFC 5545 rule: one DTSTART line (UTC or an explicit IANA
// TZID) and one RRULE line. Evaluation uses rrule-go (MIT).
type RRule struct {
	text string
	rule *rrule.RRule
}

var (
	dtstartLine = regexp.MustCompile(`^DTSTART(?:;TZID=([^:;]+))?:(\d{8}T\d{6})(Z?)$`)
	rruleKeys   = []string{"FREQ", "INTERVAL", "COUNT", "UNTIL", "WKST", "BYSECOND", "BYMINUTE", "BYHOUR", "BYDAY",
		"BYMONTHDAY", "BYYEARDAY", "BYWEEKNO", "BYMONTH", "BYSETPOS"}
)

// ParseRRule validates and parses DTSTART and RRULE lines.
func ParseRRule(text string) (*RRule, error) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n"), "\n")
	if len(lines) != 2 {
		return nil, inputErr(CodeInvalidRule, "rrule must have exactly a DTSTART line followed by an RRULE line.")
	}
	start, rule := strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	m := dtstartLine.FindStringSubmatch(start)
	if m == nil || (m[1] == "") == (m[3] == "") {
		return nil, inputErr(CodeInvalidRule, "DTSTART must be a YYYYMMDDTHHMMSS date-time in UTC (Z) or with an explicit IANA TZID.")
	}
	loc := time.UTC
	if m[1] != "" {
		var err error
		if loc, err = LoadZone(m[1]); err != nil {
			return nil, inputErr(CodeInvalidZone, "DTSTART TZID %s is not an IANA Area/Location zone.", m[1])
		}
	}
	dtstart, err := time.ParseInLocation("20060102T150405", m[2], loc)
	if err != nil || dtstart.Year() < 100 || dtstart.Year() > 9999 {
		return nil, inputErr(CodeInvalidRule, "DTSTART must be a real date-time from year 0100 through 9999.")
	}
	if local := dtstart.Format("20060102T150405"); local != m[2] {
		return nil, inputErr(CodeInvalidRule, "DTSTART names a local time that does not exist in its zone.")
	}
	body, ok := strings.CutPrefix(rule, "RRULE:")
	if !ok {
		return nil, inputErr(CodeInvalidRule, "The second line must start with RRULE:.")
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(body, ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok || value == "" || !slices.Contains(rruleKeys, key) || seen[key] {
			return nil, inputErr(CodeInvalidRule, "RRULE part %q is not supported.", part)
		}
		seen[key] = true
		switch {
		case key == "FREQ" && value == "SECONDLY":
			return nil, inputErr(CodeFrequencyHigh, "rrule FREQ=SECONDLY is not supported.")
		case key == "BYSECOND" && strings.Contains(value, ","):
			return nil, inputErr(CodeFrequencyHigh, "rrule accepts at most one BYSECOND value.")
		case key == "UNTIL" && !strings.HasSuffix(value, "Z"):
			return nil, inputErr(CodeInvalidRule, "UNTIL must be an absolute UTC date-time ending in Z.")
		}
	}
	if !seen["FREQ"] || (seen["COUNT"] && seen["UNTIL"]) {
		return nil, inputErr(CodeInvalidRule, "rrule needs FREQ, and COUNT and UNTIL cannot both be present.")
	}
	options, err := rrule.StrToROptionInLocation(body, loc)
	if err != nil {
		return nil, inputErr(CodeInvalidRule, "rrule: %s", err.Error())
	}
	if options.Count < 0 || options.Count > 1000 {
		return nil, inputErr(CodeInvalidRule, "COUNT must be 1 through 1000.")
	}
	options.Dtstart = dtstart
	parsed, err := rrule.NewRRule(*options)
	if err != nil {
		return nil, inputErr(CodeInvalidRule, "rrule: %s", err.Error())
	}
	return &RRule{text: start + "\n" + rule, rule: parsed}, nil
}

// Next is the first occurrence strictly after the instant after.
func (r *RRule) Next(after int64) (int64, bool) {
	at := r.rule.After(time.UnixMilli(after), false)
	if at.IsZero() || !representable(at.UnixMilli()) {
		return 0, false
	}
	return at.UnixMilli(), true
}

func (r *RRule) latest(decision, saved int64) int64 {
	at := r.rule.Before(time.UnixMilli(decision), true)
	if at.IsZero() {
		return saved
	}
	return max(at.UnixMilli(), saved)
}
