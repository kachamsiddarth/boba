package contextusage

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"boba/internal/contextwindow"
	"boba/internal/llm"
)

type providerFunc func(context.Context, llm.Request) (llm.Response, error)

func (p providerFunc) Complete(ctx context.Context, r llm.Request) (llm.Response, error) {
	return p(ctx, r)
}

type exactProvider struct{ providerFunc }

func (exactProvider) CountPrompt(context.Context, llm.Request) (int, bool) { return 123, true }

func TestRequestBreakdown(t *testing.T) {
	req := llm.Request{
		Model: "model",
		Tools: []llm.ToolDefinition{{Name: "calculator", Description: "Compute", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "Private system instructions"},
			{Role: llm.RoleUser, Content: strings.Repeat("older text ", 20000)},
			{Role: llm.RoleAssistant, Content: "earlier response"},
			{Role: llm.RoleTool, Content: "old result", ToolCallID: "a"},
			{Role: llm.RoleUser, Content: "new request"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "b", Name: "calculator", Arguments: json.RawMessage(`{"value":42}`)}}},
			{Role: llm.RoleTool, Content: "new result", ToolCallID: "b"},
		},
	}
	estimator := contextwindow.ByteEstimator{}
	costs := make([]int, len(req.Messages))
	for i, message := range req.Messages {
		costs[i], _ = estimator.MessageCost(req.Model, message)
	}
	base, _ := estimator.RequestCost(req.Model, nil)
	overhead, _ := estimator.RequestCost(req.Model, req.Tools)
	want := Breakdown{System: costs[0], History: costs[1] + costs[2], ToolResults: costs[3] + costs[6], Current: costs[4] + costs[5], ToolDefinitions: overhead - base, Other: base}
	snapshot := estimate(t.Context(), req, estimator)
	if snapshot.Breakdown != want {
		t.Fatalf("breakdown got %+v want %+v", snapshot.Breakdown, want)
	}
	total, source, ok := snapshot.Total()
	if !ok || source != "Estimated" || total != want.System+want.History+want.ToolResults+want.Current+want.ToolDefinitions+want.Other {
		t.Fatal("estimated total did not match the categories")
	}
	empty := estimate(t.Context(), llm.Request{}, estimator)
	if !empty.HasBreakdown || empty.Breakdown.History != 0 || empty.Estimated != empty.Breakdown.Other {
		t.Fatal("empty request should contain only framing estimate")
	}
}

func TestObserveUsage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exact    bool
		reported int
		failed   bool
		want     string
	}{
		{"provider reported", true, 456, false, "Actual · provider reported"},
		{"compatible tokenizer", true, 0, false, "Actual · compatible tokenizer"},
		{"missing usage", false, 0, false, "Estimated"},
		{"failed response", false, 0, true, "Estimated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var snapshots []Snapshot
			var calls int
			req := llm.Request{Model: "test", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hello"}}}
			ctx := WithObserver(t.Context(), func(s Snapshot) { snapshots = append(snapshots, s) })
			failure := errors.New("provider failure")
			response := llm.Response{Usage: llm.Usage{PromptTokens: tc.reported, CompletionTokens: 999}}
			p := providerFunc(func(_ context.Context, r llm.Request) (llm.Response, error) {
				calls++
				if len(snapshots) != 1 || snapshots[0].Stage != Assembled || !reflect.DeepEqual(r, req) {
					t.Fatal("assembled measurement must precede unchanged request")
				}
				if tc.failed {
					return response, failure
				}
				return response, nil
			})
			var provider llm.Provider = p
			if tc.exact {
				provider = exactProvider{p}
			}
			got, err := Observe(provider).Complete(ctx, req)
			if !reflect.DeepEqual(response, got) || errors.Is(err, failure) != tc.failed || calls != 1 || len(snapshots) != 2 {
				t.Fatal("provider contract changed")
			}
			final := snapshots[1]
			count, source, ok := final.Total()
			if !ok || source != tc.want || tc.reported > 0 && count != tc.reported || tc.exact && tc.reported == 0 && count != 123 {
				t.Fatal("wrong count source")
			}
			if tc.failed && final.Stage != Failed || !tc.failed && final.Stage != Completed {
				t.Fatal("wrong request stage")
			}
		})
	}
}

func TestUtilization(t *testing.T) {
	for _, tc := range []struct {
		used, limit int
		percent     float64
		remaining   int
		status      string
	}{
		{72, 0, 0, 0, "Unknown"}, {0, 100, 0, 100, "Healthy"}, {69, 100, 69, 31, "Healthy"}, {70, 100, 70, 30, "Moderate"},
		{84, 100, 84, 16, "Moderate"}, {85, 100, 85, 15, "High"}, {94, 100, 94, 6, "High"}, {95, 100, 95, 5, "Critical"},
		{101, 100, 101, 0, "Critical"}, {200, 400, 50, 200, "Healthy"},
	} {
		percent, remaining, status := Utilization(tc.used, tc.limit)
		if percent != tc.percent || remaining != tc.remaining || status != tc.status {
			t.Errorf("utilization %d/%d: %g %d %s", tc.used, tc.limit, percent, remaining, status)
		}
	}
}
