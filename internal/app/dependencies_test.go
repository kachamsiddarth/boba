package app

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"boba/internal/config"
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

func TestInvalidDependencies(t *testing.T) {
	var logs bytes.Buffer
	if _, err := New(config.Config{}, &logs); err == nil {
		t.Fatal("accepted invalid configuration")
	}
	if _, err := New(config.Default(), nil); err == nil {
		t.Fatal("accepted nil log output")
	}
}
