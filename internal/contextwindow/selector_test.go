package contextwindow

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"boba/internal/llm"
)

type testEstimator struct{ fixed, tool int }

func (e testEstimator) RequestCost(_ string, tools []llm.ToolDefinition) (int, error) {
	return e.fixed + len(tools)*e.tool, nil
}
func (testEstimator) MessageCost(_ string, m llm.Message) (int, error) { return len(m.Content), nil }

func TestSelectorBudget(t *testing.T) {
	pin := llm.Message{Role: llm.RoleSystem, Content: "sys"}
	old := []llm.Message{{Role: llm.RoleUser, Content: "a"}, {Role: llm.RoleAssistant, Content: "b"}}
	newest := []llm.Message{{Role: llm.RoleUser, Content: "new"}, {Role: llm.RoleAssistant, Content: "answer"}}
	active := []llm.Message{{Role: llm.RoleUser, Content: "go"}}
	history := append(append([]llm.Message{pin}, old...), newest...)
	for _, tc := range []struct {
		name    string
		budget  int
		history []llm.Message
		tools   []llm.ToolDefinition
		want    []llm.Message
		fail    bool
	}{
		{"empty history", 3, nil, nil, active, false},
		{"exact fit", 17, history, nil, append(append([]llm.Message(nil), history...), active...), false},
		{"one less evicts the oldest turn", 16, history, nil, append(append([]llm.Message{pin}, newest...), active...), false},
		{"no selection across skipped newer turn", 8, history, nil, append([]llm.Message{pin}, active...), false},
		{"mandatory exactly fits", 6, history, nil, append([]llm.Message{pin}, active...), false},
		{"mandatory one over", 5, history, nil, nil, true},
		{"definition cost leaves no room", 6, history, []llm.ToolDefinition{{Name: "fake"}}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector, err := New(tc.budget+1, 1, testEstimator{fixed: 1, tool: 1})
			if err != nil {
				t.Fatal(err)
			}
			got, err := selector.Select(context.Background(), "model", tc.tools, tc.history, active)
			if tc.fail {
				var budgetErr *BudgetError
				if !errors.As(err, &budgetErr) || budgetErr.InputBudget != tc.budget || got != nil {
					t.Fatalf("view=%+v error=%v", got, err)
				}
			} else if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("view=%+v error=%v want=%+v", got, err, tc.want)
			}
		})
	}
}

func TestSelectorRetainsAndCopiesToolBatch(t *testing.T) {
	turn := []llm.Message{
		{Role: llm.RoleUser, Content: "find"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "one", Name: "fake", Arguments: json.RawMessage("{ malformed")},
			{ID: "two", Name: "fake"},
		}},
		{Role: llm.RoleTool, ToolCallID: "one", ToolName: "fake"},
		{Role: llm.RoleTool, ToolCallID: "two", ToolName: "fake", Content: strings.Repeat("大", 20000)},
	}
	selector, err := New(70000, 100, ByteEstimator{})
	if err != nil {
		t.Fatal(err)
	}
	view, err := selector.Select(context.Background(), "model", nil, nil, turn)
	if err != nil || !reflect.DeepEqual(view, turn) {
		t.Fatalf("batch did not round trip: %v", err)
	}
	view[1].ToolCalls[0].Arguments[0] = '!'
	view[1].ToolCalls[0].ID = "mutated"
	view[0].Content = "mutated"
	if string(turn[1].ToolCalls[0].Arguments) != "{ malformed" || turn[1].ToolCalls[0].ID != "one" || turn[0].Content != "find" {
		t.Fatal("request view aliased the active turn")
	}
	short, err := New(1000, 100, ByteEstimator{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := short.Select(context.Background(), "model", nil, nil, turn); err == nil {
		t.Fatal("accepted oversized mandatory tool content")
	}
}

func TestByteEstimatorCostsAndOverflow(t *testing.T) {
	est := ByteEstimator{}
	total, err := est.RequestCost("model", []llm.ToolDefinition{{Name: "tool", Description: "文", InputSchema: json.RawMessage("{}")}})
	if err != nil || total != 16+5+12+4+3+2 {
		t.Fatalf("request cost=%d error=%v", total, err)
	}
	m := llm.Message{Role: llm.RoleAssistant, Content: "é", ToolCalls: []llm.ToolCall{{ID: "id", Name: "fake", Arguments: json.RawMessage("{")}}}
	total, err = est.MessageCost("", m)
	if err != nil || total != 8+9+2+12+2+4+1 {
		t.Fatalf("message cost=%d error=%v", total, err)
	}
	total, err = est.MessageCost("", llm.Message{Role: llm.RoleTool, ToolCallID: "id", ToolName: "fake"})
	if err != nil || total != 8+4+2+4 {
		t.Fatalf("tool result cost=%d error=%v", total, err)
	}
	if _, err := addCosts(math.MaxInt, 1); !errors.Is(err, errEstimateOverflow) {
		t.Fatalf("overflow error=%v", err)
	}
	if _, err := addCosts(0, -1); !errors.Is(err, errNegativeEstimate) {
		t.Fatalf("negative cost error=%v", err)
	}
}
