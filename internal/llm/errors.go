package llm

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrAuthentication  = errors.New("provider authentication failed; check the configured API key and account permissions")
	ErrInvalidRequest  = errors.New("invalid provider request; check the model and message")
	ErrRateLimited     = errors.New("provider rate limit exceeded; try again later")
	ErrUnavailable     = errors.New("provider unavailable; check connectivity or try again later")
	ErrTimeout         = errors.New("provider request timed out; check connectivity or increase llm.timeout")
	ErrCanceled        = errors.New("provider request canceled")
	ErrProvider        = errors.New("provider request failed")
	ErrInvalidResponse = fmt.Errorf("%w: invalid provider response", ErrProvider)
	// ErrToolGeneration means the provider rejected its own generated output.
	ErrToolGeneration = fmt.Errorf("%w: the model could not produce a valid response or tool call", ErrInvalidRequest)
)

// ProviderError exposes safe diagnostics, never a provider body or transport error.
type ProviderError struct {
	Category       error
	StatusCode     int
	Message        string
	RetryAfter     time.Duration
	RateLimitScope RateLimitScope
}

// RateLimitScope identifies a provider quota only when the response provides
// enough safe metadata to classify it.
type RateLimitScope string

const (
	RateLimitUnknown           RateLimitScope = "unknown"
	RateLimitRequestsPerMinute RateLimitScope = "requests_per_minute"
	RateLimitTokensPerMinute   RateLimitScope = "tokens_per_minute"
	RateLimitRequestsPerDay    RateLimitScope = "requests_per_day"
	RateLimitTokensPerDay      RateLimitScope = "tokens_per_day"
	RateLimitDailyQuota        RateLimitScope = "daily_quota"
	RateLimitUsageQuota        RateLimitScope = "usage_quota"
)

// QuotaExhausted reports scopes that are ineligible for a short retry.
func (scope RateLimitScope) QuotaExhausted() bool {
	return scope == RateLimitUsageQuota || scope == RateLimitDailyQuota ||
		scope == RateLimitRequestsPerDay || scope == RateLimitTokensPerDay
}

func (e *ProviderError) Error() string {
	category := e.Category.Error()
	if e.Category == ErrRateLimited && e.RateLimitScope.QuotaExhausted() {
		category = "provider quota exceeded"
	}
	if e.Category == ErrToolGeneration {
		category = "provider rejected generated output because the model could not produce a valid response or tool call"
	}
	if e.Message == "" {
		return category
	}
	return category + ": " + e.Message
}

func (e *ProviderError) Unwrap() error { return e.Category }
