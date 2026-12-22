package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
)

func TestLogging(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error"} {
		t.Run(level, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := config.Default()
			cfg.Logging.Level = level
			previous := slog.Default()
			application, err := New(cfg, &logs)
			if err != nil {
				t.Fatal(err)
			}
			if slog.Default() != previous {
				t.Fatal("constructor changed global logger")
			}
			if got := application.Version(context.Background()); got != "dev" {
				t.Fatalf("version = %q", got)
			}
			if level != "debug" {
				if logs.Len() != 0 {
					t.Fatalf("unexpected logs: %s", &logs)
				}
				return
			}
			var event map[string]any
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
				t.Fatal(err)
			}
			if event["level"] != "DEBUG" || event["msg"] != "version requested" || event["version"] != "dev" {
				t.Fatalf("unexpected log event: %v", event)
			}
		})
	}
}

func TestProviderConstruction(t *testing.T) {
	application, err := New(config.Default(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := application.BuildRunService(nil, nil, nil, nil); err == nil {
		t.Fatal("missing config accepted")
	}
	cfg := &config.LLM{Provider: "openai-compatible", BaseURL: "https://example.invalid/v1", Model: "model", APIKeyEnv: "BOBA_TEST_KEY", Timeout: "1s"}
	if _, err := application.BuildRunService(cfg, func(name string) string {
		if name != cfg.APIKeyEnv {
			t.Fatalf("unexpected secret lookup: %s", name)
		}
		return ""
	}, nil, nil); !errors.Is(err, llm.ErrAuthentication) || !strings.Contains(err.Error(), "BOBA_TEST_KEY") {
		t.Fatalf("error = %v", err)
	}
	for _, provider := range []string{"openai-compatible", "groq", "openrouter"} {
		t.Run(provider, func(t *testing.T) {
			cfg.Provider = provider
			if provider == "openrouter" {
				cfg.BaseURL, cfg.APIKeyEnv = "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"
			}
			service, err := application.BuildRunService(cfg, func(name string) string {
				if name != cfg.APIKeyEnv {
					t.Fatalf("unexpected credential lookup: %s", name)
				}
				return "credential-sentinel"
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
		})
	}
}

func TestInvalidDependencies(t *testing.T) {
	var logs bytes.Buffer
	if _, err := New(config.Config{}, &logs); err == nil {
		t.Fatal("accepted invalid configuration")
	}
	if _, err := New(config.Default(), nil); err == nil {
		t.Fatal("accepted nil log output")
	}
}
