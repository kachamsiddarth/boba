package llm

import (
	"errors"
	"strings"
)

// ErrInvalidTranscript identifies invalid roles or incomplete tool exchanges.
var ErrInvalidTranscript = errors.New("invalid conversation transcript")

// CompletedTurns validates history and returns the leading system message
// count and the exclusive end index of each completed turn.
func CompletedTurns(history []Message) (system int, ends []int, err error) {
	for system < len(history) && history[system].Role == RoleSystem {
		if !plainMessage(history[system]) {
			return 0, nil, ErrInvalidTranscript
		}
		system++
	}
	for i := system; i < len(history); {
		next, err := consumeTurn(history, i, false)
		if err != nil {
			return 0, nil, err
		}
		ends = append(ends, next)
		i = next
	}
	return system, ends, nil
}

// ValidateCompletedTurn requires exactly one complete turn.
func ValidateCompletedTurn(messages []Message) error {
	end, err := consumeTurn(messages, 0, false)
	if err != nil || end != len(messages) {
		return ErrInvalidTranscript
	}
	return nil
}

// ValidateActiveTurn checks that the active turn is ready for a provider call.
// It may end at the user prompt or after a complete batch of tool results.
func ValidateActiveTurn(messages []Message) error {
	_, err := consumeTurn(messages, 0, true)
	return err
}

func plainMessage(m Message) bool {
	return strings.TrimSpace(m.Content) != "" && len(m.ToolCalls) == 0 && m.ToolCallID == "" && m.ToolName == ""
}

func consumeTurn(messages []Message, at int, active bool) (int, error) {
	if at >= len(messages) || messages[at].Role != RoleUser || !plainMessage(messages[at]) {
		return 0, ErrInvalidTranscript
	}
	at++
	for at < len(messages) {
		assistant := messages[at]
		at++
		if assistant.Role != RoleAssistant || assistant.ToolCallID != "" || assistant.ToolName != "" {
			return 0, ErrInvalidTranscript
		}
		if len(assistant.ToolCalls) == 0 {
			if active || !plainMessage(assistant) {
				return 0, ErrInvalidTranscript
			}
			return at, nil
		}
		ids := make(map[string]bool, len(assistant.ToolCalls))
		for _, call := range assistant.ToolCalls {
			if at >= len(messages) || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || ids[call.ID] {
				return 0, ErrInvalidTranscript
			}
			ids[call.ID] = true
			result := messages[at]
			at++
			if result.Role != RoleTool || result.ToolCallID != call.ID || result.ToolName != call.Name || len(result.ToolCalls) != 0 {
				return 0, ErrInvalidTranscript
			}
		}
	}
	if active {
		return at, nil
	}
	return 0, ErrInvalidTranscript
}
