// Package permissions defines Boba's provider-independent authorization gates.
package permissions

import (
	"context"
	"errors"
	"maps"
	"regexp"
)

// Decision is the policy outcome for one tool call.
type Decision string

const (
	Deny            Decision = "deny"
	Allow           Decision = "allow"
	RequireApproval Decision = "require_approval"
)

// Config contains exact-name rules and the deny-only fallback.
type Config struct {
	Default Decision
	Tools   map[string]Decision
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidToolName checks the shared registry and policy name syntax.
func ValidToolName(name string) bool { return toolName.MatchString(name) }

// Validate rejects invalid values without exposing config-supplied strings.
func (c Config) Validate() error {
	if c.Default != "" && c.Default != Deny {
		return errors.New("permissions.default must be deny")
	}
	for name, decision := range c.Tools {
		if !ValidToolName(name) {
			return errors.New("permissions.tools requires exact valid tool names")
		}
		switch decision {
		case Allow, Deny, RequireApproval:
		default:
			return errors.New("permissions.tools decisions must be allow, deny, or require_approval")
		}
	}
	return nil
}

// Request identifies a tool resolved by the executor's trusted registry.
type Request struct{ Tool string }

// PolicyEngine decides whether an individual registered tool call may proceed.
type PolicyEngine interface {
	Evaluate(context.Context, Request) (Decision, error)
}

// Policy applies immutable exact-name rules.
type Policy struct{ rules map[string]Decision }

// ExplicitRule reports whether a tool has an exact configured rule.
func (p *Policy) ExplicitRule(name string) bool {
	if p == nil {
		return false
	}
	_, ok := p.rules[name]
	return ok
}

// NewPolicy validates and snapshots the configured rules.
func NewPolicy(cfg Config) (*Policy, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Policy{rules: maps.Clone(cfg.Tools)}, nil
}

// Evaluate defaults to deny when no exact rule matches.
func (p *Policy) Evaluate(ctx context.Context, req Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Deny, err
	}
	if p == nil {
		return Deny, errors.New("policy unavailable")
	}
	if result, ok := p.rules[req.Tool]; ok {
		return result, nil
	}
	return Deny, nil
}
