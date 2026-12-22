package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceConfiguration(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "boba.yaml")
	if err := os.WriteFile(configPath, []byte("workspace:\n  root: project\n  filesystem:\n    enabled: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.Root != project || !cfg.Workspace.Filesystem.Enabled || cfg.Workspace.Git.Enabled {
		t.Fatalf("workspace=%+v", cfg.Workspace)
	}
	if root, err := cfg.Workspace.ResolveRoot(); err != nil || root == "" {
		t.Fatalf("root=%q error=%v", root, err)
	}
	for _, input := range []string{"workspace:\n  git:\n    enabled: true\n", "workspace:\n  root: .\n  filesystem:\n    unknown: true\n", "workspace:\n  root: '  '\n"} {
		if err := os.WriteFile(configPath, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(configPath, nil, ""); err == nil {
			t.Fatalf("accepted invalid config %q", input)
		}
	}
}

func TestLoad(t *testing.T) {
	for _, tt := range []struct {
		name, yaml, env, flag, want string
		wantErr                     bool
	}{
		{name: "defaults", want: "info"},
		{name: "empty", yaml: "# empty", want: "info"},
		{name: "file", yaml: "logging:\n  level: warn\n", want: "warn"},
		{name: "environment", yaml: "logging:\n  level: warn\n", env: "ERROR", want: "error"},
		{name: "flag", env: "warn", flag: "debug", want: "debug"},
		{name: "all sources", yaml: "logging:\n  level: warn\n", env: "error", flag: "info", want: "info"},
		{name: "unknown key", yaml: "api_key: secret-sentinel", wantErr: true},
		{name: "unknown nested key", yaml: "logging:\n  token: secret-sentinel", wantErr: true},
		{name: "malformed", yaml: "logging: [secret-sentinel", wantErr: true},
		{name: "wrong type", yaml: "logging: secret-sentinel", wantErr: true},
		{name: "duplicate key", yaml: "logging: {}\nlogging: {}", wantErr: true},
		{name: "multiple documents", yaml: "logging: {}\n---\nlogging: {}", wantErr: true},
		{name: "invalid file level", yaml: "logging:\n  level: secret-sentinel", wantErr: true},
		{name: "invalid environment", env: "secret-sentinel", wantErr: true},
		{name: "invalid flag", flag: "secret-sentinel", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var path string
			if tt.yaml != "" {
				path = filepath.Join(t.TempDir(), "boba.yaml")
				if err := os.WriteFile(path, []byte(tt.yaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load(path, func(key string) string {
				if key != "BOBA_LOG_LEVEL" {
					t.Fatalf("unexpected environment lookup: %s", key)
				}
				return tt.env
			}, tt.flag)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v; want error %v", err, tt.wantErr)
			}
			if err != nil {
				if strings.Contains(err.Error(), "secret-sentinel") {
					t.Fatalf("configuration value leaked: %v", err)
				}
				return
			}
			if cfg.Logging.Level != tt.want {
				t.Fatalf("level = %q; want %q", cfg.Logging.Level, tt.want)
			}
		})
	}
}

func TestMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"), nil, "")
	if err == nil || !strings.Contains(err.Error(), "open configuration") {
		t.Fatalf("error = %v", err)
	}
}

func TestDefaultsAreIndependent(t *testing.T) {
	cfg := Default()
	cfg.Logging.Level = "debug"
	if Default().Logging.Level != "info" {
		t.Fatal("default config was mutated")
	}
}

func TestLLMConfiguration(t *testing.T) {
	valid := "llm:\n  provider: openai-compatible\n  base_url: https://example.com/v1\n  model: test-model\n  api_key_env: TEST_API_KEY\n  timeout: 2s\n"
	for _, tt := range []struct {
		name, data string
		wantErr    bool
	}{
		{"valid", valid, false},
		{"named Groq", strings.Replace(valid, "openai-compatible", "groq", 1), false},
		{"named OpenRouter", strings.Replace(valid, "openai-compatible", "openrouter", 1), false},
		{"missing section", "logging: {}", false},
		{"empty section", "llm: {}", true},
		{"missing provider", strings.Replace(valid, "provider: openai-compatible", "provider: ''", 1), true},
		{"unknown provider", strings.Replace(valid, "openai-compatible", "other", 1), true},
		{"missing model", strings.Replace(valid, "model: test-model", "model: ''", 1), true},
		{"missing URL", strings.Replace(valid, "https://example.com/v1", "''", 1), true},
		{"invalid URL", strings.Replace(valid, "https://example.com/v1", "://bad", 1), true},
		{"URL credentials", strings.Replace(valid, "https://example.com/v1", "https://user:secret-sentinel@example.com/v1", 1), true},
		{"URL query", strings.Replace(valid, "https://example.com/v1", "https://example.com/v1?secret-sentinel", 1), true},
		{"URL fragment", strings.Replace(valid, "https://example.com/v1", "https://example.com/v1#secret-sentinel", 1), true},
		{"empty key reference", strings.Replace(valid, "TEST_API_KEY", "''", 1), true},
		{"invalid key reference", strings.Replace(valid, "TEST_API_KEY", "bad secret-sentinel", 1), true},
		{"invalid duration", strings.Replace(valid, "timeout: 2s", "timeout: secret-sentinel", 1), true},
		{"zero duration", strings.Replace(valid, "timeout: 2s", "timeout: 0s", 1), true},
		{"negative duration", strings.Replace(valid, "timeout: 2s", "timeout: -1s", 1), true},
		{"default duration", strings.Replace(valid, "  timeout: 2s\n", "", 1), false},
		{"unknown field", valid + "  api_key: secret-sentinel\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boba.yaml")
			if err := os.WriteFile(path, []byte(tt.data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path, func(name string) string {
				if name != "BOBA_LOG_LEVEL" {
					t.Error("configuration loader accessed credentials")
				}
				return ""
			}, "")
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-sentinel") {
				t.Fatal("config leaked a value")
			}
			if tt.name == "valid" && (cfg.LLM.Model != "test-model" || cfg.LLM.Timeout != "2s") {
				t.Fatalf("config = %+v", cfg.LLM)
			}
			if tt.name == "default duration" && cfg.LLM.Timeout != "60s" {
				t.Fatal("missing timeout default")
			}
		})
	}
	var missing *LLM
	if err := missing.Validate(); err == nil {
		t.Fatal("run accepted missing LLM config")
	}
}
