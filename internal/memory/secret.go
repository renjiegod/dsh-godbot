// Secret checks adapted from Godbot 0.2.71 core/memory-entries.js looksSecret.
// See THIRD_PARTY_NOTICES.

package memory

import (
	"regexp"
	"strings"
	"unicode"
)

var keyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`),
	regexp.MustCompile(`\b[rs]k_(?:live|test)_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.`),
}

var (
	links    = regexp.MustCompile(`\bhttps?://\S+`)
	longRuns = regexp.MustCompile(`[A-Za-z0-9+=]{32,}`)
	lower    = regexp.MustCompile(`[a-z]`)
	upper    = regexp.MustCompile(`[A-Z]`)
	digit    = regexp.MustCompile(`\d`)
	digits15 = regexp.MustCompile(`\d{15,}`)
	spaced   = regexp.MustCompile(`(\d) (\d)`)
	grouped  = regexp.MustCompile(`(\d{3})-(\d{3})`)

	// The password words, and what after them says the word is not a value given.
	passwordWord = regexp.MustCompile(`(?i)密码|口令|验证码|校验码|\bpassw(?:or)?d\b|\bpwd\b|\bpin(?: code)?\b|\bpass(?:code|phrase)\b|\b(?:otp|cvv|cvc)\b|\b(?:security|verification) code\b`)
	notGiven     = regexp.MustCompile(`(?i)^(?:管理|策略|规则|\s*(?:managers?|polic(?:y|ies)|rules?|resets?|strength|less)\b)`)
	givenVerb    = regexp.MustCompile(`(?i)(?:是|还是|改成|改为|换成|设为|设成|叫|:|：|=|\b(?:is|are|was|remains|stays|becomes)\b|\b(?:set|changed) to\b)\s*\S`)
	givenFor     = regexp.MustCompile(`(?i)为\s*\S`)
	givenUse     = regexp.MustCompile(`用\s*\S`)
	afterEnglish = regexp.MustCompile(`(?i)\b(?:use[sd]?|using|set|sets|chose|chosen|picked|picks)\s+(?:[^\s,.;]+\s+){1,8}?(?:as|for)\s+(?:[\w'-]+\s+){0,3}?(?:passw(?:or)?d|pwd|pin|pass(?:code|phrase)|otp)\b`)
	afterChinese = regexp.MustCompile(`用[^\n,，。;；]{1,40}?(?:当作?|作为?|做)\s*\S{0,6}?(?:密码|口令|验证码)`)
	idLabel      = regexp.MustCompile(`(?i)\bssn\b|\bsocial security\b|\bpassport\b|\btax (?:id|number)\b|\bdriver'?s licen[cs]e\b|\bnational (?:id|insurance)\b|\bid (?:card|number)\b|护照|身份证|社保|税号|驾驶证|驾照`)
	idNumber     = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9-])([a-z]{0,2}\d[\d -]{4,}\d)`)
	dateStart    = regexp.MustCompile(`^\d{4}-\d{1,2}-\d{1,2}(?:\D|$)`)
)

// LooksLikeKey reports a known key format, or a long unbroken run of mixed-case
// letters and digits outside a link.
func LooksLikeKey(text string) bool {
	for _, p := range keyPatterns {
		if p.MatchString(text) {
			return true
		}
	}
	bare := links.ReplaceAllString(text, " ")
	for _, run := range longRuns.FindAllString(bare, -1) {
		if lower.MatchString(run) && upper.MatchString(run) && digit.MatchString(run) {
			return true
		}
	}
	return false
}

// clause is what follows a label up to the end of its clause, at most n runes.
func clause(text string, n int) string {
	var b strings.Builder
	count := 0
	for _, r := range text {
		if strings.ContainsRune("\n.。;；,，", r) || count >= n {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// passwordGiven is PASSWORD_GIVEN: a password word, a few words naming whose or
// where, then the verb that gives its value.
func passwordGiven(text string) bool {
	for _, at := range passwordWord.FindAllStringIndex(text, -1) {
		rest := text[at[1]:]
		word := strings.ToLower(text[at[0]:at[1]])
		if word == "密码" && notGiven.MatchString(rest) || word != "密码" && strings.Contains(word, "pass") && notGiven.MatchString(rest) {
			continue
		}
		window := clause(rest, 40) + firstRunes(rest[len(clause(rest, 40)):], 2)
		if givenVerb.MatchString(window) {
			return true
		}
		// 为 gives a value unless it is part of 因为, 作为, 认为, 成为, 以为, 行为.
		for _, m := range givenFor.FindAllStringIndex(window, -1) {
			before := []rune(window[:m[0]])
			if len(before) == 0 || !strings.ContainsRune("因作认成以行", before[len(before)-1]) {
				return true
			}
		}
		// 用 gives a value unless it is 用户, 用于, 用来, 用途, or names a store.
		for _, m := range givenUse.FindAllStringIndex(window, -1) {
			after := window[m[0]+len("用"):]
			if strings.HasPrefix(after, "户") || strings.HasPrefix(after, "于") || strings.HasPrefix(after, "来") || strings.HasPrefix(after, "途") {
				continue
			}
			if strings.ContainsAny(firstRunes(after, 12), "管存记") {
				continue
			}
			return true
		}
	}
	return false
}

func firstRunes(text string, n int) string {
	r := []rune(text)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// idGiven is ID_GIVEN: an ID number under its label. Dates are no ID.
func idGiven(text string) bool {
	for _, at := range idLabel.FindAllStringIndex(text, -1) {
		rest := text[at[1]:]
		window := clause(rest, 30)
		window += firstRunes(rest[len(window):], 24)
		for _, m := range idNumber.FindAllStringSubmatchIndex(window, -1) {
			number := window[m[4]:m[5]]
			if dateStart.MatchString(strings.TrimLeftFunc(number, unicode.IsLetter)) {
				continue
			}
			return true
		}
	}
	return false
}

// LooksSecret reports a key, a password given as one, a short ID number under its
// label, or 15 digits or more in a row outside a link: what memory never keeps.
func LooksSecret(text string) bool {
	if LooksLikeKey(text) || passwordGiven(text) || afterEnglish.MatchString(text) || afterChinese.MatchString(text) || idGiven(text) {
		return true
	}
	bare := links.ReplaceAllString(text, " ")
	for spaced.MatchString(bare) {
		bare = spaced.ReplaceAllString(bare, "$1$2")
	}
	for grouped.MatchString(bare) {
		next := grouped.ReplaceAllString(bare, "$1$2")
		if next == bare {
			break
		}
		bare = next
	}
	return digits15.MatchString(bare)
}
