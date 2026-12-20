package openai_compatible

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/llm"
)

func TestProviderRateLimitDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, body, want, avoid string
		status                  int
		category                error
		scope                   llm.RateLimitScope
	}{
		{"temporary requests", `{"error":{"message":"Rate limit reached on requests per minute (RPM)","code":"rate_limit_exceeded"}}`,
			"request-per-minute limit was reached; wait for the reset", "daily reset", 429, llm.ErrRateLimited, llm.RateLimitRequestsPerMinute},
		{"temporary tokens", `{"error":{"message":"Rate limit reached on tokens per minute (TPM)"}}`,
			"reduce request size or wait for the reset", "billing", 429, llm.ErrRateLimited, llm.RateLimitTokensPerMinute},
		{"daily requests", `{"error":{"message":"Rate limit reached on requests per day (RPD)"}}`,
			"request-per-day quota was reached; wait for the daily reset", "try again later", 429, llm.ErrRateLimited, llm.RateLimitRequestsPerDay},
		{"daily tokens", `{"error":{"message":"Limit reached on tokens per day (TPD)"}}`,
			"token-per-day quota was reached; wait for the daily reset", "try again later", 429, llm.ErrRateLimited, llm.RateLimitTokensPerDay},
		{"daily quota without units", `{"error":{"message":"Daily quota exceeded"}}`,
			"daily quota was reached; wait for the daily reset", "try again later", 429, llm.ErrRateLimited, llm.RateLimitDailyQuota},
		{"usage quota", `{"error":{"message":"You exceeded your current quota. private-quota-data Authorization: Bearer credential-sentinel","type":"insufficient_quota","code":"insufficient_quota"}}`,
			"check account usage, billing, and limits", "try again later", 429, llm.ErrRateLimited, llm.RateLimitUsageQuota},
		{"credit balance", `{"error":{"code":"credit_balance_exhausted"}}`,
			"check account usage, billing, and limits", "try again later", 429, llm.ErrRateLimited, llm.RateLimitUsageQuota},
		{"spend limit", `{"error":{"code":"project_spend_limit_exceeded"}}`,
			"check account usage, billing, and limits", "try again later", 429, llm.ErrRateLimited, llm.RateLimitUsageQuota},
		{"quota type only", `{"error":{"type":"insufficient_quota","code":null}}`,
			"check account usage, billing, and limits", "try again later", 429, llm.ErrRateLimited, llm.RateLimitUsageQuota},
		{"missing error", `{}`, "check the provider's usage limits", "daily reset", 429, llm.ErrRateLimited, llm.RateLimitUnknown},
		{"malformed JSON", `{"error":{"message":"credential-sentinel`, "check the provider's usage limits", "billing", 429, llm.ErrRateLimited, llm.RateLimitUnknown},
		{"malformed fields", `{"error":{"message":{"header":"Authorization: Bearer credential-sentinel"}}}`,
			"check the provider's usage limits", "billing", 429, llm.ErrRateLimited, llm.RateLimitUnknown},
		{"unknown bad request", `{"error":{"code":"unexpected","message":"requests per day and private-quota-data"}}`,
			"provider rejected the request", "usage limits", 400, llm.ErrInvalidRequest, ""},
		{"unknown status", `{"error":{"code":"unexpected","message":"private-quota-data"}}`,
			"unexpected status", "quota exceeded", 418, llm.ErrProvider, ""},
		{"authentication", `{"error":{"message":"Authorization: Bearer credential-sentinel","code":"invalid_api_key"}}`,
			"check the configured API key", "usage limits", 401, llm.ErrAuthentication, ""},
		{"server failure with quota text", `{"error":{"code":"insufficient_quota"}}`,
			"provider returned a server error", "quota exceeded", 500, llm.ErrUnavailable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-RateLimit-Remaining-Requests", "0")
				w.Header().Set("X-RateLimit-Remaining-Tokens", "0")
				w.Header().Set("X-Request-Id", "private-header-data")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(t.Context(), testRequest())
			var diagnostic *llm.ProviderError
			if !errors.Is(err, tc.category) || !errors.As(err, &diagnostic) ||
				diagnostic.RateLimitScope != tc.scope || diagnostic.StatusCode != tc.status {
				t.Fatalf("wrong classification: %#v", err)
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.avoid) {
				t.Fatalf("unexpected guidance: %s", err)
			}
			for _, secret := range []string{testKey, "Authorization", "Bearer", "private-quota-data", "private-header-data"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("diagnostic exposed %q", secret)
				}
			}
		})
	}
}

func TestGroqRateLimitHeadersUseDocumentedScopes(t *testing.T) {
	client, err := NewClient(testConfig("https://api.groq.com/openai/v1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		header, value string
		want          llm.RateLimitScope
	}{
		{"X-RateLimit-Remaining-Tokens", "0", llm.RateLimitTokensPerMinute},
		{"X-RateLimit-Remaining-Requests", "0", llm.RateLimitRequestsPerDay},
		{"X-RateLimit-Remaining-Requests", "private-header-data", llm.RateLimitUnknown},
	} {
		headers := make(http.Header)
		headers.Set(tc.header, tc.value)
		diagnostic := client.statusError(http.StatusTooManyRequests, errorDetails{}, headers, time.Second)
		if diagnostic.RateLimitScope != tc.want || !errors.Is(diagnostic, llm.ErrRateLimited) ||
			strings.Contains(diagnostic.Error(), "private-header-data") {
			t.Fatalf("%s classified as %#v", tc.header, diagnostic)
		}
		if tc.want == llm.RateLimitRequestsPerDay && (diagnostic.RetryAfter != 0 || !strings.Contains(diagnostic.Error(), "daily reset")) {
			t.Fatalf("daily quota guidance: %#v", diagnostic)
		}
	}
}

func TestProviderRateLimitRetryUsesClassifiedScope(t *testing.T) {
	for _, tc := range []struct {
		name, body, retry string
		wantCalls         int32
		wantRetryAfter    time.Duration
		guidance          string
	}{
		{"temporary retries once", `{"error":{"message":"Request rate limit reached (RPM)"}}`, "0", 2, 0, "wait for the reset"},
		{"zero-delay TPM does not retry", `{"error":{"message":"Token rate limit reached (TPM)"}}`, "0", 1, 0, "wait for the reset"},
		{"long retry hint", `{"error":{"message":"Token rate limit reached (TPM)"}}`, "60", 1, time.Minute, "longer than Boba's automatic retry limit"},
		{"account quota skips retry", `{"error":{"code":"insufficient_quota"}}`, "1", 1, 0, "check account usage, billing, and limits"},
		{"daily quota skips retry", `{"error":{"message":"Rate limit reached (RPD)"}}`, "1", 1, 0, "wait for the daily reset"},
		{"malformed retry header", `{"error":{"message":"Rate limit reached (RPM)"}}`, "credential-sentinel", 1, 0, "wait for the reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", tc.retry)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(t.Context(), testRequest())
			var diagnostic *llm.ProviderError
			if !errors.Is(err, llm.ErrRateLimited) || !errors.As(err, &diagnostic) ||
				calls.Load() != tc.wantCalls || diagnostic.RetryAfter != tc.wantRetryAfter ||
				!strings.Contains(err.Error(), tc.guidance) || strings.Contains(err.Error(), testKey) {
				t.Fatalf("calls = %d, unexpected retry guidance: %#v", calls.Load(), err)
			}
		})
	}
}

func TestTPMRetryHonorsDelayAndCancellation(t *testing.T) {
	for _, cancelDuringWait := range []bool{false, true} {
		name := "waits before retry"
		if cancelDuringWait {
			name = "cancellation stops retry"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			started := time.Now()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"message":"Token rate limit reached (TPM)"}}`)
					return
				}
				if time.Since(started) < time.Second {
					t.Error("provider request retried before the advertised wait")
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Done."}}]}`)
			}))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			notices := 0
			ctx = llm.WithRetryObserver(ctx, func(notice llm.RetryNotice) {
				notices++
				if notice.Scope != llm.RateLimitTokensPerMinute || notice.Delay != time.Second {
					t.Errorf("unexpected retry notice: %+v", notice)
				}
				if cancelDuringWait {
					cancel()
				}
			})
			response, err := client.Complete(ctx, testRequest())
			if cancelDuringWait {
				var diagnostic *llm.ProviderError
				if !errors.Is(err, llm.ErrCanceled) || !errors.As(err, &diagnostic) ||
					diagnostic.RateLimitScope != llm.RateLimitTokensPerMinute || calls.Load() != 1 || notices != 1 {
					t.Fatalf("calls=%d notices=%d err=%v", calls.Load(), notices, err)
				}
			} else if err != nil || response.Message.Content != "Done." || calls.Load() != 2 || notices != 1 {
				t.Fatalf("calls=%d notices=%d err=%v", calls.Load(), notices, err)
			}
		})
	}
}
