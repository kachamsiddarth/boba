package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrationsConfig(t *testing.T) {
	for _, test := range []struct {
		name, yaml       string
		enabled, invalid bool
	}{
		{"omitted", "logging: {level: info}", Default().Integrations.GitHub.Enabled, false},
		{"disabled", "integrations: {github: {enabled: false}}", false, false},
		{"valid", "integrations: {github: {enabled: true, credential_profile: local, client_id: fixture-app}}", true, false},
		{"default profile", "integrations: {github: {enabled: true}}", true, false},
		{"obsolete repositories", "integrations: {github: {enabled: true, repositories: [Acme/Boba]}}", false, true},
		{"duplicate entry", "integrations: {github: {}, github: {}}", false, true},
		{"duplicate field", "integrations: {github: {enabled: false, enabled: true}}", false, true},
		{"unknown field", "integrations: {github: {token: secret-marker}}", false, true},
		{"unknown integration", "integrations: {slack: {}}", false, true},
		{"nonboolean", "integrations: {github: {enabled: 'true'}}", false, true},
		{"nonstring profile", "integrations: {github: {credential_profile: 123}}", false, true},
		{"bad profile", "integrations: {github: {credential_profile: 'too many words'}}", false, true},
		{"bad app ID", "integrations: {github: {client_id: 'secret-marker with whitespace'}}", false, true},
		{"empty app ID", "integrations: {github: {client_id: ''}}", false, true},
		{"null", "integrations: null", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boba.yaml")
			if err := os.WriteFile(path, []byte(test.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path, nil, "")
			if (err != nil) != test.invalid || cfg.Integrations.GitHub.Enabled != test.enabled {
				t.Fatalf("config=%+v, err=%v", cfg.Integrations, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-marker") {
				t.Fatal("configuration error exposed a secret")
			}
			if test.name == "valid" && (cfg.Integrations.GitHub.ProfileName() != "local" || cfg.Integrations.GitHub.ClientID != "fixture-app") {
				t.Fatal("configured profile or Client ID was not loaded")
			}
			if test.name == "obsolete repositories" && !strings.Contains(err.Error(), "remove it") {
				t.Fatalf("missing migration guidance: %v", err)
			}
		})
	}
}

func TestGitHubProjectDefaults(t *testing.T) {
	previousID, previousBroker := projectGitHubClientID, projectGitHubBrokerOrigin
	projectGitHubClientID, projectGitHubBrokerOrigin = "fixture-project-app", "https://broker.example"
	t.Cleanup(func() { projectGitHubClientID, projectGitHubBrokerOrigin = previousID, previousBroker })
	for _, test := range []struct {
		name, yaml, clientID, override, wantBroker string
		enabled, wantError                         bool
	}{
		{"no YAML", "", "fixture-project-app", "", "https://broker.example", true, false},
		{"unrelated YAML", "logging: {level: info}", "fixture-project-app", "", "https://broker.example", true, false},
		{"disabled runtime", "integrations: {github: {enabled: false}}", "fixture-project-app", "", "https://broker.example", false, false},
		{"explicit project App", "integrations: {github: {client_id: fixture-project-app}}", "fixture-project-app", "", "https://broker.example", true, false},
		{"custom App requires its own broker", "integrations: {github: {client_id: fixture-custom-app}}", "fixture-custom-app", "", "", true, true},
		{"custom App with broker", "integrations: {github: {client_id: fixture-custom-app}}", "fixture-custom-app", "https://dev.example", "https://dev.example", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var path string
			if test.yaml != "" {
				path = filepath.Join(t.TempDir(), "boba.yaml")
				if err := os.WriteFile(path, []byte(test.yaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load(path, func(name string) string {
				if strings.Contains(name, "GITHUB") {
					t.Fatal("configuration looked up GitHub credentials in the environment")
				}
				return ""
			}, "")
			if err != nil {
				t.Fatal(err)
			}
			github := cfg.Integrations.GitHub
			if github.EffectiveClientID() != test.clientID || github.ProfileName() != "default" || github.Enabled != test.enabled {
				t.Fatal("incorrect effective GitHub configuration")
			}
			broker, err := github.ConnectBroker(test.override)
			if (err != nil) != test.wantError || broker != test.wantBroker {
				t.Fatalf("broker = %q, error = %v", broker, err)
			}
		})
	}
}

func TestGitHubProjectAppSelection(t *testing.T) {
	stock := Default().Integrations.GitHub
	if !stock.UsesProjectApp() || stock.EffectiveClientID() == "" {
		t.Fatal("stock configuration did not select the project App")
	}
	custom := stock
	custom.ClientID = "custom-fixture-app"
	if custom.UsesProjectApp() || custom.EffectiveClientID() != custom.ClientID {
		t.Fatal("custom App was not isolated from the project App")
	}
	stock.Enabled = false
	if stock.UsesProjectApp() {
		t.Fatal("disabled GitHub integration still opted into the project App's runtime defaults")
	}
}
