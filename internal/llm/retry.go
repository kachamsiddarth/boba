package llm

import (
	"context"
	"time"
)

// RetryNotice contains safe metadata for a provider retry in progress.
type RetryNotice struct {
	Delay time.Duration
	Scope RateLimitScope
}

type retryObserverKey struct{}

func WithRetryObserver(ctx context.Context, observe func(RetryNotice)) context.Context {
	return context.WithValue(ctx, retryObserverKey{}, observe)
}

func ReportRetry(ctx context.Context, retry RetryNotice) {
	if observe, ok := ctx.Value(retryObserverKey{}).(func(RetryNotice)); ok && observe != nil {
		observe(retry)
	}
}
