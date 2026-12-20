package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestTUIDebugBufferRetainsOnlyRecentProviderFailures(t *testing.T) {
	var buffer tuiProviderLog
	logger := slog.New(slog.NewJSONHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logger.Debug("unrelated event", "text", "private-prompt")
	logger.Debug("provider request failed", "stage", "placeholder", "text", strings.Repeat("x", 9<<10))
	for index := range maxTUIProviderEvents + 2 {
		logger.Debug("provider request failed", "stage", "http_status", "http_status", 400, "request_id", fmt.Sprintf("req_%08d", index))
	}
	var out bytes.Buffer
	buffer.flush(&out)
	if strings.Count(out.String(), "\n") != maxTUIProviderEvents ||
		strings.Contains(out.String(), "private-prompt") || strings.Contains(out.String(), "placeholder") ||
		strings.Contains(out.String(), "req_00000001") || !strings.Contains(out.String(), "req_00000002") ||
		!strings.Contains(out.String(), "req_00000033") {
		t.Fatal("incorrect TUI debug output")
	}
	out.Reset()
	buffer.flush(&out)
	if out.Len() != 0 {
		t.Fatal("flushed events were retained")
	}
}
