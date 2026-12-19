package llm

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrAuthentication = errors.New("provider authentication failed; check the configured API key and account permissions")
	ErrInvalidRequest = errors.New("invalid provider request; check the model and message")
	ErrRateLimited    = errors.New("provider rate limit exceeded; try again later")
	ErrUnavailable    = errors.New("provider unavailable; check connectivity or try again later")
	ErrTimeout        = errors.New("provider request timed out; check connectivity or increase llm.timeout")
	ErrCanceled       = errors.New("provider request canceled")
	ErrProvider       = errors.New("provider request failed")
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
)

func (e *ProviderError) Error() string {
	if e.Message == "" {
		return e.Category.Error()
	}
	return e.Category.Error() + ": " + e.Message
}

func (e *ProviderError) Unwrap() error { return e.Category }
