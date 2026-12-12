package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"boba/internal/agent"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

const (
	calculatorSchema      = `{"type":"object","properties":{"a":{"type":"integer"},"b":{"type":"integer"}},"required":["a","b"],"additionalProperties":false}`
	calculatorDescription = "Add two integers"
)

type calculator struct {
	inputs []string
}

func (*calculator) Name() string                 { return "calculator" }
func (*calculator) Description() string          { return calculatorDescription }
func (*calculator) InputSchema() json.RawMessage { return json.RawMessage(calculatorSchema) }

func (c *calculator) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	c.inputs = append(c.inputs, string(input))
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var operands struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	if err := json.Unmarshal(input, &operands); err != nil {
		return "", err
	}
	return strconv.Itoa(operands.A + operands.B), nil
}

type providerStep struct {
	request  llm.Request
	response llm.Response
	err      error
}

type scriptedProvider struct {
	t     *testing.T
	steps []providerStep
	calls int
}

func (p *scriptedProvider) Complete(_ context.Context, request llm.Request) (llm.Response, error) {
	p.t.Helper()
	p.calls++
	if p.calls > len(p.steps) {
		p.t.Fatalf("unexpected provider call %d", p.calls)
	}
	step := p.steps[p.calls-1]
	if !reflect.DeepEqual(request, step.request) {
		p.t.Fatalf("provider call %d request = %+v, want %+v", p.calls, request, step.request)
	}
	return step.response, step.err
}

func TestCalculatorAgentIntegration(t *testing.T) {
	const (
		prompt    = "Calculate 25 + 75"
		callID    = "call_calculator_1"
		arguments = `{"a":25,"b":75}`
	)
	validCall := llm.ToolCall{ID: callID, Name: "calculator", Arguments: json.RawMessage(arguments)}
	answer := llm.Response{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: "25 + 75 = 100"},
		FinishReason: "stop",
	}

	for _, tc := range []struct {
		name        string
		calls       []llm.ToolCall
		toolResult  string
		inputs      []string
		providerErr error
		wantErr     error
	}{
		{
			name:       "calculates and returns final answer",
			calls:      []llm.ToolCall{validCall},
			toolResult: "100",
			inputs:     []string{arguments},
		},
		{
			name:       "valid JSON with extra property is rejected by schema",
			calls:      []llm.ToolCall{{ID: callID, Name: "calculator", Arguments: json.RawMessage(`{"a":25,"b":75,"extra":true}`)}},
			toolResult: "Tool error: " + tools.ErrInvalidArguments.Error(),
		},
		{
			name:       "unknown tool returns a matching error result",
			calls:      []llm.ToolCall{{ID: callID, Name: "missing", Arguments: json.RawMessage(arguments)}},
			toolResult: "Tool error: " + tools.ErrUnknownTool.Error(),
		},
		{
			name:        "provider failure stops the run",
			providerErr: llm.ErrUnavailable,
			wantErr:     llm.ErrUnavailable,
		},
		{
			name:    "duplicate IDs reject the whole batch",
			calls:   []llm.ToolCall{validCall, validCall},
			wantErr: llm.ErrProvider,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			registry := tools.NewRegistry()
			tool := &calculator{}
			if err := registry.Register(tool); err != nil {
				t.Fatal(err)
			}
			policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{"calculator": permissions.Allow}})
			if err != nil {
				t.Fatal(err)
			}
			executor, err := tools.NewExecutor(registry, logger, tools.DefaultTimeout, tools.Authorization{Policy: policy})
			if err != nil {
				t.Fatal(err)
			}

			initial := llm.Request{
				Model:    "integration-model",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}},
				Tools:    []llm.ToolDefinition{{Name: "calculator", Description: calculatorDescription, InputSchema: json.RawMessage(calculatorSchema)}},
			}
			assistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: tc.calls}
			first := providerStep{request: initial, err: tc.providerErr}
			if tc.providerErr == nil {
				first.response = llm.Response{Message: assistant, FinishReason: "tool_calls"}
			}
			provider := &scriptedProvider{t: t, steps: []providerStep{first}}
			if tc.wantErr == nil {
				followup := initial
				followup.Messages = append(slices.Clone(initial.Messages), assistant, llm.Message{
					Role: llm.RoleTool, ToolCallID: callID, ToolName: tc.calls[0].Name, Content: tc.toolResult,
				})
				provider.steps = append(provider.steps, providerStep{request: followup, response: answer})
			}
			harness, err := agent.New(provider, registry, executor, initial.Model, logger)
			if err != nil {
				t.Fatal(err)
			}

			response, err := harness.Run(context.Background(), prompt)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.wantErr)
			}
			wantResponse := answer
			if tc.wantErr != nil {
				wantResponse = llm.Response{}
			}
			if !reflect.DeepEqual(response, wantResponse) {
				t.Errorf("Run response = %+v, want %+v", response, wantResponse)
			}
			if provider.calls != len(provider.steps) {
				t.Errorf("provider calls = %d, want %d", provider.calls, len(provider.steps))
			}
			if !slices.Equal(tool.inputs, tc.inputs) {
				t.Errorf("calculator inputs = %q, want %q", tool.inputs, tc.inputs)
			}
		})
	}
}
