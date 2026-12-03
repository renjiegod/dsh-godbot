package schedule

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func ms(t *testing.T, iso string) int64 {
	t.Helper()
	at, ok := ParseInstant(iso)
	if !ok {
		t.Fatalf("bad instant %q", iso)
	}
	return at
}

func TestCronCanonicalSpelling(t *testing.T) {
	for expression, want := range map[string]string{
		"15 9 1 6 *":        "15 9 1 6 *",
		"*/15 9-17 * * 1-5": "*/15 9-17 * * 1-5",
		"0 0 * * 7":         "0 0 * * 0",
		"0 9 * * */2":       "0 9 * * */2",
		"0 9 * * */7":       "0 9 * * */7",
		"0,1,2,3 * * * *":   "0-3 * * * *",
		"0 0 1,15 * 0-6":    "0 0 1-15/14 * 0-6", // dsh spells any two values as a stepped range
		"0 0 * * 1,3,5":     "0 0 * * 1-5/2",
		"5-59/10 * * * *":   "5-55/10 * * * *",
	} {
		rule, err := ParseCron(expression, "UTC")
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		if rule.Expression != want {
			t.Errorf("%s: canonical %q, want %q", expression, rule.Expression, want)
		}
	}
	for _, bad := range []string{"", " 0 * * * *", "0 * * *", "60 * * * *", "5/10 * * * *", "MON * * * *", "@daily", "0 0 * * * *", "3-1 * * * *"} {
		if _, err := ParseCron(bad, "UTC"); !errors.Is(err, ErrCron) {
			t.Errorf("%q: %v, want a cron refusal", bad, err)
		}
	}
	if _, err := ParseCron("0 9 * * *", "+08:00"); !errors.Is(err, ErrZone) {
		t.Errorf("offset zone accepted: %v", err)
	}
}

func TestCronNextAndLatestInAZone(t *testing.T) {
	rule, err := ParseCron("15 9 * * 1-5", "Asia/Taipei")
	if err != nil {
		t.Fatal(err)
	}
	// Friday 2026-12-04 10:00 Taipei: the next is Monday 09:15 Taipei.
	next, ok := rule.Next(ms(t, "2026-12-04T02:00:00.000Z"))
	if !ok || FormatInstant(next) != "2026-12-07T01:15:00.000Z" {
		t.Fatalf("next %s %v", FormatInstant(next), ok)
	}
	// Strictly after: on the occurrence itself the next is the following day.
	next, _ = rule.Next(ms(t, "2026-12-07T01:15:00.000Z"))
	if FormatInstant(next) != "2026-12-08T01:15:00.000Z" {
		t.Fatalf("strict next %s", FormatInstant(next))
	}
	latest := rule.latest(ms(t, "2026-12-07T00:00:00.000Z"), ms(t, "2026-12-01T01:15:00.000Z"))
	if FormatInstant(latest) != "2026-12-04T01:15:00.000Z" {
		t.Fatalf("latest due %s", FormatInstant(latest))
	}
	// Vixie: both day fields restricted means either may match.
	either, _ := ParseCron("0 0 13 * 5", "UTC")
	next, _ = either.Next(ms(t, "2026-11-01T00:00:00.000Z"))
	if FormatInstant(next) != "2026-11-06T00:00:00.000Z" {
		t.Fatalf("day-of-month or day-of-week: %s", FormatInstant(next))
	}
	// A rule that never matches is exhausted, not a hang.
	never, _ := ParseCron("0 0 30 2 *", "UTC")
	if _, ok := never.Next(ms(t, "2026-01-01T00:00:00.000Z")); ok {
		t.Fatal("30 February matched")
	}
}

func TestLocalTimesSkipGapsAndTakeTheEarlierOverlap(t *testing.T) {
	ny, _ := LoadZone("America/New_York")
	if _, ok := resolveLocal(civil{2026, 3, 8}, clockOf(2, 30, 0, 0), ny); ok {
		t.Fatal("02:30 exists on the spring-forward day")
	}
	at, ok := resolveLocal(civil{2026, 11, 1}, clockOf(1, 30, 0, 0), ny)
	if !ok || FormatInstant(at) != "2026-11-01T05:30:00.000Z" {
		t.Fatalf("overlap resolved to %s", FormatInstant(at))
	}
	r, err := NewRecord("schedule-x", "Gap", "p", Timing{Kind: "daily", Daily: &CalendarSpec{Time: "02:30:00", TimeZone: "America/New_York"}},
		ms(t, "2026-03-07T12:00:00.000Z"))
	if err != nil {
		t.Fatal(err)
	}
	if r.ScheduledAt != "2026-03-09T06:30:00.000Z" || r.Time != "02:30:00.000" {
		t.Fatalf("the gap day was not skipped: %+v", r)
	}
}

func TestRecordsCatchUpOnlyOnce(t *testing.T) {
	created := ms(t, "2026-12-01T00:00:00.000Z")
	every := int64(3600)
	r, err := NewRecord("schedule-e", "Hourly", "check", Timing{Kind: "every", EverySeconds: &every}, created)
	if err != nil || r.ScheduledAt != "2026-12-01T01:00:00.000Z" {
		t.Fatalf("%+v %v", r, err)
	}
	// Down for a day and a half: one occurrence, the latest, then the next slot.
	o, err := Resolve(r, ms(t, "2026-12-02T12:30:00.000Z"))
	if err != nil || o.At != "2026-12-02T12:00:00.000Z" || o.Next != "2026-12-02T13:00:00.000Z" {
		t.Fatalf("every: %+v %v", o, err)
	}
	d, _ := NewRecord("schedule-d", "Daily", "check", Timing{Kind: "daily", Daily: &CalendarSpec{Time: "09:00:00", TimeZone: "Asia/Taipei"}}, created)
	o, _ = Resolve(d, ms(t, "2026-12-05T03:00:00.000Z"))
	if o.At != "2026-12-05T01:00:00.000Z" || o.Next != "2026-12-06T01:00:00.000Z" {
		t.Fatalf("daily: %+v", o)
	}
	w, _ := NewRecord("schedule-w", "Weekly", "check", Timing{Kind: "weekly", Weekly: &CalendarSpec{Time: "09:00:00", TimeZone: "UTC", Weekdays: []int{1, 5}}}, created)
	if w.ScheduledAt != "2026-12-04T09:00:00.000Z" {
		t.Fatalf("weekly first %s", w.ScheduledAt)
	}
	o, _ = Resolve(w, ms(t, "2026-12-15T10:00:00.000Z"))
	if o.At != "2026-12-14T09:00:00.000Z" || o.Next != "2026-12-18T09:00:00.000Z" {
		t.Fatalf("weekly: %+v", o)
	}
	c, _ := NewRecord("schedule-c", "Cron", "check", Timing{Kind: "cron", Cron: &CronSpec{Expression: "*/30 * * * *", TimeZone: "UTC"}}, created)
	o, _ = Resolve(c, ms(t, "2026-12-03T07:45:10.000Z"))
	if o.At != "2026-12-03T07:30:00.000Z" || o.Next != "2026-12-03T08:00:00.000Z" {
		t.Fatalf("cron: %+v", o)
	}
	at, _ := NewRecord("schedule-a", "Once", "check", Timing{Kind: "at", At: "2026-12-01T08:00:00+08:00"}, ms(t, "2026-11-30T00:00:00.000Z"))
	o, _ = Resolve(at, ms(t, "2026-12-09T00:00:00.000Z"))
	if o.At != "2026-12-01T00:00:00.000Z" || o.Next != "" {
		t.Fatalf("at: %+v", o)
	}
}

func TestRecordInputsAreChecked(t *testing.T) {
	now := ms(t, "2026-12-01T00:00:00.000Z")
	short := int64(59)
	cases := map[string]Timing{
		CodeFrequencyHigh: {Kind: "every", EverySeconds: &short},
		CodeNotFuture:     {Kind: "at", At: "2026-11-30T00:00:00Z"},
		CodeInvalidZone:   {Kind: "daily", Daily: &CalendarSpec{Time: "09:00:00", TimeZone: "Mars/Olympus"}},
		CodeInvalidRule:   {Kind: "weekly", Weekly: &CalendarSpec{Time: "09:00:00", TimeZone: "UTC", Weekdays: []int{1, 1}}},
	}
	for code, timing := range cases {
		_, err := NewRecord("schedule-x", "T", "p", timing, now)
		var input *InputError
		if !errors.As(err, &input) || input.Code != code {
			t.Errorf("%s: %v", code, err)
		}
	}
	hour := int64(3600)
	if _, err := NewRecord("schedule-x", "", "p", Timing{Kind: "every", EverySeconds: &hour}, now); err == nil {
		t.Error("an empty title was accepted")
	}
	if _, err := NewRecord("schedule-x", "T", "p", Timing{Kind: "every", EverySeconds: &hour, At: "x"}, now); err == nil {
		t.Error("two selectors were accepted")
	}
}

func TestUpdatesKeepAnEquivalentRule(t *testing.T) {
	now := ms(t, "2026-12-01T00:00:00.000Z")
	r, _ := NewRecord("schedule-x", "Daily", "p", Timing{Kind: "daily", Daily: &CalendarSpec{Time: "09:00:00", TimeZone: "UTC"}}, now)
	later := now + 5*dayMs
	title := "Renamed"
	same := Timing{Kind: "daily", Daily: &CalendarSpec{Time: "09:00:00.000", TimeZone: "UTC"}}
	kept, err := UpdateRecord(r, Patch{Title: &title, Timing: &same}, later, false)
	if err != nil || kept.ScheduledAt != r.ScheduledAt || kept.Title != "Renamed" {
		t.Fatalf("an equivalent edit moved the occurrence: %+v %v", kept, err)
	}
	other := Timing{Kind: "daily", Daily: &CalendarSpec{Time: "10:00:00", TimeZone: "UTC"}}
	moved, _ := UpdateRecord(r, Patch{Timing: &other}, later, false)
	if moved.ScheduledAt != "2026-12-06T10:00:00.000Z" {
		t.Fatalf("a changed rule kept its occurrence: %s", moved.ScheduledAt)
	}
	resumed, _ := UpdateRecord(r, Patch{}, later, true)
	if resumed.ScheduledAt != "2026-12-06T09:00:00.000Z" {
		t.Fatalf("resume: %s", resumed.ScheduledAt)
	}
	once, _ := NewRecord("schedule-o", "Once", "p", Timing{Kind: "at", At: "2026-12-02T00:00:00Z"}, now)
	_, err = UpdateRecord(once, Patch{}, later, true)
	var input *InputError
	if !errors.As(err, &input) || input.Code != CodeNotFuture {
		t.Fatalf("resuming a past one-shot: %v", err)
	}
}

func TestRRuleRecords(t *testing.T) {
	now := ms(t, "2026-12-01T00:00:00.000Z")
	r, err := NewRecord("schedule-r", "Monthly", "p", Timing{Kind: "rrule",
		RRule: "DTSTART;TZID=Asia/Shanghai:20261201T090000\nRRULE:FREQ=MONTHLY;BYMONTHDAY=1"}, now)
	if err != nil || r.ScheduledAt != "2026-12-01T01:00:00.000Z" {
		t.Fatalf("%+v %v", r, err)
	}
	o, err := Resolve(r, ms(t, "2027-03-15T00:00:00.000Z"))
	if err != nil || o.At != "2027-03-01T01:00:00.000Z" || o.Next != "2027-04-01T01:00:00.000Z" {
		t.Fatalf("%+v %v", o, err)
	}
	for _, bad := range []string{"RRULE:FREQ=DAILY", "DTSTART:20261201T090000\nRRULE:FREQ=DAILY",
		"DTSTART:20261201T090000Z\nRRULE:FREQ=SECONDLY", "DTSTART:20261201T090000Z\nRRULE:FREQ=DAILY;COUNT=2;UNTIL=20270101T000000Z"} {
		if _, err := ParseRRule(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRoutineTiming(t *testing.T) {
	anchor := ms(t, "2026-12-01T00:00:00.000Z")
	interval := map[string]any{"kind": "interval", "minutes": float64(60)}
	next, ok := NextRoutineTime(interval, anchor+int64(5*time.Hour/time.Millisecond)+1, anchor)
	if !ok || FormatInstant(next) != "2026-12-01T06:00:00.000Z" {
		t.Fatalf("interval keeps its anchor's phase: %s", FormatInstant(next))
	}
	weekly, err := NormalizeRoutineTiming(map[string]any{"kind": "weekly", "time": "09:00", "timeZone": "Asia/Taipei", "weekdays": []any{float64(5), float64(1), float64(5)}})
	if err != nil {
		t.Fatal(err)
	}
	// A plan's normalized schedule reads again as it is (create checks it twice).
	if again, err := NormalizeRoutineTiming(weekly); err != nil || fmt.Sprint(again) != fmt.Sprint(weekly) {
		t.Fatalf("renormalized: %v %v", again, err)
	}
	next, _ = NextRoutineTime(weekly, ms(t, "2026-12-01T00:00:00.000Z"), 0)
	if FormatInstant(next) != "2026-12-04T01:00:00.000Z" {
		t.Fatalf("weekly routine %s", FormatInstant(next))
	}
	for _, bad := range []map[string]any{{"kind": "daily", "time": "9:00", "timeZone": "UTC"}, {"kind": "daily", "time": "09:00", "timeZone": "+08:00"},
		{"kind": "interval", "minutes": float64(0)}, {"kind": "once", "at": "2026-12-01T09:00:00"}, {"kind": "weekly", "time": "09:00", "timeZone": "UTC"}} {
		if _, err := NormalizeRoutineTiming(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
