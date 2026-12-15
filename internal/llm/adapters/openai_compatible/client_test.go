package openai_compatible

import (
	"context"
	"encoding/json"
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

const testKey = "credential-sentinel"
const successJSON = `{"choices":[{"message":{"role":"assistant","content":"Go uses implicit interfaces."},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":6,"total_tokens":10}}`

func testConfig(base string) Config {
	return Config{BaseURL: base, Model: "test-model", APIKey: testKey, Timeout: 2 * time.Second}
}

func testRequest() llm.Request {
	return llm.Request{Model: "test-model", Messages: []llm.Message{{Role: llm.RoleUser, Content: "Explain Go"}}}
}

func TestComplete(t *testing.T) {
	for _, suffix := range []string{"/v1", "/v1/", "/v1/chat/completions", "/v1/chat/completions/"} {
		t.Run(suffix, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
					t.Error("incorrect headers")
				}
				var body chatRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model != "test-model" || len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "Explain Go" {
					t.Errorf("unexpected body: %+v", body)
				}
				io.WriteString(w, successJSON)
			}))
			defer server.Close()
			injected := server.Client()
			client, err := NewClient(testConfig(server.URL+suffix), injected)
			if err != nil {
				t.Fatal(err)
			}
			if injected.Timeout != 0 || injected.CheckRedirect != nil {
				t.Fatal("mutated injected client")
			}
			got, err := client.Complete(context.Background(), testRequest())
			if err != nil {
				t.Fatal(err)
			}
			if got.Message.Role != llm.RoleAssistant || got.Message.Content != "Go uses implicit interfaces." || got.FinishReason != "stop" || got.Usage != (llm.Usage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10}) {
				t.Fatalf("response = %+v", got)
			}
		})
	}
}

func TestHTTPFailures(t *testing.T) {
	for _, tt := range []struct {
		status   int
		category error
	}{
		{400, llm.ErrInvalidRequest}, {401, llm.ErrAuthentication}, {403, llm.ErrAuthentication},
		{429, llm.ErrRateLimited}, {500, llm.ErrUnavailable}, {503, llm.ErrUnavailable},
		{404, llm.ErrProvider}, {302, llm.ErrProvider},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
				io.WriteString(w, testKey+" Authorization: Bearer "+testKey)
			}))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(context.Background(), testRequest())
			var providerErr *llm.ProviderError
			if !errors.Is(err, tt.category) || !errors.As(err, &providerErr) || providerErr.StatusCode != tt.status {
				t.Fatalf("error = %v", err)
			}
			if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "Authorization") {
				t.Fatal("secret leaked in error")
			}
			if calls.Load() != 1 {
				t.Fatalf("request count = %d; retries are prohibited", calls.Load())
			}
		})
	}
}

func TestSanitizedProviderDiagnostics(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		body      string
		category  error
		wantText  string
		avoidText []string
	}{
		{"invalid generated tool call", 400, `{"error":{"message":"prompt-secret Authorization: Bearer credential-sentinel","code":"tool_use_failed"}}`, llm.ErrInvalidRequest, "valid response or tool call", []string{"prompt-secret", testKey, "Authorization"}},
		{"invalid request fallback", 400, `{"error":{"message":"private request contents","type":"invalid_request_error","code":null}}`, llm.ErrInvalidRequest, "request format", []string{"private request contents"}},
		{"auth code on bad request", 400, `{"error":{"message":"credential-sentinel","code":"invalid_api_key"}}`, llm.ErrAuthentication, "API key", []string{testKey}},
		{"quota code on bad request", 400, `{"error":{"message":"private quota","code":"insufficient_quota"}}`, llm.ErrRateLimited, "quota", []string{"private quota"}},
		{"authentication", 401, `{"error":{"message":"credential-sentinel invalid key"}}`, llm.ErrAuthentication, "API key", []string{testKey, "invalid key"}},
		{"forbidden account", 403, `{"error":{"message":"private account data"}}`, llm.ErrAuthentication, "account or model permissions", []string{"private account data"}},
		{"rate limited", 429, `{"error":{"message":"private quota data"}}`, llm.ErrRateLimited, "usage limits", []string{"private quota data"}},
		{"server error", 502, `{"error":{"message":"credential-sentinel"}}`, llm.ErrUnavailable, "server error", []string{testKey}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(context.Background(), testRequest())
			var providerErr *llm.ProviderError
			if !errors.Is(err, tt.category) || !errors.As(err, &providerErr) || providerErr.StatusCode != tt.status {
				t.Fatalf("error = %#v", err)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("error %q does not include safe guidance %q", err, tt.wantText)
			}
			for _, forbidden := range tt.avoidText {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("error exposed provider body field %q", forbidden)
				}
			}
		})
	}
}

func TestOversizedErrorBodyIsBoundedAndIgnored(t *testing.T) {
	const sentinel = "private-provider-body-marker"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"tool_use_failed","message":"`+strings.Repeat("x", maxErrorBodyBytes)+sentinel+`"}}`)
	}))
	defer server.Close()
	client, err := NewClient(testConfig(server.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(context.Background(), testRequest())
	if !errors.Is(err, llm.ErrInvalidRequest) || strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "xxxxx") {
		t.Fatalf("oversized provider error was not safely handled: %v", err)
	}
}

func TestMalformedResponses(t *testing.T) {
	for name, body := range map[string]string{
		"invalid JSON":    "not JSON " + testKey,
		"empty choices":   `{"choices":[]}`,
		"missing choices": `{}`,
		"missing content": `{"choices":[{"message":{"role":"assistant"}}]}`,
		"null content":    `{"choices":[{"message":{"role":"assistant","content":null}}]}`,
		"blank content":   `{"choices":[{"message":{"role":"assistant","content":"  "}}]}`,
		"wrong role":      `{"choices":[{"message":{"role":"user","content":"hello"}}]}`,
		"missing role":    `{"choices":[{"message":{"content":"hello"}}]}`,
		"wrong type":      `{"choices":[{"message":{"role":"assistant","content":42}}]}`,
		"trailing JSON":   successJSON + `{}`,
		"oversized":       strings.Repeat("x", maxResponseBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
			defer server.Close()
			client, err := NewClient(testConfig(server.URL), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(context.Background(), testRequest())
			if !errors.Is(err, llm.ErrProvider) {
				t.Fatalf("error = %v", err)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Fatal("response content leaked")
			}
		})
	}
}

func TestConstructorValidation(t *testing.T) {
	for _, base := range []string{"", "://bad", "ftp://host", "https://", "https://user:credential-sentinel@host", "https://host?q=credential-sentinel", "https://host?", "https://host#credential-sentinel", "https://host#", "https://host:bad"} {
		if _, err := NewClient(testConfig(base), nil); err == nil || strings.Contains(err.Error(), testKey) {
			t.Fatalf("unsafe or missing URL error for %q", base)
		}
	}
	for _, tt := range []struct {
		name   string
		change func(*Config)
	}{
		{"model", func(c *Config) { c.Model = " " }},
		{"key", func(c *Config) { c.APIKey = "" }},
		{"header injection", func(c *Config) { c.APIKey = testKey + "\r\nInjected: yes" }},
		{"zero timeout", func(c *Config) { c.Timeout = 0 }},
		{"negative timeout", func(c *Config) { c.Timeout = -time.Second }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig("https://example.com/v1")
			tt.change(&cfg)
			if _, err := NewClient(cfg, nil); err == nil || strings.Contains(err.Error(), testKey) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestRequestValidation(t *testing.T) {
	client, err := NewClient(testConfig("https://example.invalid/v1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []llm.Request{
		{}, {Messages: []llm.Message{{Role: "tool", Content: "hello"}}},
		{Messages: []llm.Message{{Role: llm.RoleUser, Content: " "}}},
		{Model: " ", Messages: testRequest().Messages},
	} {
		if _, err := client.Complete(context.Background(), req); !errors.Is(err, llm.ErrInvalidRequest) {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "body timeout"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if mode == "body timeout" {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				close(started)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			cfg := testConfig(server.URL)
			if mode != "cancel" {
				cfg.Timeout = 100 * time.Millisecond
			}
			client, err := NewClient(cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancel" {
				go func() {
					select {
					case <-started:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			_, err = client.Complete(ctx, testRequest())
			want := llm.ErrTimeout
			if mode == "cancel" {
				want = llm.ErrCanceled
			}
			if !errors.Is(err, want) {
				t.Fatalf("error = %v; want %v", err, want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportErrorsAreSanitized(t *testing.T) {
	client, err := NewClient(testConfig("https://example.invalid/v1"), &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New(testKey) })})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(context.Background(), testRequest())
	if !errors.Is(err, llm.ErrUnavailable) || !strings.Contains(err.Error(), "network request failed") || strings.Contains(err.Error(), testKey) {
		t.Fatalf("error = %v", err)
	}
}

func TestRedirectDoesNotForwardCredentials(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect target must not be called") }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client, err := NewClient(testConfig(source.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Complete(context.Background(), testRequest()); !errors.Is(err, llm.ErrProvider) {
		t.Fatalf("error = %v", err)
	}
}
