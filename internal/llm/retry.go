// Provider retry policy and backoff adapted from @deepseek-ai/dsh-llm
// (retry-policy.ts) and @deepseek-ai/dsh-llm-retry 0.2.2-rc.5 (MIT). See
// THIRD_PARTY_NOTICES.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"time"
)

// RetryMode is a provider retry policy's mode.
type RetryMode string

const (
	// RetryNormal retries the listed codes up to MaxRetries times.
	RetryNormal RetryMode = "normal"
	// RetryAlways retries every failure except a caller's abort, without a limit.
	RetryAlways RetryMode = "always"
)

// dsh's defaults (retry-policy.ts).
const (
	DefaultMaxRetries   = 5
	DefaultInitialDelay = 500 * time.Millisecond
	DefaultMaxDelay     = 10 * time.Second
	DefaultJitterRatio  = 0.1
	// maxTimerDelay is dsh-timeout MAX_TIMER_DELAY_MS (2^31-1 ms).
	maxTimerDelay = time.Duration(math.MaxInt32) * time.Millisecond
)

// DefaultRetryableCodes are the codes a normal policy retries unless configured.
var DefaultRetryableCodes = []string{CodeEmptyResponse, CodeRateLimit, CodeServer, CodeTimeout, CodeTransport}

// RetryPolicy is a resolved provider retry policy.
type RetryPolicy struct {
	Mode           RetryMode
	MaxRetries     int      // normal only
	RetryableCodes []string // normal only
	InitialDelay   time.Duration
	MaxDelay       time.Duration
	JitterRatio    float64
}

// RetryPolicyConfig is the configuration form (a provider's `retryPolicy` in
// cordis.patch.yml): {mode, maxRetries, retryableCodes, backoff:{initialDelayMs,
// maxDelayMs, jitterRatio}}.
type RetryPolicyConfig struct {
	Mode           string   `json:"mode" yaml:"mode"`
	MaxRetries     *int     `json:"maxRetries,omitempty" yaml:"maxRetries,omitempty"`
	RetryableCodes []string `json:"retryableCodes,omitempty" yaml:"retryableCodes,omitempty"`
	Backoff        *struct {
		InitialDelayMs *float64 `json:"initialDelayMs,omitempty" yaml:"initialDelayMs,omitempty"`
		MaxDelayMs     *float64 `json:"maxDelayMs,omitempty" yaml:"maxDelayMs,omitempty"`
		JitterRatio    *float64 `json:"jitterRatio,omitempty" yaml:"jitterRatio,omitempty"`
	} `json:"backoff,omitempty" yaml:"backoff,omitempty"`
}

// DefaultRetryPolicy is the policy of a provider that configures none.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{Mode: RetryNormal, MaxRetries: DefaultMaxRetries, RetryableCodes: append([]string(nil), DefaultRetryableCodes...),
		InitialDelay: DefaultInitialDelay, MaxDelay: DefaultMaxDelay, JitterRatio: DefaultJitterRatio}
}

// ResolveRetryPolicy validates a configured policy and fills dsh's defaults. path
// names the setting in errors.
func ResolveRetryPolicy(config *RetryPolicyConfig, path string) (RetryPolicy, error) {
	if config == nil {
		return DefaultRetryPolicy(), nil
	}
	policy := RetryPolicy{InitialDelay: DefaultInitialDelay, MaxDelay: DefaultMaxDelay, JitterRatio: DefaultJitterRatio}
	if config.Backoff != nil {
		if b := config.Backoff.InitialDelayMs; b != nil {
			if math.IsNaN(*b) || math.IsInf(*b, 0) || *b <= 0 || *b > float64(math.MaxInt32) {
				return RetryPolicy{}, fmt.Errorf("%s.backoff.initialDelayMs must be a positive finite number no greater than %d", path, math.MaxInt32)
			}
			policy.InitialDelay = time.Duration(*b * float64(time.Millisecond))
		}
		if b := config.Backoff.MaxDelayMs; b != nil {
			if math.IsNaN(*b) || math.IsInf(*b, 0) || *b <= 0 || *b > float64(math.MaxInt32) {
				return RetryPolicy{}, fmt.Errorf("%s.backoff.maxDelayMs must be a positive finite number no greater than %d", path, math.MaxInt32)
			}
			policy.MaxDelay = time.Duration(*b * float64(time.Millisecond))
		}
		if j := config.Backoff.JitterRatio; j != nil {
			if math.IsNaN(*j) || *j < 0 || *j > 1 {
				return RetryPolicy{}, fmt.Errorf("%s.backoff.jitterRatio must be between 0 and 1", path)
			}
			policy.JitterRatio = *j
		}
	}
	if policy.InitialDelay > policy.MaxDelay {
		return RetryPolicy{}, fmt.Errorf("%s.backoff.initialDelayMs must be less than or equal to maxDelayMs", path)
	}
	switch config.Mode {
	case string(RetryNormal):
		policy.Mode = RetryNormal
		policy.MaxRetries = DefaultMaxRetries
		if config.MaxRetries != nil {
			if *config.MaxRetries < 0 {
				return RetryPolicy{}, fmt.Errorf("%s.maxRetries must be a non-negative safe integer", path)
			}
			policy.MaxRetries = *config.MaxRetries
		}
		policy.RetryableCodes = append([]string(nil), DefaultRetryableCodes...)
		if config.RetryableCodes != nil {
			if len(config.RetryableCodes) == 0 {
				return RetryPolicy{}, fmt.Errorf("%s.retryableCodes must not be empty", path)
			}
			seen := map[string]bool{}
			for _, code := range config.RetryableCodes {
				if code == "" {
					return RetryPolicy{}, fmt.Errorf("%s.retryableCodes must contain only non-empty strings", path)
				}
				if seen[code] {
					return RetryPolicy{}, fmt.Errorf("%s.retryableCodes must not contain duplicates", path)
				}
				seen[code] = true
			}
			policy.RetryableCodes = append([]string(nil), config.RetryableCodes...)
		}
	case string(RetryAlways):
		policy.Mode = RetryAlways
	default:
		return RetryPolicy{}, fmt.Errorf("%s.mode must be \"normal\" or \"always\"", path)
	}
	return policy, nil
}

// Key identifies the policy in retry state (dsh-llm-retry retryPolicyKey); a
// changed policy restarts the retry count.
func (p RetryPolicy) Key() string {
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	var key []any
	if p.Mode == RetryAlways {
		key = []any{p.Mode, ms(p.InitialDelay), ms(p.MaxDelay), p.JitterRatio}
	} else {
		codes := append([]string(nil), p.RetryableCodes...)
		sort.Strings(codes)
		key = []any{p.Mode, p.MaxRetries, codes, ms(p.InitialDelay), ms(p.MaxDelay), p.JitterRatio}
	}
	raw, _ := json.Marshal(key)
	return string(raw)
}

// Backoff is the local delay before retry number retry (1-based): exponential
// from InitialDelay, capped at MaxDelay, with symmetric jitter. random is in [0,1).
func (p RetryPolicy) Backoff(retry int, random float64) time.Duration {
	exponent := retry - 1
	if exponent > 1024 {
		exponent = 1024
	}
	exponential := math.Min(float64(p.InitialDelay)*math.Pow(2, float64(exponent)), float64(p.MaxDelay))
	jitter := 1 - p.JitterRatio + 2*p.JitterRatio*random
	return time.Duration(math.Min(exponential*jitter, float64(p.MaxDelay)))
}

func (p RetryPolicy) retryable(code string) bool {
	if p.Mode == RetryAlways {
		return code != CodeAborted
	}
	for _, listed := range p.RetryableCodes {
		if listed == code {
			return true
		}
	}
	return false
}

// RetryDecision is the outcome of Decide.
type RetryDecision struct {
	Retry bool
	// Attempt is the retry number (1 for the first retry).
	Attempt int
	Delay   time.Duration
}

// Decide applies the policy to a failure after previous retries of the same
// policy (dsh-llm-retry recover): a non-retryable code, an exhausted normal
// policy, or a provider Retry-After beyond MaxDelay under a normal policy give up;
// otherwise the provider's Retry-After is honoured or the local backoff used.
func (p RetryPolicy) Decide(failure *Failure, previous int, random func() float64) RetryDecision {
	if failure == nil || !p.retryable(failure.Code) {
		return RetryDecision{}
	}
	if p.Mode == RetryNormal && previous >= p.MaxRetries {
		return RetryDecision{}
	}
	if random == nil {
		random = rand.Float64
	}
	attempt := previous + 1
	delay := p.Backoff(attempt, random())
	if failure.RetryAfter > 0 {
		if failure.RetryAfter > p.MaxDelay {
			if p.Mode == RetryNormal {
				return RetryDecision{}
			}
		} else {
			delay = failure.RetryAfter
		}
	}
	if delay > maxTimerDelay {
		delay = maxTimerDelay
	}
	return RetryDecision{Retry: true, Attempt: attempt, Delay: delay}
}

// RetryEvent describes one scheduled retry, for callers that record llm/retry.
type RetryEvent struct {
	Attempt int
	Delay   time.Duration
	Failure *Failure
	Policy  RetryPolicy
}

// StreamWithRetry opens a stream, retrying failures that happen before the
// stream exists (the HTTP request and the provider's error status) under the
// policy. It suits one-shot callers such as titles; the agent loop retries whole
// steps itself and records llm/retry events (P2.3). onRetry, when set, is called
// before each wait.
func StreamWithRetry(ctx context.Context, client Client, req Request, policy RetryPolicy, onRetry func(RetryEvent)) (Stream, error) {
	previous := 0
	for {
		stream, err := client.Stream(ctx, req)
		if err == nil {
			return stream, nil
		}
		var failure *Failure
		if !errors.As(err, &failure) || ctx.Err() != nil {
			return nil, err
		}
		decision := policy.Decide(failure, previous, nil)
		if !decision.Retry {
			return nil, err
		}
		if onRetry != nil {
			onRetry(RetryEvent{Attempt: decision.Attempt, Delay: decision.Delay, Failure: failure, Policy: policy})
		}
		timer := time.NewTimer(decision.Delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, transportFailure(ctx, ctx.Err())
		case <-timer.C:
		}
		previous = decision.Attempt
	}
}
