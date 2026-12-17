package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelContextCapacityConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		invalid bool
	}{
		{"", 0, false}, {"  context_window_tokens: 32768\n", 32768, false}, {"  context_window_tokens: -1\n", 0, true},
	} {
		path := filepath.Join(t.TempDir(), "boba.yaml")
		input := "llm:\n  provider: openai-compatible\n  base_url: https://example.com/v1\n  model: test\n  api_key_env: TEST_KEY\n" + tc.value
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path, nil, "")
		if (err != nil) != tc.invalid || err == nil && cfg.LLM.ContextWindowTokens != tc.want {
			t.Fatalf("capacity %q: %v", tc.value, err)
		}
	}
}

func TestContextConfig(t *testing.T) {
	for _, tc := range []struct {
		name, yaml     string
		disabled, fail bool
	}{
		{"omitted", "logging: {level: info}", true, false},
		{"valid", "context: {token_budget: 8192, response_token_reserve: 1024}", false, false},
		{"null", "context: null", false, true},
		{"missing reserve", "context: {token_budget: 8192}", false, true},
		{"zero reserve", "context: {token_budget: 8192, response_token_reserve: 0}", false, true},
		{"negative budget", "context: {token_budget: -3, response_token_reserve: 1}", false, true},
		{"reserve equal to budget", "context: {token_budget: 8, response_token_reserve: 8}", false, true},
		{"noninteger", "context: {token_budget: 8192.5, response_token_reserve: 1024}", false, true},
		{"quoted integer", "context: {token_budget: '8192', response_token_reserve: 1024}", false, true},
		{"overflow", "context: {token_budget: 999999999999999999999999, response_token_reserve: 1}", false, true},
		{"unknown field", "context: {token_budget: 8192, response_token_reserve: 1024, extra: 1}", false, true},
		{"duplicate", "context: {token_budget: 8, token_budget: 9, response_token_reserve: 1}", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boba.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path, nil, "")
			if (err != nil) != tc.fail {
				t.Fatalf("error=%v, want failure=%v", err, tc.fail)
			}
			if err == nil && (cfg.Context == nil) != tc.disabled {
				t.Fatalf("context=%+v", cfg.Context)
			}
			if tc.name == "valid" && *cfg.Context != (Context{8192, 1024}) {
				t.Fatalf("context=%+v", cfg.Context)
			}
		})
	}
}
