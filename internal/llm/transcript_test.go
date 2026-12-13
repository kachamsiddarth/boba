package llm

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestTranscriptBoundaries(t *testing.T) {
	user := Message{Role: RoleUser, Content: "ask"}
	assistant := Message{Role: RoleAssistant, ToolCalls: []ToolCall{
		{ID: "one", Name: "fake", Arguments: json.RawMessage("{ malformed")},
		{ID: "two", Name: "fake"},
	}}
	one := Message{Role: RoleTool, ToolCallID: "one", ToolName: "fake"}
	two := Message{Role: RoleTool, ToolCallID: "two", ToolName: "fake", Content: "result"}
	final := Message{Role: RoleAssistant, Content: "done"}
	turn := []Message{user, assistant, one, two, final}
	history := append([]Message{{Role: RoleSystem, Content: "system"}}, turn...)
	history = append(history, turn...)
	system, ends, err := CompletedTurns(history)
	if err != nil || system != 1 || !reflect.DeepEqual(ends, []int{6, 11}) {
		t.Fatalf("system=%d ends=%v error=%v", system, ends, err)
	}
	if err := ValidateActiveTurn(turn[:4]); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActiveTurn(turn[:1]); err != nil {
		t.Fatal(err)
	}
	wrongName := one
	wrongName.ToolName = "other"
	dupe := assistant
	dupe.ToolCalls = []ToolCall{assistant.ToolCalls[0], assistant.ToolCalls[0]}
	for _, invalid := range [][]Message{
		turn[:3], {user, assistant, two, one}, {user, assistant, wrongName, two},
		{user, one}, {user, dupe, one, one}, {user, final},
	} {
		if err := ValidateActiveTurn(invalid); err == nil {
			t.Errorf("accepted an invalid active turn: %+v", invalid)
		}
	}
	if _, _, err := CompletedTurns(turn[:4]); err == nil {
		t.Fatal("accepted unfinished history")
	}
}
