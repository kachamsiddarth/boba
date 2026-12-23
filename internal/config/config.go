// Package config loads the configuration supported by the current phase.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"boba/internal/permissions"
	"go.yaml.in/yaml/v3"
)

type Config struct {
	Logging          Logging             `yaml:"logging"`
	LLM              *LLM                `yaml:"llm,omitempty"`
	ProviderProfiles map[string]LLM      `yaml:"provider_profiles,omitempty"`
	Agents           *AgentsConfig       `yaml:"agents,omitempty"`
	Workspace        Workspace           `yaml:"workspace,omitempty"`
	Permissions      *permissions.Config `yaml:"-"`
	Storage          Storage             `yaml:"storage,omitempty"`
	Context          *Context            `yaml:"-"`
	Integrations     Integrations        `yaml:"-"`
	Radar            Radar               `yaml:"radar,omitempty"`
	Skills           Skills              `yaml:"skills,omitempty"`
	MCP              MCP                 `yaml:"mcp,omitempty"`
}

// Workspace controls explicit access to local project data.
type Workspace struct {
	Root       string   `yaml:"root"`
	Filesystem Category `yaml:"filesystem"`
	Git        Category `yaml:"git"`
}

// Category opts into one set of workspace tools.
type Category struct {
	Enabled bool `yaml:"enabled"`
}

// ResolveRoot validates and canonicalizes the user-selected workspace.
func (w Workspace) ResolveRoot() (string, error) {
	if w.Root == "" {
		if w.Filesystem.Enabled || w.Git.Enabled {
			return "", errors.New("workspace.root is required for filesystem or Git tools")
		}
		return "", nil
	}
	absolute, err := filepath.Abs(w.Root)
	if err != nil {
		return "", errors.New("could not resolve workspace.root")
	}
	root, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", errors.New("workspace.root must identify an accessible directory")
	}
	root = filepath.Clean(root)
	if root == filepath.Dir(root) {
		return "", errors.New("workspace.root must be a project directory below the filesystem root")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", errors.New("workspace.root must identify an accessible directory")
	}
	return root, nil
}

// LLM stores a credential reference, never the credential itself.
type LLM struct {
	Provider            string `yaml:"provider"`
	BaseURL             string `yaml:"base_url"`
	Model               string `yaml:"model"`
	APIKeyEnv           string `yaml:"api_key_env"`
	Timeout             string `yaml:"timeout"`
	ContextWindowTokens int    `yaml:"context_window_tokens,omitempty"`
}

func (c *LLM) Validate() error {
	return c.validate(true)
}

func (c *LLM) validate(requireModel bool) error {
	if c == nil {
		return fmt.Errorf("LLM configuration is missing; use --config with an llm section")
	}
	switch c.Provider {
	case "openai-compatible", "groq", "openrouter":
	default:
		return fmt.Errorf("llm.provider must be openai-compatible, groq, or openrouter")
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(c.BaseURL, "#") || u.Opaque != "" {
		return fmt.Errorf("llm.base_url must be HTTP(S), without credentials, query, or fragment")
	}
	if requireModel && strings.TrimSpace(c.Model) == "" {
		return fmt.Errorf("llm.model is required")
	}
	if c.ContextWindowTokens < 0 {
		return errors.New("llm.context_window_tokens must be positive or zero for unknown")
	}
	if !validEnvName(c.APIKeyEnv) {
		return fmt.Errorf("llm.api_key_env must be an environment-variable name, such as BOBA_API_KEY")
	}
	duration, err := time.ParseDuration(c.Timeout)
	if err != nil || duration <= 0 {
		return fmt.Errorf("llm.timeout must be a positive duration, such as 60s")
	}
	return nil
}

func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r != '_' && !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

type Logging struct {
	Level string `yaml:"level"`
}

func Default() Config {
	return Config{Logging: Logging{Level: "info"}, Integrations: defaultIntegrations(), Radar: defaultRadar()}
}

// Load uses flag > environment > explicit YAML file > defaults precedence.
// No config files are discovered implicitly and no credentials are read.
func Load(path string, getenv func(string) string, logLevel string) (Config, error) {
	cfg := Default()
	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return Config{}, fmt.Errorf("open configuration: %w", err)
		}
		defer file.Close()
		decoder := yaml.NewDecoder(file)
		decoder.KnownFields(true)
		// Keep a node to distinguish an absent section from an explicit null.
		wire := struct {
			Config       `yaml:",inline"`
			Permissions  yaml.Node `yaml:"permissions"`
			Context      yaml.Node `yaml:"context"`
			Integrations yaml.Node `yaml:"integrations"`
		}{Config: cfg}
		if err := decoder.Decode(&wire); err != nil && !errors.Is(err, io.EOF) {
			// YAML errors can quote values. Keep file contents out of diagnostics.
			return Config{}, fmt.Errorf("invalid configuration: check YAML syntax, field names, and value types")
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("invalid configuration: expected a single YAML document")
		}
		cfg = wire.Config
		cfg.Permissions, err = loadPermissions(wire.Permissions)
		if err != nil {
			return Config{}, err
		}
		cfg.Context, err = loadContext(wire.Context)
		if err != nil {
			return Config{}, err
		}
		cfg.Integrations, err = loadIntegrations(wire.Integrations)
		if err != nil {
			return Config{}, err
		}
	}
	if getenv != nil {
		if value := getenv("BOBA_LOG_LEVEL"); value != "" {
			cfg.Logging.Level = value
		}
	}
	if logLevel != "" {
		cfg.Logging.Level = logLevel
	}
	cfg.Logging.Level = strings.ToLower(cfg.Logging.Level)
	if cfg.LLM != nil && cfg.LLM.Timeout == "" {
		cfg.LLM.Timeout = "60s"
	}
	for name, profile := range cfg.ProviderProfiles {
		if profile.Timeout == "" {
			profile.Timeout = "60s"
			cfg.ProviderProfiles[name] = profile
		}
	}
	if cfg.Workspace.Root != "" && !filepath.IsAbs(cfg.Workspace.Root) {
		if strings.TrimSpace(cfg.Workspace.Root) == "" || filepath.VolumeName(cfg.Workspace.Root) != "" || strings.HasPrefix(cfg.Workspace.Root, "\\") {
			return Config{}, errors.New("workspace.root must be an absolute path or a path relative to the configuration file")
		}
		absolute, err := filepath.Abs(filepath.Join(filepath.Dir(path), cfg.Workspace.Root))
		if err != nil {
			return Config{}, errors.New("could not resolve workspace.root")
		}
		cfg.Workspace.Root = absolute
	}
	storage, err := cfg.Storage.resolveRelative(path)
	if err != nil {
		return Config{}, err
	}
	cfg.Storage = storage
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if err := c.MCP.Validate(); err != nil {
		return err
	}
	if err := c.Skills.validate(); err != nil {
		return err
	}
	if err := c.Radar.validate(); err != nil {
		return err
	}
	if err := c.Integrations.GitHub.validate(); err != nil {
		return err
	}
	if c.Context != nil {
		if err := c.Context.validate(); err != nil {
			return err
		}
	}
	if c.Storage.Path != "" {
		if err := validateStoragePath(c.Storage.Path); err != nil {
			return err
		}
	}
	if c.Permissions != nil {
		if err := c.Permissions.Validate(); err != nil {
			return err
		}
	}
	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "error":
		if strings.TrimSpace(c.Workspace.Root) == "" && (c.Workspace.Root != "" || c.Workspace.Filesystem.Enabled || c.Workspace.Git.Enabled) {
			return errors.New("workspace.root is required for workspace tools and must not be blank")
		}
		if c.LLM != nil {
			legacy := c.Agents == nil || c.Agents.Orchestrator == nil
			if err := c.LLM.validate(legacy); err != nil {
				return err
			}
		}
		return c.validateAgents()
	default:
		return fmt.Errorf("invalid logging.level: use debug, info, warn, or error")
	}
}
