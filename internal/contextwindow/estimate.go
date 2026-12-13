// Package contextwindow selects a provider request view from a conversation.
package contextwindow

import (
	"errors"
	"math"

	"boba/internal/llm"
)

// TokenEstimator supplies additive, nonnegative costs in estimated tokens.
type TokenEstimator interface {
	RequestCost(model string, tools []llm.ToolDefinition) (int, error)
	MessageCost(model string, message llm.Message) (int, error)
}

var errEstimateOverflow = errors.New("context token estimate overflow")
var errNegativeEstimate = errors.New("context estimator returned a negative cost")

func addCosts(total int, costs ...int) (int, error) {
	for _, cost := range costs {
		if cost < 0 {
			return 0, errNegativeEstimate
		}
		if cost > math.MaxInt-total {
			return 0, errEstimateOverflow
		}
		total += cost
	}
	return total, nil
}

// ByteEstimator approximates one token per UTF-8 byte, plus fixed framing:
// 16 per request, 8 per message, 12 per tool call, and 12 per definition.
// It counts raw argument bytes and does not require them to be valid JSON.
// These costs are a conservative heuristic, not a provider token count.
type ByteEstimator struct{}

func (ByteEstimator) RequestCost(model string, tools []llm.ToolDefinition) (int, error) {
	total, err := addCosts(16, len(model))
	if err != nil {
		return 0, err
	}
	for _, tool := range tools {
		total, err = addCosts(total, 12, len(tool.Name), len(tool.Description), len(tool.InputSchema))
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func (ByteEstimator) MessageCost(_ string, m llm.Message) (int, error) {
	total, err := addCosts(8, len(m.Role), len(m.Content), len(m.ToolCallID), len(m.ToolName))
	if err != nil {
		return 0, err
	}
	for _, call := range m.ToolCalls {
		total, err = addCosts(total, 12, len(call.ID), len(call.Name), len(call.Arguments))
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
