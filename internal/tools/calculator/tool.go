// Package calculator provides a bounded arithmetic tool.
package calculator

import (
	"context"
	"encoding/json"
	"math/big"
)

// Tool evaluates decimal arithmetic without external processes.
type Tool struct{}

func (Tool) Name() string { return "calculator" }
func (Tool) Description() string {
	return "Evaluate decimal arithmetic with +, -, *, /, and parentheses."
}
func (Tool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["expression"],"properties":{"expression":{"type":"string","minLength":1,"maxLength":1024}},"additionalProperties":false}`)
}

func (Tool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var input struct {
		Expression string `json:"expression"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", err
	}
	value, err := evaluate(input.Expression)
	if err != nil {
		return "", err
	}
	return format(value), ctx.Err()
}

func format(value *big.Rat) string {
	if digits, exact := value.FloatPrec(); exact {
		return value.FloatString(digits)
	}
	return value.RatString() + " (approximately " + value.FloatString(18) + ")"
}
