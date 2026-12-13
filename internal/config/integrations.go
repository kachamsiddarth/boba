package config

import (
	"errors"

	"boba/internal/authproto"
	"boba/internal/credentials"
	"go.yaml.in/yaml/v3"
)

type Integrations struct {
	GitHub GitHub
}

type GitHub struct {
	Enabled           bool
	CredentialProfile string
	ClientID          string
}

// Release builds can set these public values at link time. The App secret is
// configured independently on the broker.
var (
	projectGitHubClientID     = "Iv23liK1SjCHi6w1hVNV"
	projectGitHubBrokerOrigin string
)

func defaultIntegrations() Integrations {
	return Integrations{GitHub: GitHub{Enabled: authproto.ValidGitHubClientID(projectGitHubClientID)}}
}

// EffectiveClientID identifies the same vault registration in management and run.
func (c GitHub) EffectiveClientID() string {
	if c.ClientID != "" {
		return c.ClientID
	}
	return projectGitHubClientID
}

func (c GitHub) UsesProjectApp() bool {
	return c.Enabled && authproto.ValidGitHubClientID(projectGitHubClientID) && c.EffectiveClientID() == projectGitHubClientID
}

// ConnectBroker resolves a trusted broker for the selected App. A custom App
// requires its own explicit broker, independent of the project's service.
func (c GitHub) ConnectBroker(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if c.ClientID != "" && c.ClientID != projectGitHubClientID {
		return "", errors.New("a custom GitHub App requires --broker")
	}
	if !authproto.ValidGitHubClientID(projectGitHubClientID) || projectGitHubBrokerOrigin == "" {
		return "", errors.New("no default GitHub authentication broker is configured in this build; for development, pass --broker with the trusted HTTPS origin")
	}
	return projectGitHubBrokerOrigin, nil
}

func (c GitHub) validate() error {
	if c.CredentialProfile != "" && !credentials.ValidProfileName(c.CredentialProfile) {
		return errors.New("integrations.github.credential_profile must be a valid profile name")
	}
	if c.ClientID != "" && !authproto.ValidGitHubClientID(c.ClientID) {
		return errors.New("integrations.github.client_id must be a valid GitHub App Client ID")
	}
	return nil
}

func (c GitHub) ProfileName() string {
	if c.CredentialProfile == "" {
		return "default"
	}
	return c.CredentialProfile
}

func loadIntegrations(node yaml.Node) (Integrations, error) {
	cfg := defaultIntegrations()
	if node.Kind == 0 {
		return cfg, nil
	}
	if node.Kind != yaml.MappingNode {
		return cfg, errors.New("integrations must be a mapping")
	}
	if len(node.Content) == 0 {
		return cfg, nil
	}
	if len(node.Content) != 2 || node.Content[0].ShortTag() != "!!str" || node.Content[0].Value != "github" || node.Content[1].Kind != yaml.MappingNode {
		return cfg, errors.New("invalid integrations configuration")
	}
	fields := node.Content[1].Content
	seen := make(map[string]bool, 2)
	for i := 0; i < len(fields); i += 2 {
		key, val := fields[i], fields[i+1]
		if key.ShortTag() != "!!str" || seen[key.Value] {
			return cfg, errors.New("invalid or duplicate integrations.github field")
		}
		seen[key.Value] = true
		switch key.Value {
		case "enabled":
			if val.ShortTag() != "!!bool" || val.Decode(&cfg.GitHub.Enabled) != nil {
				return cfg, errors.New("integrations.github.enabled must be a boolean")
			}
		case "credential_profile":
			if val.ShortTag() != "!!str" || val.Value == "" {
				return cfg, errors.New("integrations.github.credential_profile must be a nonempty string")
			}
			cfg.GitHub.CredentialProfile = val.Value
		case "client_id":
			if val.ShortTag() != "!!str" || !authproto.ValidGitHubClientID(val.Value) {
				return cfg, errors.New("integrations.github.client_id must be a valid GitHub App Client ID")
			}
			cfg.GitHub.ClientID = val.Value
		case "repositories":
			return cfg, errors.New("integrations.github.repositories is no longer supported; remove it to use GitHub's access controls")
		default:
			return cfg, errors.New("unknown integrations.github configuration field")
		}
	}
	if cfg.GitHub.ClientID != "" && !seen["enabled"] {
		cfg.GitHub.Enabled = true
	}
	return cfg, nil
}
