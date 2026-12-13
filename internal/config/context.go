package config

import (
	"errors"

	"go.yaml.in/yaml/v3"
)

// Context configures an optional estimated request window.
type Context struct {
	TokenBudget          int
	ResponseTokenReserve int
}

func (c Context) validate() error {
	if c.TokenBudget <= 0 || c.ResponseTokenReserve <= 0 || c.ResponseTokenReserve >= c.TokenBudget {
		return errors.New("context.token_budget and response_token_reserve must be positive, with the reserve smaller than the budget")
	}
	return nil
}

func loadContext(node yaml.Node) (*Context, error) {
	if node.Kind == 0 {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("context must be a mapping")
	}
	var cfg Context
	seen := make(map[string]bool, 2)
	for i := 0; i < len(node.Content); i += 2 {
		key, val := node.Content[i], node.Content[i+1]
		if key.ShortTag() != "!!str" || seen[key.Value] {
			return nil, errors.New("invalid or duplicate context configuration field")
		}
		seen[key.Value] = true
		var target *int
		switch key.Value {
		case "token_budget":
			target = &cfg.TokenBudget
		case "response_token_reserve":
			target = &cfg.ResponseTokenReserve
		default:
			return nil, errors.New("unknown context configuration field")
		}
		if val.ShortTag() != "!!int" || val.Decode(target) != nil {
			return nil, errors.New("context budget and reserve must be integers")
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}
