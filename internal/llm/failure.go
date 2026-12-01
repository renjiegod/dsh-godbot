// Failure codes and provider error classification adapted from @deepseek-ai/dsh-llm
// and @deepseek-ai/dsh-llm-deepseek 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

package llm

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Failure is a provider or transport failure (dsh-llm types.ts LlmFailure). Code is
// the provider-neutral routing code the retry policy, the turn engine's blocking
// rules and failover classification read; Message is for people.
type Failure struct {
	Message    string        `json:"message"`
	Code       string        `json:"code"`
	Status     int           `json:"status,omitempty"`
	RetryAfter time.Duration `json:"-"`
	RequestID  string        `json:"requestId,omitempty"`
	// OffloadImages is set with IMAGE_OFFLOAD_REQUIRED: how many more of the oldest
	// retained images the route needs offloaded.
	OffloadImages int `json:"offloadImages,omitempty"`
}

func (f *Failure) Error() string {
	if f.Status != 0 {
		return fmt.Sprintf("%s (%d): %s", f.Code, f.Status, f.Message)
	}
	return f.Code + ": " + f.Message
}

// Failure codes the built-in providers and the runtime raise (dsh-llm error.ts
// LLM_FAILURE_CODES; only those Godbot routes on are named here). A provider status
// without a better code is reported as HTTP_<status>.
const (
	CodeAborted               = "ABORTED"
	CodeAccountQuota          = "ACCOUNT_QUOTA"
	CodeAuth                  = "AUTH"
	CodeContentRefused        = "CONTENT_REFUSED"
	CodeContextWindowExceeded = "CONTEXT_WINDOW_EXCEEDED"
	CodeEmptyResponse         = "EMPTY_RESPONSE"
	CodeImageOffloadRequired  = "IMAGE_OFFLOAD_REQUIRED"
	CodeInvalidCredential     = "INVALID_CREDENTIAL"
	CodeInvalidRequest        = "INVALID_REQUEST"
	CodeInvalidResponse       = "INVALID_RESPONSE"
	CodeMalformedResponse     = "MALFORMED_RESPONSE"
	CodeMissingCredential     = "MISSING_CREDENTIAL"
	CodeNoAdapter             = "NO_ADAPTER"
	CodeQuota                 = "QUOTA"
	CodeRateLimit             = "RATE_LIMIT"
	CodeServer                = "SERVER"
	CodeStreamClosed          = "STREAM_CLOSED"
	CodeTimeout               = "TIMEOUT"
	CodeTransport             = "TRANSPORT"
	CodeUnknown               = "UNKNOWN"
	CodeUnknownModel          = "UNKNOWN_MODEL"
	CodeUnsupportedContent    = "UNSUPPORTED_CONTENT"
	// Adapter-specific codes dsh raised from the same seams.
	CodeUnsupportedOption          = "UNSUPPORTED_OPTION"
	CodeUnsupportedReasoningEffort = "UNSUPPORTED_REASONING_EFFORT"
	CodeInvalidReplayState         = "INVALID_REPLAY_STATE"
	CodeFilesAPI                   = "FILES_API"
	CodeInvalidConfig              = "INVALID_CONFIG"
	// CodePiAI is what dsh's pi-ai routes reported for an error text they could not
	// classify. The Go OpenAI clients keep it for the same case so failover and
	// blocking rules see the code they saw on the JS host.
	CodePiAI = "PI_AI_ERROR"
)

// RetryableCodes are the codes a provider retry policy may choose to retry
// (LLM_FAILURE_CODES entries marked retryChoice). Being listed does not make a code
// retried by default.
var RetryableCodes = []string{CodeEmptyResponse, CodeMalformedResponse, CodeQuota, CodeRateLimit, CodeServer, CodeStreamClosed, CodeTimeout, CodeTransport}

// The quota and context-window texts dsh recognizes in a provider error detail
// (dsh-llm error.ts isQuotaExceededError, isContextWindowExceededError), verbatim.
var (
	quotaTexts = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\binsufficient[\s_-]+(?:quota|balance|credits?)\b`),
		regexp.MustCompile(`(?i)\b(?:quota|usage[\s_-]+limit)[\s_-]+(?:exceeded|exhausted|reached)\b`),
		regexp.MustCompile(`(?i)\bexceed(?:ed|s)?[\s_-]+(?:(?:your|the)[\s_-]+)?(?:current[\s_-]+)?quota\b`),
		regexp.MustCompile(`(?i)\b(?:balance|credits?)[\s_-]+(?:exhausted|depleted)\b`),
		regexp.MustCompile(`(?i)\bout[\s_-]+of[\s_-]+(?:credits?|budget)\b`),
	}
	contextWindowTexts = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:^|[^a-z0-9])context[\s_-](?:length|window)[\s_-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[\s_-]exceeded)(?:$|[^a-z0-9])`),
		regexp.MustCompile(`(?i)\b(?:maximum|max)(?:\s+(?:allowed|supported))?\s+context\s+(?:length|window)\b`),
		regexp.MustCompile(`(?i)\b(?:request|prompt|input|messages?)\s+(?:is\s+|are\s+)?too\s+(?:large|long)\s+for\s+(?:(?:this|the)\s+)?(?:model(?:'s)?\s+)?context(?:\s+window)?\b`),
		regexp.MustCompile(`(?i)\b(?:input|prompt|request)\s+(?:is\s+)?too\s+(?:long|large)\s+for\s+(?:this|the)\s+model\b`),
		regexp.MustCompile(`(?i)\b(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is\s+larger\s+than)\b.{0,40}\b(?:the\s+)?(?:model(?:'s)?\s+)?context(?:\s+(?:length|window))?\b`),
	}
	retryAfterSeconds = regexp.MustCompile(`^\d+(?:\.\d+)?$`)
)

func matchesAny(patterns []*regexp.Regexp, text string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

// ClassifyHTTP turns a Messages-protocol error into a Failure, the way dsh's
// Anthropic-wire adapter does (dsh-llm-deepseek transport.ts providerError):
// errType and errCode are the body's error.type and error.code, status is 0 for an
// in-band stream error event.
func ClassifyHTTP(status int, errType, errCode, message string, header http.Header) *Failure {
	if message == "" {
		if status == 0 {
			message = "Messages request failed (stream error)"
		} else {
			message = fmt.Sprintf("Messages request failed (%d)", status)
		}
	}
	detail := errType + " " + errCode + " " + message
	var code string
	switch {
	case status == 401 || status == 403 || errType == "authentication_error" || errType == "permission_error":
		code = CodeAuth
	case matchesAny(quotaTexts, detail) || status == 402:
		code = CodeQuota
	case status == 429 || errType == "rate_limit_error":
		code = CodeRateLimit
	case matchesAny(contextWindowTexts, detail):
		code = CodeContextWindowExceeded
	case status == 400 || status == 413 || errType == "invalid_request_error":
		code = CodeInvalidRequest
	case status >= 500 || errType == "api_error" || errType == "overloaded_error":
		code = CodeServer
	case status == 0:
		code = CodeServer
	default:
		code = "HTTP_" + strconv.Itoa(status)
	}
	failure := &Failure{Message: message, Code: code, Status: status}
	if header != nil {
		failure.RetryAfter = retryAfter(header.Get("retry-after"), time.Now())
		for _, name := range []string{"request-id", "x-request-id", "x-deepseek-request-id"} {
			if id := header.Get(name); id != "" {
				failure.RequestID = id
				break
			}
		}
	}
	return failure
}

// retryAfter reads a Retry-After header: delay seconds or an HTTP date.
func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && retryAfterSeconds.MatchString(value) {
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
