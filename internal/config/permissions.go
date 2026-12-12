package config

import (
	"errors"

	"boba/internal/permissions"
	"go.yaml.in/yaml/v3"
)

func loadPermissions(node yaml.Node) (*permissions.Config, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	cfg := &permissions.Config{}
	if node.ShortTag() == "!!null" {
		return cfg, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("permissions must be a mapping")
	}
	seen := map[string]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.ShortTag() != "!!str" || seen[key.Value] {
			return nil, errors.New("invalid or duplicate permissions field")
		}
		seen[key.Value] = true
		switch key.Value {
		case "default":
			if value.ShortTag() != "!!str" || value.Value != string(permissions.Deny) {
				return nil, errors.New("permissions.default must be deny")
			}
			cfg.Default = permissions.Deny
		case "tools":
			if value.Kind != yaml.MappingNode {
				return nil, errors.New("permissions.tools must be a mapping")
			}
			cfg.Tools = make(map[string]permissions.Decision)
			for j := 0; j < len(value.Content); j += 2 {
				name, decision := value.Content[j], value.Content[j+1]
				if name.ShortTag() != "!!str" || decision.ShortTag() != "!!str" {
					return nil, errors.New("permissions.tools requires exact tool names and string decisions")
				}
				if _, duplicate := cfg.Tools[name.Value]; duplicate {
					return nil, errors.New("duplicate tool rule in permissions.tools")
				}
				cfg.Tools[name.Value] = permissions.Decision(decision.Value)
			}
		default:
			return nil, errors.New("unknown permissions configuration field")
		}
	}
	return cfg, cfg.Validate()
}
