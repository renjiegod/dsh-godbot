// Five-field cron with Vixie day matching. The field parsing follows LoopForge's
// internal/cronexpr (commit d458451, MIT, Copyright (C) 2026 Tencent): bit sets
// per field and the day-of-month/day-of-week star rule. The strict syntax, the
// canonical spelling, the explicit zone and the next/latest-due evaluation are
// adapted from @deepseek-ai/dsh-util-time 0.2.2-rc.5 (MIT, Copyright (c) 2026
// DeepSeek), which the dsh schedule service used. See THIRD_PARTY_NOTICES.

package schedule

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrCron is a malformed cron expression.
var ErrCron = errors.New("invalid cron expression")

type cronField struct {
	name                   string
	min, max, canonicalMax int
}

var cronFields = [5]cronField{
	{"minute", 0, 59, 59},
	{"hour", 0, 23, 23},
	{"day-of-month", 1, 31, 31},
	{"month", 1, 12, 12},
	{"day-of-week", 0, 7, 6},
}

// Cron is a parsed rule: its canonical expression, the matched values of each
// field and the Vixie star flags, in one zone.
type Cron struct {
	Expression string
	values     [5][]int
	sets       [5]uint64
	domStar    bool
	dowStar    bool
	loc        *time.Location
	zone       string
}

var (
	steppedStar = regexp.MustCompile(`^\*/(\d+)$`)
	rangeStep   = regexp.MustCompile(`^(\d+)(?:-(\d+))?(?:/(\d+))?$`)
)

func cronErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCron, fmt.Sprintf(format, args...))
}

func parseCronValue(text string, f cronField) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil || n < f.min || n > f.max {
		return 0, cronErr("cron.expression %s field value %s is outside %d-%d.", f.name, text, f.min, f.max)
	}
	return n, nil
}

func parseCronStep(text string, f cronField) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil || n < 1 {
		return 0, cronErr("cron.expression %s field step must be a positive integer.", f.name)
	}
	// Any larger step also selects only the first value of this field.
	return min(n, f.max-f.min+1), nil
}

// cronValues expands one comma-separated field: *, a value, a-b, */n or a-b/n.
func cronValues(raw string, f cronField) ([]int, error) {
	matched := map[int]bool{}
	bad := func(element string) error {
		return cronErr("cron.expression %s field element %q must be *, a value, a-b, */n, a-b/n, or a comma-separated list of those.", f.name, element)
	}
	for _, element := range strings.Split(raw, ",") {
		if element == "" {
			return nil, cronErr("cron.expression %s field must not contain an empty list element.", f.name)
		}
		if element == "*" {
			for v := f.min; v <= f.max; v++ {
				matched[v] = true
			}
			continue
		}
		if strings.HasPrefix(element, "*") {
			m := steppedStar.FindStringSubmatch(element)
			if m == nil {
				return nil, bad(element)
			}
			step, err := parseCronStep(m[1], f)
			if err != nil {
				return nil, err
			}
			for v := f.min; v <= f.max; v += step {
				matched[v] = true
			}
			continue
		}
		m := rangeStep.FindStringSubmatch(element)
		if m == nil {
			return nil, bad(element)
		}
		start, err := parseCronValue(m[1], f)
		if err != nil {
			return nil, err
		}
		if m[2] == "" {
			// A value followed by a step is refused, as Vixie cron reads it differently.
			if m[3] != "" {
				return nil, bad(element)
			}
			matched[start] = true
			continue
		}
		last, err := parseCronValue(m[2], f)
		if err != nil {
			return nil, err
		}
		if start > last {
			return nil, cronErr("cron.expression %s field range %d-%d is inverted.", f.name, start, last)
		}
		step := 1
		if m[3] != "" {
			if step, err = parseCronStep(m[3], f); err != nil {
				return nil, err
			}
		}
		for v := start; v <= last; v += step {
			matched[v] = true
		}
	}
	folded := map[int]bool{}
	for v := range matched {
		// Sunday is 0 or 7; it is stored as 0.
		if f.canonicalMax != f.max && v == f.max {
			v = f.min
		}
		folded[v] = true
	}
	out := make([]int, 0, len(folded))
	for v := range folded {
		out = append(out, v)
	}
	sort.Ints(out)
	return out, nil
}

// encodeCronField is the shortest list, range or stepped range of values.
func encodeCronField(values []int) string {
	if len(values) == 1 {
		return strconv.Itoa(values[0])
	}
	first, last := values[0], values[len(values)-1]
	step := values[1] - first
	uniform := true
	for i := 2; i < len(values); i++ {
		if values[i]-values[i-1] != step {
			uniform = false
			break
		}
	}
	if uniform {
		if step == 1 {
			return fmt.Sprintf("%d-%d", first, last)
		}
		return fmt.Sprintf("%d-%d/%d", first, last, step)
	}
	var parts []string
	run := first
	for i := 1; i < len(values); i++ {
		if values[i] == values[i-1]+1 {
			continue
		}
		parts = append(parts, runText(run, values[i-1]))
		run = values[i]
	}
	parts = append(parts, runText(run, last))
	return strings.Join(parts, ",")
}

func runText(a, b int) string {
	if a == b {
		return strconv.Itoa(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

func starWalk(f cronField, step int) []int {
	seen := map[int]bool{}
	for v := f.min; v <= f.max; v += step {
		value := v
		if f.canonicalMax != f.max && v == f.max {
			value = f.min
		}
		seen[value] = true
	}
	out := make([]int, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// encodeStarField keeps a field that started with * spelled with a *, so the
// day-of-month/day-of-week AND/OR choice survives a stored canonical expression.
func encodeStarField(values []int, f cronField) string {
	if len(values) == f.canonicalMax-f.min+1 {
		return "*"
	}
	present := map[int]bool{}
	for _, v := range values {
		present[v] = true
	}
	bestStep := 0
	var bestWalk []int
	for step := 1; step <= f.max-f.min+1; step++ {
		walk := starWalk(f, step)
		all := true
		for _, v := range walk {
			all = all && present[v]
		}
		if all && len(walk) > len(bestWalk) {
			bestStep, bestWalk = step, walk
		}
	}
	walked := map[int]bool{}
	for _, v := range bestWalk {
		walked[v] = true
	}
	var rest []int
	for _, v := range values {
		if !walked[v] {
			rest = append(rest, v)
		}
	}
	text := "*/" + strconv.Itoa(bestStep)
	if len(rest) > 0 {
		text += "," + encodeCronField(rest)
	}
	return text
}

// ParseCron parses a strict five-field expression in an explicit zone.
func ParseCron(expression, zone string) (*Cron, error) {
	if expression == "" || strings.TrimSpace(expression) != expression {
		return nil, cronErr("cron.expression must be a non-empty trimmed string.")
	}
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return nil, cronErr("cron.expression must contain exactly five whitespace-separated fields: minute hour day-of-month month day-of-week.")
	}
	loc, err := LoadZone(zone)
	if err != nil {
		return nil, err
	}
	c := &Cron{loc: loc, zone: zone}
	canonical := make([]string, 5)
	for i, raw := range fields {
		values, err := cronValues(raw, cronFields[i])
		if err != nil {
			return nil, err
		}
		c.values[i] = values
		for _, v := range values {
			c.sets[i] |= 1 << uint(v)
		}
		if strings.HasPrefix(raw, "*") {
			canonical[i] = encodeStarField(values, cronFields[i])
		} else {
			canonical[i] = encodeCronField(values)
		}
	}
	c.domStar = strings.HasPrefix(fields[2], "*")
	c.dowStar = strings.HasPrefix(fields[4], "*")
	c.Expression = strings.Join(canonical, " ")
	return c, nil
}

// Zone is the rule's IANA zone.
func (c *Cron) Zone() string { return c.zone }

func (c *Cron) monthMatches(month int) bool { return c.sets[3]&(1<<uint(month)) != 0 }

// dateMatches is Vixie's rule: with both day fields restricted either may match;
// when either starts with *, both must.
func (c *Cron) dateMatches(d civil) bool {
	if !c.monthMatches(d.m) {
		return false
	}
	dom := c.sets[2]&(1<<uint(d.d)) != 0
	dow := c.sets[4]&(1<<uint(d.isoWeekday()%7)) != 0
	if !c.domStar && !c.dowStar {
		return dom || dow
	}
	return dom && dow
}

// times lists the local minutes of a matching day, ascending.
func (c *Cron) times() []clock {
	out := make([]clock, 0, len(c.values[0])*len(c.values[1]))
	for _, h := range c.values[1] {
		for _, m := range c.values[0] {
			out = append(out, clockOf(h, m, 0, 0))
		}
	}
	return out
}

// horizonDays bounds a search to the 400-year Gregorian cycle.
const horizonDays = 400 * 366

// Next is the first occurrence strictly after the instant after.
func (c *Cron) Next(after int64) (int64, bool) {
	date := dateOf(after, c.loc)
	first := date
	local := time.UnixMilli(after).In(c.loc)
	floorMinute := clockOf(local.Hour(), local.Minute(), 0, 0)
	times := c.times()
	for i := 0; i < horizonDays; i++ {
		if !c.monthMatches(date.m) {
			// Jump to the first of the next month.
			next := time.Date(date.y, time.Month(date.m)+1, 1, 12, 0, 0, 0, time.UTC)
			skipped := int(next.Sub(time.Date(date.y, time.Month(date.m), date.d, 12, 0, 0, 0, time.UTC)).Hours() / 24)
			i += skipped - 1
			date = civil{next.Year(), int(next.Month()), next.Day()}
			continue
		}
		if c.dateMatches(date) {
			for _, t := range times {
				if date == first && t < floorMinute {
					continue
				}
				at, ok := resolveLocal(date, t, c.loc)
				if !ok {
					continue
				}
				if at > maxInstantMs {
					return 0, false
				}
				if at > after && at >= minInstantMs {
					return at, true
				}
			}
		}
		date = date.add(1)
	}
	return 0, false
}

// latest is the latest occurrence at or before decision, never before saved.
func (c *Cron) latest(decision, saved int64) int64 {
	date := dateOf(decision, time.UTC).add(1)
	times := c.times()
	for i := 0; i < horizonDays; i++ {
		if !c.monthMatches(date.m) {
			// Step back to the last day of the previous month.
			prev := time.Date(date.y, time.Month(date.m), 0, 12, 0, 0, 0, time.UTC)
			skipped := int(time.Date(date.y, time.Month(date.m), date.d, 12, 0, 0, 0, time.UTC).Sub(prev).Hours() / 24)
			i += skipped - 1
			date = civil{prev.Year(), int(prev.Month()), prev.Day()}
			continue
		}
		if c.dateMatches(date) {
			for j := len(times) - 1; j >= 0; j-- {
				at, ok := resolveLocal(date, times[j], c.loc)
				if !ok || at > decision || at < minInstantMs {
					continue
				}
				return max(at, saved)
			}
		}
		date = date.add(-1)
	}
	return saved
}
