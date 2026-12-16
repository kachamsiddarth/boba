package toolsdk

import (
	"context"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTypedTools(t *testing.T) {
	type input struct {
		City string `json:"city"`
	}
	s := NewServer("test")
	AddTool(s, "weather", "Describe a city", func(ctx context.Context, in input) (string, error) {
		if in.City == "fail" {
			return "", errors.New("handler failed")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return in.City, nil
	})
	AddTool(s, "other", "Another tool", func(context.Context, struct{}) (string, error) { return "ok", nil })
	if err := AddTool(s, "other", "Duplicate", func(context.Context, struct{}) (string, error) { return "", nil }); err == nil {
		t.Fatal("duplicate registration succeeded")
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss, err := s.server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	count := 0
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil || tool.InputSchema == nil {
			t.Fatalf("schema: %v", err)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("tools = %d", count)
	}
	for _, tc := range []struct {
		input     any
		wantError bool
	}{
		{map[string]any{"city": "Paris"}, false},
		{map[string]any{"city": 42}, true},
		{map[string]any{"city": "fail"}, true},
	} {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: tc.input})
		if err == nil && result.IsError != tc.wantError {
			t.Fatalf("result error = %v, want %v", result.IsError, tc.wantError)
		}
		if err != nil && !tc.wantError {
			t.Fatal(err)
		}
	}
	cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: map[string]any{"city": "Paris"}}); err == nil {
		t.Fatal("canceled call succeeded")
	}
}
