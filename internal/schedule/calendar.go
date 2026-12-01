// Calendar arithmetic for the scheduler: instants as canonical UTC strings, IANA
// zones, local wall-clock times that skip a spring-forward gap and take the
// earlier instant of an overlap, and the daily and weekly rules. Adapted from
// @deepseek-ai/dsh-util-time and @deepseek-ai/dsh-schedule 0.2.2-rc.5 (MIT,
// Copyright (c) 2026 DeepSeek) and Godbot 0.2.71 src/host/routine-timing.js. See
// THIRD_PARTY_NOTICES.

package schedule

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // IANA data on hosts without a zoneinfo database
)

const (
	dayMs = 24 * 60 * 60 * 1000
	// The four-digit-year UTC range every committed occurrence stays in.
	minInstantMs = -62135596800000 // 0001-01-01T00:00:00.000Z
	maxInstantMs = 253402300799999 // 9999-12-31T23:59:59.999Z
)

// FormatInstant is new Date(ms).toISOString(): canonical millisecond UTC.
func FormatInstant(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// ParseInstant reads an RFC 3339 instant with an explicit offset or Z.
func ParseInstant(value string) (int64, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

func representable(ms int64) bool { return ms >= minInstantMs && ms <= maxInstantMs }

var ianaZone = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+.-]*(?:/[A-Za-z0-9_+.-]+)+$`)

// ErrZone is an unknown or malformed time zone.
var ErrZone = errors.New("not an IANA time zone")

// LoadZone admits UTC or an IANA Area/Location zone (dsh canonicalizeTimeZone);
// offsets, "Local" and padded names are refused.
func LoadZone(name string) (*time.Location, error) {
	if name == "" || strings.TrimSpace(name) != name || (name != "UTC" && !ianaZone.MatchString(name)) {
		return nil, fmt.Errorf("%w: %q", ErrZone, name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %q", ErrZone, name)
	}
	return loc, nil
}

// civil is a local calendar date.
type civil struct{ y, m, d int }

func dateOf(ms int64, loc *time.Location) civil {
	t := time.UnixMilli(ms).In(loc)
	return civil{t.Year(), int(t.Month()), t.Day()}
}

func (c civil) add(days int) civil {
	t := time.Date(c.y, time.Month(c.m), c.d+days, 12, 0, 0, 0, time.UTC)
	return civil{t.Year(), int(t.Month()), t.Day()}
}

func (c civil) before(o civil) bool {
	if c.y != o.y {
		return c.y < o.y
	}
	if c.m != o.m {
		return c.m < o.m
	}
	return c.d < o.d
}

// isoWeekday is 1 (Monday) through 7 (Sunday).
func (c civil) isoWeekday() int {
	wd := int(time.Date(c.y, time.Month(c.m), c.d, 12, 0, 0, 0, time.UTC).Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

// clock is a local time of day in milliseconds.
type clock int64

func clockOf(hour, minute, second, milli int) clock {
	return clock(((int64(hour)*60+int64(minute))*60+int64(second))*1000 + int64(milli))
}

// resolveLocal is the instant whose wall clock in loc reads date and c; a time a
// spring-forward gap removes does not exist, and an overlap resolves to the
// earlier instant (Temporal's disambiguation "earlier").
func resolveLocal(date civil, c clock, loc *time.Location) (int64, bool) {
	wall := time.Date(date.y, time.Month(date.m), date.d, 0, 0, 0, 0, time.UTC).UnixMilli() + int64(c)
	best, found := int64(0), false
	for _, probe := range []int64{wall - dayMs, wall, wall + dayMs} {
		_, offset := time.UnixMilli(probe).In(loc).Zone()
		candidate := wall - int64(offset)*1000
		_, actual := time.UnixMilli(candidate).In(loc).Zone()
		if wall-int64(actual)*1000 != candidate {
			continue
		}
		if !found || candidate < best {
			best, found = candidate, true
		}
	}
	return best, found
}

// clockText is the stored HH:mm:ss.SSS form of a local time.
func clockText(c clock) string {
	ms := int64(c)
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
}

var localClock = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d):([0-5]\d)(?:\.(\d{1,3}))?$`)

// parseClock reads HH:mm:ss with one to three fractional digits.
func parseClock(value string) (clock, bool) {
	m := localClock.FindStringSubmatch(value)
	if m == nil {
		return 0, false
	}
	var h, mi, s, ms int
	fmt.Sscanf(m[1]+" "+m[2]+" "+m[3], "%d %d %d", &h, &mi, &s)
	if m[4] != "" {
		frac := (m[4] + "00")[:3]
		fmt.Sscanf(frac, "%d", &ms)
	}
	return clockOf(h, mi, s, ms), true
}

type dateMatch func(civil) bool

func everyDate(civil) bool { return true }

func weekdaySet(days []int) dateMatch {
	set := map[int]bool{}
	for _, d := range days {
		set[d] = true
	}
	return func(c civil) bool { return set[c.isoWeekday()] }
}

// nextMatching is the first actual occurrence strictly after now (and after the
// local date afterDate, when given) of a time of day on matching dates.
func nextMatching(c clock, loc *time.Location, now int64, matches dateMatch, afterDate *civil) (int64, bool) {
	date := dateOf(now, loc)
	if afterDate != nil && !afterDate.before(date) {
		date = afterDate.add(1)
	}
	// Two weeks covers a weekly occurrence a gap skipped; a year bounds the walk.
	for i := 0; i < 400; i++ {
		if matches(date) {
			if at, ok := resolveLocal(date, c, loc); ok {
				if at > maxInstantMs {
					return 0, false
				}
				if at > now && at >= minInstantMs {
					return at, true
				}
			}
		}
		date = date.add(1)
	}
	return 0, false
}

// latestDue is the latest actual occurrence at or before decision; a committed
// target stays due even when current zone data places the rule before it.
func latestDue(c clock, loc *time.Location, matches dateMatch, decision, saved int64) int64 {
	// Offsets are under a day: a date-line rollback can date a due occurrence
	// after the decision's UTC date, so the walk starts one day later.
	date := dateOf(decision, time.UTC).add(1)
	for i := 0; i < 400; i++ {
		if matches(date) {
			if at, ok := resolveLocal(date, c, loc); ok && at <= decision {
				return max(at, saved)
			}
		}
		date = date.add(-1)
	}
	return saved
}
