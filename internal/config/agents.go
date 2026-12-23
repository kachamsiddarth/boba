package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"boba/internal/agent"
	"boba/internal/permissions"
	"boba/internal/skills"
	"go.yaml.in/yaml/v3"
)

type AgentsConfig struct {
	Orchestrator *AgentConfig           `yaml:"orchestrator,omitempty"`
	Children     map[string]AgentConfig `yaml:"children,omitempty"`
	Dispatch     *DispatchConfig        `yaml:"dispatch,omitempty"`
}

type DispatchConfig struct {
	MaxConcurrentChildren *int `yaml:"max_concurrent_children,omitempty"`
	MaxChildrenPerRun     *int `yaml:"max_children_per_run,omitempty"`
}

type DispatchLimits struct{ Concurrent, PerRun int }

func (c Config) ResolveDispatch() (DispatchLimits, error) {
	if c.Agents == nil || c.Agents.Dispatch == nil {
		return DispatchLimits{}, nil
	}
	limits := DispatchLimits{Concurrent: 3, PerRun: 5}
	if value := c.Agents.Dispatch.MaxConcurrentChildren; value != nil {
		limits.Concurrent = *value
	}
	if value := c.Agents.Dispatch.MaxChildrenPerRun; value != nil {
		limits.PerRun = *value
	}
	if limits.Concurrent < 1 || limits.Concurrent > 3 || limits.PerRun < 1 || limits.PerRun > 5 {
		return DispatchLimits{}, errors.New("agents.dispatch requires 1–3 concurrent children and 1–5 children per run")
	}
	if len(c.Agents.Children) == 0 {
		return DispatchLimits{}, errors.New("agents.dispatch requires a configured child")
	}
	return limits, nil
}

type AgentConfig struct {
	Name                string    `yaml:"name,omitempty"`
	Description         string    `yaml:"description,omitempty"`
	ProviderProfile     string    `yaml:"provider_profile,omitempty"`
	Model               string    `yaml:"model,omitempty"`
	SystemPrompt        string    `yaml:"system_prompt,omitempty"`
	AllowedTools        *[]string `yaml:"allowed_tools,omitempty"`
	AllowedSkills       *[]string `yaml:"allowed_skills,omitempty"`
	MaxProviderRequests *int      `yaml:"max_provider_requests,omitempty"`
}

// UnmarshalYAML distinguishes omitted restrictions from explicit null.
func (a *AgentConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("agent must be a mapping")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.ShortTag() != "!!str" || seen[key.Value] {
			return errors.New("invalid or duplicate agent field")
		}
		seen[key.Value] = true
		var target any
		tag := "!!str"
		switch key.Value {
		case "name":
			target = &a.Name
		case "description":
			target = &a.Description
		case "provider_profile":
			target = &a.ProviderProfile
		case "model":
			target = &a.Model
		case "system_prompt":
			target = &a.SystemPrompt
		case "allowed_tools":
			tag, target = "!!seq", &a.AllowedTools
			for _, item := range value.Content {
				if item.ShortTag() != "!!str" {
					return errors.New("allowed_tools requires tool names")
				}
			}
		case "allowed_skills":
			tag, target = "!!seq", &a.AllowedSkills
			for _, item := range value.Content {
				if item.ShortTag() != "!!str" {
					return errors.New("allowed_skills requires skill names")
				}
			}
		case "max_provider_requests":
			tag, target = "!!int", &a.MaxProviderRequests
		default:
			return errors.New("unknown agent field")
		}
		if value.ShortTag() != tag || value.Decode(target) != nil {
			return errors.New("invalid agent field type")
		}
		if (key.Value == "provider_profile" || key.Value == "model") && strings.TrimSpace(value.Value) == "" {
			return errors.New("agent provider profile and model overrides must not be blank")
		}
	}
	return nil
}

// ResolvedAgent is a snapshot. A nil AllowedTools slice inherits the global
// policy; an empty non-nil slice allows no tools. A zero request limit uses
// the existing runtime default.
type ResolvedAgent struct {
	Name, Description, ProviderProfile, SystemPrompt string
	LLM                                              LLM
	AllowedTools                                     []string
	AllowedSkills                                    []string
	MaxProviderRequests                              int
}

func (c Config) ResolveOrchestrator() (*ResolvedAgent, error) {
	if c.Agents == nil || c.Agents.Orchestrator == nil {
		return nil, nil
	}
	result, err := c.resolveAgent("mom", *c.Agents.Orchestrator, false)
	if err != nil {
		return nil, fmt.Errorf("agents.orchestrator: %w", err)
	}
	return &result, nil
}

func (c Config) ResolveChildren() (map[string]ResolvedAgent, error) {
	if c.Agents == nil || len(c.Agents.Children) == 0 {
		return nil, nil
	}
	result := make(map[string]ResolvedAgent, len(c.Agents.Children))
	for _, id := range slices.Sorted(maps.Keys(c.Agents.Children)) {
		if !permissions.ValidToolName(id) {
			return nil, errors.New("invalid agent child ID")
		}
		child, err := c.resolveAgent(id, c.Agents.Children[id], true)
		if err != nil {
			return nil, fmt.Errorf("agents.children.%s: %w", id, err)
		}
		result[id] = child
	}
	return result, nil
}

func (c Config) resolveAgent(id string, input AgentConfig, child bool) (ResolvedAgent, error) {
	profile := input.ProviderProfile
	if profile == "" {
		profile = "default"
	}
	var provider LLM
	if profile == "default" {
		if c.LLM == nil {
			return ResolvedAgent{}, errors.New("the default provider profile requires an llm section")
		}
		provider = *c.LLM
	} else {
		var ok bool
		provider, ok = c.ProviderProfiles[profile]
		if !ok {
			return ResolvedAgent{}, errors.New("unknown provider profile")
		}
	}
	if input.Model != "" {
		provider.Model = input.Model
	}
	if err := provider.Validate(); err != nil {
		return ResolvedAgent{}, err
	}
	if len(input.Description) > 240 || strings.ContainsAny(input.Description, "\r\n") {
		return ResolvedAgent{}, errors.New("agent description must be a single line of at most 240 bytes")
	}
	result := ResolvedAgent{Name: input.Name, Description: input.Description, ProviderProfile: profile, LLM: provider, SystemPrompt: input.SystemPrompt}
	if result.Name == "" {
		result.Name = id
	}
	if input.MaxProviderRequests != nil {
		result.MaxProviderRequests = *input.MaxProviderRequests
		if result.MaxProviderRequests < 1 || result.MaxProviderRequests > agent.MaxCodingProviderRequests {
			return ResolvedAgent{}, fmt.Errorf("max_provider_requests must be between 1 and %d", agent.MaxCodingProviderRequests)
		}
	}
	if child && input.AllowedTools == nil {
		return ResolvedAgent{}, errors.New("child requires an explicit allowed_tools list")
	}
	if input.AllowedTools != nil {
		result.AllowedTools = make([]string, 0, len(*input.AllowedTools))
		seen := make(map[string]bool)
		for _, name := range *input.AllowedTools {
			if !permissions.ValidToolName(name) || strings.EqualFold(name, "spawn_subagent") || seen[name] {
				return ResolvedAgent{}, errors.New("allowed_tools requires unique exact tool names and excludes the reserved delegation tool")
			}
			seen[name] = true
			result.AllowedTools = append(result.AllowedTools, name)
		}
	}
	if input.AllowedSkills != nil {
		result.AllowedSkills = make([]string, 0, len(*input.AllowedSkills))
		seen := make(map[string]bool)
		for _, name := range *input.AllowedSkills {
			if !skills.ValidName(name) || seen[name] {
				return ResolvedAgent{}, errors.New("allowed_skills requires unique exact skill names")
			}
			seen[name] = true
			result.AllowedSkills = append(result.AllowedSkills, name)
		}
	}
	return result, nil
}

func (c Config) validateAgents() error {
	if _, err := c.ResolveDispatch(); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.ProviderProfiles)) {
		if !permissions.ValidToolName(name) || strings.EqualFold(name, "default") {
			return errors.New("invalid or reserved provider profile name")
		}
		profile := c.ProviderProfiles[name]
		if err := profile.validate(false); err != nil {
			return fmt.Errorf("provider_profiles.%s: %w", name, err)
		}
	}
	if _, err := c.ResolveOrchestrator(); err != nil {
		return err
	}
	_, err := c.ResolveChildren()
	return err
}
