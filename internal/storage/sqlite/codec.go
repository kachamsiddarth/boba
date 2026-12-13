package sqlite

import (
	"encoding/json"

	"boba/internal/llm"
	"boba/internal/sessions"
)

// Using []byte makes JSON encode arguments as base64. Malformed JSON and
// insignificant whitespace survive the round trip byte for byte.
type storedCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments []byte `json:"arguments"`
}

func encodeCalls(calls []llm.ToolCall) (string, error) {
	var stored []storedCall
	for _, call := range calls {
		stored = append(stored, storedCall{call.ID, call.Name, call.Arguments})
	}
	data, err := json.Marshal(stored)
	return string(data), err
}

func decodeCalls(value string) ([]llm.ToolCall, error) {
	var stored []storedCall
	if err := json.Unmarshal([]byte(value), &stored); err != nil {
		return nil, sessions.ErrCorrupt
	}
	var calls []llm.ToolCall
	for _, call := range stored {
		calls = append(calls, llm.ToolCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments})
	}
	return calls, nil
}
