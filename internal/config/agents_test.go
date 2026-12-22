package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const providerYAML = "provider_profiles:\n  router:\n    provider: openrouter\n    base_url: https://openrouter.ai/api/v1\n    model: router-model\n    api_key_env: OPENROUTER_API_KEY\n"

func loadAgentFixture(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boba.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path, func(name string) string {
		if name != "BOBA_LOG_LEVEL" {
			t.Fatal("configuration accessed a provider credential")
		}
		return ""
	}, "")
}

func TestAgentProfileResolution(t *testing.T) {
	cfg, err := loadAgentFixture(t, providerYAML+`agents:
  orchestrator:
    provider_profile: router
    model: mom-model
    system_prompt: Coordinate
    max_provider_requests: 12
  children:
    reviewer:
      provider_profile: router
      allowed_tools: []
    explorer:
      provider_profile: router
      allowed_tools: [read_file]
`)
	if err != nil {
		t.Fatal(err)
	}
	mom, err := cfg.ResolveOrchestrator()
	if err != nil || mom == nil || mom.Name != "mom" || mom.LLM.Model != "mom-model" ||
		mom.LLM.Timeout != "60s" || mom.LLM.APIKeyEnv != "OPENROUTER_API_KEY" ||
		mom.SystemPrompt != "Coordinate" || mom.MaxProviderRequests != 12 || mom.AllowedTools != nil {
		t.Fatalf("unexpected orchestrator: %+v %v", mom, err)
	}
	children, err := cfg.ResolveChildren()
	if err != nil {
		t.Fatal(err)
	}
	reviewer := children["reviewer"]
	if reviewer.Name != "reviewer" || reviewer.LLM.Model != "router-model" ||
		reviewer.AllowedTools == nil || len(reviewer.AllowedTools) != 0 {
		t.Fatal("child did not inherit the provider or preserve the empty allowlist")
	}
	children["explorer"].AllowedTools[0] = "changed"
	if (*cfg.Agents.Children["explorer"].AllowedTools)[0] != "read_file" {
		t.Fatal("resolved allowlist aliases input")
	}
}

func TestDispatchConfiguration(t *testing.T) {
	const child = "  children:\n    reviewer:\n      provider_profile: router\n      allowed_tools: []\n"
	for _, tc := range []struct {
		name, dispatch string
		want           DispatchLimits
		err            bool
	}{
		{"defaults", "  dispatch: {}\n", DispatchLimits{3, 5}, false},
		{"reduced", "  dispatch: {max_concurrent_children: 1, max_children_per_run: 2}\n", DispatchLimits{1, 2}, false},
		{"invalid concurrency", "  dispatch: {max_concurrent_children: 4}\n", DispatchLimits{}, true},
		{"invalid run limit", "  dispatch: {max_children_per_run: 0}\n", DispatchLimits{}, true},
		{"unknown option", "  dispatch: {random_field: true}\n", DispatchLimits{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadAgentFixture(t, providerYAML+"agents:\n"+child+tc.dispatch)
			if tc.err {
				if err == nil {
					t.Fatal("accepted invalid dispatch config")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if limits, err := cfg.ResolveDispatch(); err != nil || limits != tc.want {
				t.Fatalf("limits=%+v error=%v", limits, err)
			}
		})
	}
}

func TestDefaultAgentProfile(t *testing.T) {
	const legacy = "llm:\n  provider: groq\n  base_url: https://api.groq.com/openai/v1\n  model: groq-model\n  api_key_env: GROQ_API_KEY\n"
	for _, suffix := range []string{"", "agents:\n  orchestrator: {}\n"} {
		cfg, err := loadAgentFixture(t, legacy+suffix)
		if err != nil {
			t.Fatal(err)
		}
		mom, err := cfg.ResolveOrchestrator()
		if err != nil || (suffix == "" && mom != nil) ||
			(suffix != "" && (mom == nil || mom.ProviderProfile != "default" || mom.LLM != *cfg.LLM)) {
			t.Fatalf("unexpected resolution: %+v %v", mom, err)
		}
	}
}

func TestInvalidAgentConfiguration(t *testing.T) {
	const mom = "agents:\n  orchestrator:\n    provider_profile: router\n"
	const child = "agents:\n  children:\n    reviewer:\n      provider_profile: router\n"
	for _, tc := range []struct{ name, yaml, errorText string }{
		{"unknown profile", strings.Replace(providerYAML+mom, "provider_profile: router", "provider_profile: unknown", 1), "unknown provider profile"},
		{"default without LLM", providerYAML + "agents:\n  orchestrator: {}\n", "requires an llm section"},
		{"reserved profile", strings.Replace(providerYAML, "  router:", "  default:", 1), "reserved provider profile"},
		{"missing model", strings.Replace(providerYAML, "    model: router-model\n", "", 1) + mom, "llm.model"},
		{"invalid provider", strings.Replace(providerYAML, "openrouter", "unknown", 1), "llm.provider"},
		{"unknown provider field", providerYAML + "    api_key: secret-sentinel\n", "invalid configuration"},
		{"unknown agents field", providerYAML + "agents:\n  extra: secret-sentinel\n", "invalid configuration"},
		{"unknown agent field", providerYAML + mom + "    extra: secret-sentinel\n", "invalid configuration"},
		{"multiline capability description", providerYAML + child + "      description: |\n        First line\n        Second line\n      allowed_tools: []\n", "agent description"},
		{"zero request limit", providerYAML + mom + "    max_provider_requests: 0\n", "between 1 and 12"},
		{"above request limit", providerYAML + mom + "    max_provider_requests: 13\n", "between 1 and 12"},
		{"duplicate tool", providerYAML + child + "      allowed_tools: [read_file, read_file]\n", "unique exact"},
		{"blank tool", providerYAML + child + "      allowed_tools: ['']\n", "unique exact"},
		{"wildcard tool", providerYAML + child + "      allowed_tools: ['git_*']\n", "unique exact"},
		{"reserved tool", providerYAML + child + "      allowed_tools: [spawn_subagent]\n", "reserved delegation"},
		{"missing child allowlist", providerYAML + child, "explicit allowed_tools"},
		{"null allowlist", providerYAML + child + "      allowed_tools: null\n", "invalid configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadAgentFixture(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.errorText) || strings.Contains(err.Error(), "secret-sentinel") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
