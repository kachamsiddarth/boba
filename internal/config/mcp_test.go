package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPConfigValidation(t *testing.T) {
	if Default().MCP.Enabled {
		t.Fatal("MCP enabled by default")
	}
	for _, server := range []MCPServer{
		{Transport: "sse", URL: "https://example.test"},
		{Transport: "stdio"},
		{Transport: "stdio", Command: "fixture", Env: map[string]string{"TOKEN": "literal:invalid"}},
		{Transport: "stdio", Command: "fixture", Env: map[string]string{"Token": "ONE", "TOKEN": "TWO"}},
		{Transport: "streamable_http", URL: "http://example.test"},
		{Transport: "streamable_http", URL: "http://127.0.0.1:8888", BearerTokenEnv: "TOKEN"},
		{Transport: "streamable_http", URL: "https://user:secret@example.test/mcp"},
		{Transport: "streamable_http", URL: "https://example.test/mcp?token=secret"},
		{Transport: "streamable_http", URL: "https://example.test/mcp", Command: "fixture"},
	} {
		cfg := MCP{Enabled: true, Servers: map[string]MCPServer{"fixture": server}}
		if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid configuration produced %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "boba.yaml")
	content := []byte("mcp:\n  enabled: true\n  startup_timeout: 2s\n  servers:\n    local:\n      transport: stdio\n      command: fixture\n      env:\n        PEER_ENV: LOCAL_REF\n    remote:\n      enabled: false\n      transport: streamable_http\n      url: https://example.test/mcp\n      bearer_token_env: REMOTE_REF\n")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, nil, "")
	if err != nil || !cfg.MCP.Enabled || len(cfg.MCP.Servers) != 2 || cfg.MCP.Servers["remote"].IsEnabled() || !cfg.MCP.Servers["local"].IsEnabled() {
		t.Fatalf("invalid decoded config: %+v, %v", cfg.MCP, err)
	}
}
