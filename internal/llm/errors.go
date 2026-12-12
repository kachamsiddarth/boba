package llm

import "errors"

var (
	ErrAuthentication = errors.New("provider authentication failed; check the configured API key and account permissions")
	ErrInvalidRequest = errors.New("invalid provider request; check the model and message")
	ErrRateLimited    = errors.New("provider rate limit exceeded; try again later")
	ErrUnavailable    = errors.New("provider unavailable; check connectivity or try again later")
	ErrTimeout        = errors.New("provider request timed out; check connectivity or increase llm.timeout")
	ErrCanceled       = errors.New("provider request canceled")
	ErrProvider       = errors.New("provider request failed")
)

// ProviderError exposes safe diagnostics, never a provider body or transport error.
type ProviderError struct {
	Category   error
	StatusCode int
	Message    string
}

func (e *ProviderError) Error() string {
	if e.Message == "" {
		return e.Category.Error()
	}
	return e.Category.Error() + ": " + e.Message
}

func (e *ProviderError) Unwrap() error { return e.Category }
