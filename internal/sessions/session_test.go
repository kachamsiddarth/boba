package sessions

import (
	"encoding/json"
	"errors"
	"testing"

	"boba/internal/llm"
)

func TestValidateCompletedHistory(t *testing.T) {
	user := llm.Message{Role: llm.RoleUser, Content: "request"}
	assistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "one", Name: "calculator", Arguments: json.RawMessage("{")}}}
	result := llm.Message{Role: llm.RoleTool, ToolCallID: "one", ToolName: "calculator"}
	final := llm.Message{Role: llm.RoleAssistant, Content: "done"}
	turn := []llm.Message{user, assistant, result, final}
	if err := ValidateTurn(turn); err != nil {
		t.Fatal(err)
	}
	if err := ValidateHistory(append([]llm.Message{{Role: llm.RoleSystem, Content: "system"}}, append(turn, turn...)...)); err != nil {
		t.Fatal(err)
	}
	wrong := result
	wrong.ToolCallID = "two"
	for _, history := range [][]llm.Message{{user}, {user, assistant, final}, {user, assistant, wrong, final}, {user, result, final}, {final}} {
		if err := ValidateHistory(history); !errors.Is(err, ErrCorrupt) {
			t.Errorf("invalid transcript accepted: %v", err)
		}
	}
	if err := ValidateTurn(append(turn, turn...)); !errors.Is(err, ErrCorrupt) {
		t.Fatal("accepted multiple turns in one append")
	}
	if err := ValidateHistory(make([]llm.Message, MaxMessages+1)); !errors.Is(err, ErrLimit) {
		t.Fatal("oversized history accepted")
	}
}
