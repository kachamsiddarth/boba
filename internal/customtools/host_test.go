package customtools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// This test binary also acts as a real stdio MCP server in child processes.
func TestMCPHelperProcess(t *testing.T) {
	mode := os.Getenv("BOBA_MCP_HELPER")
	if mode == "" {
		return
	}
	if mode == "malformed" {
		fmt.Fprintln(os.Stdout, "invalid protocol output")
		os.Exit(1)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "helper", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "example", Description: "Example"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, string, error) {
			switch mode {
			case "crash":
				f, err := os.OpenFile(os.Getenv("BOBA_MCP_COUNT"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err == nil {
					_, _ = f.WriteString("x")
					_ = f.Close()
				}
				os.Exit(2)
			case "wait":
				<-ctx.Done()
				return nil, "", ctx.Err()
			case "error":
				return nil, "", fmt.Errorf("invalid query")
			}
			return nil, "ok", nil
		})
	_ = s.Run(context.Background(), &mcp.StdioTransport{})
	os.Exit(0)
}

func TestHostFailureAndCancellation(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(t.TempDir(), "count")
	t.Setenv("BOBA_MCP_COUNT", count)
	for _, mode := range []string{"ok", "malformed", "crash", "wait", "error"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("BOBA_MCP_MODE", mode)
			cfg := ServerConfig{Command: exe, Args: []string{"-test.run=^TestMCPHelperProcess$"}, Timeout: "5s",
				Env: map[string]string{"BOBA_MCP_HELPER": "BOBA_MCP_MODE", "BOBA_MCP_COUNT": "BOBA_MCP_COUNT"}}
			s, err := Start(context.Background(), "helper", cfg)
			if mode == "malformed" {
				if err == nil {
					s.Close()
					t.Fatal("accepted malformed protocol")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if mode == "wait" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			defer cancel()
			result, err := s.Tools[0].Execute(ctx, json.RawMessage("{}"))
			if (mode == "ok" || mode == "error") != (err == nil) {
				t.Fatalf("call error=%v", err)
			}
			if mode == "error" && result != "Tool error: invalid query" {
				t.Fatalf("tool error result = %q", result)
			}
			if mode == "crash" {
				data, err := os.ReadFile(count)
				if err != nil || string(data) != "x" {
					t.Fatalf("call was retried: %q %v", data, err)
				}
				// A new call may reconnect, but the failed call must never be replayed.
				if _, err := s.Tools[0].Execute(context.Background(), json.RawMessage("{}")); err == nil {
					t.Fatal("crashed server unexpectedly succeeded")
				}
				data, err = os.ReadFile(count)
				if err != nil || string(data) != "xx" {
					t.Fatalf("reconnection dispatched unexpectedly: %q %v", data, err)
				}
			}
		})
	}
}
