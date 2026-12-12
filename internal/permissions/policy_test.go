package permissions

import (
	"context"
	"errors"
	"testing"
)

func TestPolicyExactRulesAndDefaultDeny(t *testing.T) {
	rules := map[string]Decision{"allowed": Allow, "denied": Deny, "ask": RequireApproval}
	p, err := NewPolicy(Config{Tools: rules})
	if err != nil {
		t.Fatal(err)
	}
	rules["allowed"] = Deny
	rules["new_tool"] = Allow
	for name, want := range map[string]Decision{
		"allowed": Allow, "denied": Deny, "ask": RequireApproval, "Allowed": Deny,
		"new_tool": Deny, "unknown": Deny, "": Deny,
	} {
		for i := 0; i < 2; i++ {
			got, err := p.Evaluate(context.Background(), Request{Tool: name})
			if got != want || err != nil {
				t.Errorf("%s = %s, %v; want %s", name, got, err, want)
			}
		}
	}
	empty, err := NewPolicy(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := empty.Evaluate(context.Background(), Request{Tool: "calculator"}); got != Deny || err != nil {
		t.Fatalf("empty policy = %s, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := p.Evaluate(ctx, Request{Tool: "allowed"}); got != Deny || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %s, %v", got, err)
	}
	if got, err := (*Policy)(nil).Evaluate(context.Background(), Request{Tool: "allowed"}); got != Deny || err == nil {
		t.Fatal("unavailable policy did not fail closed")
	}
}

func TestPolicyRejectsInvalidConfig(t *testing.T) {
	for _, cfg := range []Config{
		{Default: Allow}, {Default: RequireApproval}, {Default: "unknown"},
		{Tools: map[string]Decision{"*": Allow}},
		{Tools: map[string]Decision{"tool": "granted"}},
		{Tools: map[string]Decision{"tool": ""}},
	} {
		if p, err := NewPolicy(cfg); p != nil || err == nil {
			t.Fatal("invalid policy accepted")
		}
	}
}
