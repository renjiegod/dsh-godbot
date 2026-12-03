package office

import (
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf16"

	"github.com/dlclark/regexp2/v2"
)

const (
	wordPatternBytes     = 8192
	wordReplacementBytes = 64 << 10
	wordRegexMatchTime   = 350 * time.Millisecond
	wordRegexTotalTime   = 4 * time.Second
	wordRegexMaxMatches  = 250_000
	wordRegexTotalUnits  = 128 << 20
	wordRegexStack       = 40_000
	wordMaxTextUnits     = maxXMLBytes / 2
)

//lint:ignore ST1005 Word is the product name shown in the tool error
var errWordRegexBudget = errors.New("Word text matching exceeded the edit batch limit")

type wordRegexBudget struct {
	deadline time.Time
	units    int
	matches  int
}

func (budget *wordRegexBudget) check() error {
	if budget.deadline.IsZero() {
		budget.deadline = time.Now().Add(wordRegexTotalTime)
	}
	if budget.units > wordRegexTotalUnits || budget.matches > wordRegexMaxMatches || !time.Now().Before(budget.deadline) {
		return errWordRegexBudget
	}
	return nil
}

func (budget *wordRegexBudget) limit(re *regexp2.Regexp) error {
	if err := budget.check(); err != nil {
		return err
	}
	re.MatchTimeout = min(wordRegexMatchTime, max(time.Nanosecond, time.Until(budget.deadline)))
	return nil
}

// The frozen commands use JS RegExp without the Unicode flag. Its offsets and
// literals are UTF-16 units. regexp2 accepts rune slices, so pass those units
// as individual surrogate-capable values, with identical capture coordinates.
func compileWordRegex(pattern string, literal bool) (*regexp2.Regexp, error) {
	if len(pattern) > wordPatternBytes {
		return nil, errWordRegexBudget
	}
	if literal {
		pattern = regexp.QuoteMeta(pattern)
	}
	pattern = sourceWordRegex(pattern)
	re, err := regexp2.Compile(pattern, regexp2.ECMAScript, regexp2.OptionMaintainCaptureOrder(),
		regexp2.OptionMaxBacktrackingStackSize(wordRegexStack))
	if err != nil {
		return nil, errors.New("invalid regular expression")
	}
	return re, nil
}

func sourceWordRegex(pattern string) string {
	var out []byte
	escaped := false
	for _, value := range pattern {
		if value <= 0xffff {
			out = append(out, string(value)...)
			escaped = value == '\\' && !escaped
			continue
		}
		if escaped {
			// JS non-Unicode identity escapes may precede a surrogate.
			out = out[:len(out)-1]
		}
		high, low := utf16.EncodeRune(value)
		out = fmt.Appendf(out, "\\u%04x\\u%04x", high, low)
		escaped = false
	}
	return string(out)
}

type wordReplaceMatch struct {
	start, end int
	text       []uint16
}

func (budget *wordRegexBudget) replacements(re *regexp2.Regexp, input []uint16, template []wordReplacementPart) ([]wordReplaceMatch, error) {
	budget.units += len(input)
	if err := budget.limit(re); err != nil {
		return nil, err
	}
	runes := make([]rune, len(input))
	for i, unit := range input {
		runes[i] = rune(unit)
	}
	var matches []wordReplaceMatch
	for match, err := re.FindRunesMatch(runes); ; match, err = re.FindNextMatch(match) {
		if err != nil {
			// Engine errors may include paragraph text.
			return nil, errWordRegexBudget
		}
		if match == nil {
			return matches, budget.check()
		}
		budget.matches++
		text, err := budget.expand(template, input, match)
		if err != nil {
			return nil, err
		}
		if err := budget.limit(re); err != nil {
			return nil, err
		}
		matches = append(matches, wordReplaceMatch{match.RuneIndex, match.RuneIndex + match.RuneLength, text})
	}
}

func (budget *wordRegexBudget) contains(re *regexp2.Regexp, text string) (bool, error) {
	units := utf16.Encode([]rune(text))
	budget.units += len(units)
	budget.matches++
	if err := budget.limit(re); err != nil {
		return false, err
	}
	runes := make([]rune, len(units))
	for i, unit := range units {
		runes[i] = rune(unit)
	}
	matched, err := re.MatchRunes(runes)
	if err != nil {
		return false, errWordRegexBudget
	}
	return matched, budget.check()
}

var wordReplaceGroup = regexp.MustCompile(`\$(\$|&|[1-9][0-9]?)`)

type wordReplacementPart struct {
	text  []uint16
	group int
}

func compileWordReplacement(with string) ([]wordReplacementPart, error) {
	if len(with) > wordReplacementBytes {
		return nil, errWordRegexBudget
	}
	var out []wordReplacementPart
	offset := 0
	for _, loc := range wordReplaceGroup.FindAllStringIndex(with, -1) {
		if loc[0] > offset {
			out = append(out, wordReplacementPart{text: utf16.Encode([]rune(with[offset:loc[0]])), group: -1})
		}
		placeholder := with[loc[0]+1 : loc[1]]
		switch placeholder {
		case "$":
			out = append(out, wordReplacementPart{text: []uint16{'$'}, group: -1})
		case "&":
			out = append(out, wordReplacementPart{group: 0})
		default:
			number := int(placeholder[0] - '0')
			if len(placeholder) == 2 {
				number = number*10 + int(placeholder[1]-'0')
			}
			out = append(out, wordReplacementPart{group: number})
		}
		offset = loc[1]
	}
	if offset < len(with) {
		out = append(out, wordReplacementPart{text: utf16.Encode([]rune(with[offset:])), group: -1})
	}
	return out, nil
}

func (budget *wordRegexBudget) expand(template []wordReplacementPart, input []uint16, match *regexp2.Match) ([]uint16, error) {
	var result []uint16
	for _, part := range template {
		units := part.text
		if part.group >= 0 {
			if group := match.GroupByNumber(part.group); group != nil && len(group.Captures) > 0 {
				units = input[group.RuneIndex : group.RuneIndex+group.RuneLength]
			}
		}
		budget.units += len(units)
		if len(result)+len(units) > wordMaxTextUnits || budget.units > wordRegexTotalUnits {
			return nil, errWordRegexBudget
		}
		result = append(result, units...)
	}
	return result, nil
}
