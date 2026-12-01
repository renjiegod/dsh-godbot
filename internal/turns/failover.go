package turns

import (
	"regexp"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
)

// Trigger is a failover trigger category a Bot's policy can enable
// (contracts/semantics/turns.md §8.3).
type Trigger string

const (
	TriggerTimeout        Trigger = "timeout"
	TriggerAuthentication Trigger = "authentication"
	TriggerQuota          Trigger = "quota"
	TriggerNetwork        Trigger = "network"
	TriggerAgent          Trigger = "agent"
)

// Triggers lists the five categories in the order the code table is consulted.
var Triggers = []Trigger{TriggerTimeout, TriggerAuthentication, TriggerQuota, TriggerNetwork, TriggerAgent}

// triggerCodes is core/failover.js errorCodes; the five sets are disjoint.
var triggerCodes = map[Trigger][]string{
	TriggerTimeout:        {"TIMEOUT", "ETIMEDOUT", "HTTP_408", "HTTP_504"},
	TriggerAuthentication: {"AUTH", "MISSING_CREDENTIAL", "INVALID_CREDENTIAL", "ACCOUNT_SIGN_IN_REQUIRED", "ACCOUNT_SIGNED_OUT", "ACCOUNT_TOKEN_INVALID", "LOCAL_AGENT_SIGNIN", "HTTP_401", "HTTP_403"},
	TriggerQuota:          {"QUOTA", "RATE_LIMIT", "ACCOUNT_QUOTA", "LOCAL_AGENT_QUOTA", "HTTP_429"},
	TriggerNetwork:        {"TRANSPORT", "SERVER", "STREAM_CLOSED", "MALFORMED_RESPONSE", "EMPTY_RESPONSE", "INVALID_RESPONSE", "PI_AI_ERROR", "ECONNRESET", "ECONNREFUSED", "EAI_AGAIN", "ENETUNREACH"},
	TriggerAgent:          {"LOCAL_AGENT_MISSING", "LOCAL_AGENT_EXIT", "LOCAL_AGENT_ERROR", "NO_ADAPTER", "REGISTRATION_DISPOSED", "UNKNOWN_MODEL", "HOSTED_ENGINE_ROUTE"},
}

var (
	// core/turns.js CONTENT_POLICY: an AUTH 403 whose body says this is an audit.
	contentPolicyBody = regexp.MustCompile(`(?i)content[\s_-]?polic|content[\s_-]?violation|content[\s_-]?filter|内容审计|内容安全|风险规则`)
	// core/failover.js: a content refusal never fails over, whatever its code.
	contentRefusal = regexp.MustCompile(`(?i)content[\s_-]?(?:polic|violation|filter)|内容审计|内容安全`)
	timeoutText    = regexp.MustCompile(`(?i)(?:timeout|timed out|deadline exceeded)`)
	// src/drivers/external/agent-errors.js SIGN_IN_TEXT.
	signInText  = regexp.MustCompile(`(?i)not (?:signed|logged) in|login required|sign.?in required|failed to authenticate|authentication[_ ]?(?:failed|required|error)|unauthenticated|unauthorized|\b401\b|oauth (?:session|token|access token)[^.\n]{0,40}(?:expired|revoked|invalid)|token[_ ](?:expired|revoked|invalidated)|refresh[_ ]token[_ ](?:reused|expired|invalidated)|invalid_grant|please (?:run \S+ )?(?:log ?in|sign ?in|re-?authenticate)`)
	expiredText = regexp.MustCompile(`(?i)\b(?:expired (?:token|credentials?|session)|(?:token|credentials?|session) (?:has )?expired)\b`)
	http5xx     = regexp.MustCompile(`^HTTP_5\d\d$`)
)

// messageLimit is turnFailure's 500-character cut of a failure message.
const messageLimit = 500

// normalize is core/turns.js turnFailure as failover classification reads it: the
// code defaults to UNKNOWN, an AUTH 403 audit becomes CONTENT_POLICY, and an AUTH
// message is dropped (providers may echo part of the key). The diagnostics
// redaction turnFailure also applies does not change what the patterns match.
func normalize(failure llm.Failure) (code, message string) {
	code = failure.Code
	if code == "" {
		code = "UNKNOWN"
	}
	raw := strings.TrimSpace(failure.Message)
	if code == "AUTH" && failure.Status == 403 && contentPolicyBody.MatchString(raw) {
		code = "CONTENT_POLICY"
	}
	if code == "AUTH" || raw == "" {
		return code, ""
	}
	if runes := []rune(raw); len(runes) > messageLimit {
		raw = string(runes[:messageLimit])
	}
	return code, raw
}

// FailoverTrigger classifies a turn failure into the trigger a failover policy
// matches, or reports false when no failover may follow (core/failover.js
// failoverReason; turns.md §8.3; SEM-FAIL-001, 008–013). Whether the turn really
// switches also depends on the rules of turns.md §8.1 and §8.2.
func FailoverTrigger(failure llm.Failure) (Trigger, bool) {
	code, message := normalize(failure)
	switch {
	case code == "ABORTED" || code == "CONTENT_POLICY" || code == "CONTENT_REFUSED" || contentRefusal.MatchString(failure.Message):
		return "", false
	}
	generic := code == "UNKNOWN" || code == "LOCAL_AGENT_ERROR" || code == "TRANSPORT"
	if generic && timeoutText.MatchString(message) {
		return TriggerTimeout, true
	}
	if generic && (signInText.MatchString(message) || expiredText.MatchString(message)) {
		return TriggerAuthentication, true
	}
	for _, trigger := range Triggers {
		for _, known := range triggerCodes[trigger] {
			if code == known {
				return trigger, true
			}
		}
	}
	switch status := failure.Status; {
	case status == 401 || status == 403:
		return TriggerAuthentication, true
	case status == 429:
		return TriggerQuota, true
	case status == 408 || status == 504:
		return TriggerTimeout, true
	case status >= 500 && status < 600 || http5xx.MatchString(code):
		return TriggerNetwork, true
	}
	return "", false
}
