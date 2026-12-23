package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPInspectionCommands(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, string, error) {
		t.Error("inspection executed a server tool")
		return nil, "", nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	var requests atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); handler.ServeHTTP(w, r) }))
	defer host.Close()
	cfg := filepath.Join(t.TempDir(), "boba.yaml")
	content := "mcp:\n  enabled: true\n  servers:\n    fixture:\n      transport: streamable_http\n      url: " + host.URL + "\n"
	if err := os.WriteFile(cfg, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		var out, diagnostics bytes.Buffer
		cmd := newRootCommand(&out, &diagnostics, os.LookupEnv)
		cmd.SetArgs(append([]string{"--config", cfg, "mcp"}, args...))
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("%v %v (%s)", args, err, diagnostics.String())
		}
		return out.String()
	}
	if list := run("list"); !strings.Contains(list, "not probed") {
		t.Fatal(list)
	}
	run("validate")
	if requests.Load() != 0 {
		t.Fatal("offline inspection contacted server")
	}
	if status := run("show", "fixture"); !json.Valid([]byte(status)) || !strings.Contains(status, `"Status":"connected"`) {
		t.Fatal(status)
	}
	if list := run("tools", "fixture"); !strings.Contains(list, "mcp_fixture__echo") || !strings.Contains(list, `"Permission":"deny"`) {
		t.Fatal(list)
	}
	run("test", "fixture")
	run("resources", "fixture")
	run("prompts", "fixture")
}
