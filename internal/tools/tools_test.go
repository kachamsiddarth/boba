package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
	"boba/internal/permissions"
)

const schema = `{"type":"object","required":["items"],"additionalProperties":false,"properties":{"items":{"type":"array","items":{"$ref":"#/$defs/item"}}},"$defs":{"item":{"type":"object","required":["count"],"additionalProperties":false,"properties":{"count":{"type":"integer"}}}}}`
const validArguments = `{"items":[{"count":1}]}`

type fakeTool struct {
	name string
	raw  json.RawMessage
	run  func(context.Context, json.RawMessage) (string, error)
}

func (f *fakeTool) Name() string                 { return f.name }
func (f *fakeTool) Description() string          { return "Test tool" }
func (f *fakeTool) InputSchema() json.RawMessage { return f.raw }
func (f *fakeTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	return f.run(ctx, raw)
}

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	first := &fakeTool{name: "z_tool", raw: json.RawMessage(schema)}
	for _, tool := range []Tool{first, &fakeTool{name: "a-tool", raw: json.RawMessage(schema)}} {
		if err := r.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []Tool{nil, (*fakeTool)(nil), first, &fakeTool{raw: first.raw}, &fakeTool{name: "bad name", raw: first.raw}} {
		if err := r.Register(tool); err == nil {
			t.Fatalf("accepted invalid tool %T", tool)
		}
	}
	for _, raw := range []string{`[]`, `{"type":"object","required":3}`, `{"type":"object"} {}`, `{"type":"object","$ref":"file:///secret.json"}`, `{"type":"object","$ref":"https://example.invalid/schema"}`, `{"type":"object","$schema":"http://json-schema.org/draft-07/schema#"}`} {
		if err := r.Register(&fakeTool{name: "invalid", raw: json.RawMessage(raw)}); err == nil {
			t.Fatalf("accepted schema %s", raw)
		}
	}
	if got, ok := r.Get("z_tool"); !ok || got != first {
		t.Fatal("lookup failed")
	}
	if _, ok := r.Get("absent"); ok {
		t.Fatal("unknown tool was found")
	}
	list := r.List()
	if len(list) != 2 || list[0].Name() != "a-tool" {
		t.Fatalf("list=%v", list)
	}
	list[0] = nil
	defs := r.Definitions()
	if len(defs) != 2 || defs[1].Description != "Test tool" {
		t.Fatalf("definitions=%+v", defs)
	}
	defs[1].Name = "changed"
	defs[1].InputSchema[0] = '!'
	first.raw[0] = '!'
	if r.List()[0] == nil || r.Definitions()[1].Name != "z_tool" || string(r.Definitions()[1].InputSchema) != schema {
		t.Fatal("registry metadata was mutated")
	}
}

func makeExecutor(t *testing.T, timeout time.Duration, run func(context.Context, json.RawMessage) (string, error)) *Executor {
	t.Helper()
	r := NewRegistry()
	if err := r.Register(&fakeTool{name: "fake", raw: json.RawMessage(schema), run: run}); err != nil {
		t.Fatal(err)
	}
	policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{"fake": permissions.Allow}})
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewExecutor(r, slog.New(slog.NewTextHandler(io.Discard, nil)), timeout, Authorization{Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestValidationBeforeExecution(t *testing.T) {
	calls := 0
	e := makeExecutor(t, DefaultTimeout, func(_ context.Context, raw json.RawMessage) (string, error) {
		calls++
		if string(raw) != validArguments {
			t.Fatalf("arguments changed: %s", raw)
		}
		return "done", nil
	})
	for _, tt := range []struct {
		name, input string
		want        error
	}{
		{"unknown", validArguments, ErrUnknownTool},
		{"bad name", validArguments, ErrUnknownTool},
		{"fake", "{", ErrInvalidArguments},
		{"fake", "{} {}", ErrInvalidArguments},
		{"fake", "{}", ErrInvalidArguments},
		{"fake", `{"items":"private"}`, ErrInvalidArguments},
		{"fake", `{"items":[],"private":true}`, ErrInvalidArguments},
		{"fake", `{"items":[{"count":"private"}]}`, ErrInvalidArguments},
		{"fake", strings.Repeat("!", MaxArgumentBytes+1), ErrInvalidArguments},
	} {
		result, err := e.Execute(context.Background(), llm.ToolCall{Name: tt.name, Arguments: json.RawMessage(tt.input)})
		if result != "" || !errors.Is(err, tt.want) || strings.Contains(err.Error(), "private") {
			t.Fatalf("result=%q error=%v", result, err)
		}
		if len(tt.input) > MaxArgumentBytes && !strings.Contains(err.Error(), "exceeds") {
			t.Fatal("oversized input was parsed")
		}
	}
	if calls != 0 {
		t.Fatalf("invalid calls executed %d times", calls)
	}
	result, err := e.Execute(context.Background(), llm.ToolCall{Name: "fake", Arguments: json.RawMessage(validArguments)})
	if result != "done" || err != nil || calls != 1 {
		t.Fatalf("result=%q error=%v calls=%d", result, err, calls)
	}
}

func TestExecutorFailures(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(context.Context, json.RawMessage) (string, error)
		want error
	}{
		{"tool failure", func(context.Context, json.RawMessage) (string, error) { return "private", errors.New("private") }, ErrToolFailed},
		{"explicit infrastructure", func(context.Context, json.RawMessage) (string, error) {
			return "", errors.Join(ErrInfrastructure, errors.New("private"))
		}, ErrInfrastructure},
		{"panic", func(context.Context, json.RawMessage) (string, error) { panic("private") }, ErrInfrastructure},
		{"oversize", func(context.Context, json.RawMessage) (string, error) {
			return strings.Repeat("x", MaxResultBytes+1), nil
		}, ErrResultTooLarge},
		{"timeout", func(ctx context.Context, _ json.RawMessage) (string, error) {
			<-ctx.Done()
			return "private", ctx.Err()
		}, ErrToolTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := makeExecutor(t, 15*time.Millisecond, tt.run)
			got, err := e.Execute(context.Background(), llm.ToolCall{Name: "fake", Arguments: json.RawMessage(validArguments)})
			if got != "" || !errors.Is(err, tt.want) || strings.Contains(err.Error(), "private") {
				t.Fatalf("result=%q error=%v", got, err)
			}
		})
	}
	if _, err := (&Executor{}).Execute(context.Background(), llm.ToolCall{}); !errors.Is(err, ErrInfrastructure) {
		t.Fatalf("error=%v", err)
	}
}

func TestToolDeadlineRespectsParent(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	parentDeadline, _ := parent.Deadline()
	e := makeExecutor(t, DefaultTimeout, func(ctx context.Context, _ json.RawMessage) (string, error) {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(parentDeadline) {
			t.Errorf("tool deadline = %v, want %v", got, parentDeadline)
		}
		cancel()
		return "ignore", nil
	})
	call := llm.ToolCall{Name: "fake", Arguments: json.RawMessage(validArguments)}
	for i := 0; i < 2; i++ {
		if result, err := e.Execute(parent, call); result != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("result=%q error=%v", result, err)
		}
	}
}
