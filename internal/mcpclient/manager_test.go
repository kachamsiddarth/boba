package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoInput struct {
	Value string `json:"value"`
}
type echoOutput struct {
	Echo string `json:"echo"`
}

func fixtureServer(calls *atomic.Int32) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Echo a value", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, in echoInput) (*mcp.CallToolResult, echoOutput, error) {
			calls.Add(1)
			switch in.Value {
			case "wait":
				select {
				case <-ctx.Done():
					return nil, echoOutput{}, ctx.Err()
				case <-time.After(400 * time.Millisecond):
					return nil, echoOutput{}, errors.New("fixture wait completed")
				}
			case "fail":
				return nil, echoOutput{}, errors.New("private provider response")
			case "large":
				return nil, echoOutput{strings.Repeat("x", 40<<10)}, nil
			}
			return nil, echoOutput{in.Value}, nil
		})
	s.AddResource(&mcp.Resource{URI: "memory://fixture/sample", Name: "sample", MIMEType: "application/octet-stream"},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "memory://fixture/sample", MIMEType: "application/octet-stream", Blob: []byte{1, 2, 3}}}}, nil
		})
	s.AddPrompt(&mcp.Prompt{Name: "example", Arguments: []*mcp.PromptArgument{{Name: "topic", Required: true}}},
		func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "Review " + req.Params.Arguments["topic"]}}}}, nil
		})
	return s
}

func TestHTTPRegistryAuthorizationAndCapabilities(t *testing.T) {
	var calls atomic.Int32
	server := fixtureServer(&calls)
	host := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	defer host.Close()
	disabled := false
	cfg := config.MCP{Enabled: true, StartupTimeout: "3s", RequestTimeout: "2s", Servers: map[string]config.MCPServer{
		"remote": {Transport: "streamable_http", URL: host.URL},
		"broken": {Transport: "stdio", Command: "missing-boba-mcp-peer"},
		"off":    {Transport: "streamable_http", URL: host.URL, Enabled: &disabled},
	}}
	reg := tools.NewRegistry()
	m := Open(t.Context(), cfg, nil, reg, "")
	defer m.Close()
	status := m.Status()
	if len(status) != 3 || status[0].State != "connection_failed" || status[1].State != "disabled" || status[2].State != "connected" ||
		status[2].Protocol != "2026-07-28" || len(status[2].Tools) != 1 || len(status[2].Resources) != 1 || len(status[2].Prompts) != 1 {
		t.Fatalf("MCP status: %+v", status)
	}
	if _, ok := reg.Get("mcp_off__echo"); ok {
		t.Fatal("disabled server exposed a tool")
	}
	newExecutor := func(rules map[string]permissions.Decision, approve permissions.ApprovalHandler) *tools.Executor {
		policy, err := permissions.NewPolicy(permissions.Config{Tools: rules})
		if err != nil {
			t.Fatal(err)
		}
		e, err := tools.NewExecutor(reg, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, tools.Authorization{
			Policy: policy, Approval: approve, Preview: func(name, args string) (permissions.Preview, error) {
				tool, _ := reg.Get(name)
				return tool.(interface {
					Preview(string) (permissions.Preview, error)
				}).Preview(args)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	execute := func(e *tools.Executor, name, raw string) (string, error) {
		return e.Execute(t.Context(), llm.ToolCall{Name: name, Arguments: json.RawMessage(raw)})
	}
	name := "mcp_remote__echo"
	if _, err := execute(newExecutor(nil, nil), name, `{"value":"hello"}`); !errors.Is(err, tools.ErrPermissionDenied) || calls.Load() != 0 {
		t.Fatalf("default-deny failed: %v", err)
	}
	policy := map[string]permissions.Decision{name: permissions.RequireApproval}
	reject := approvalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		if req.Tool != name || len(req.Preview.Details) != 3 || req.Preview.Details[0].Value != "remote" || req.Preview.Details[2].Value != `{"value":"hello"}` {
			t.Fatalf("invalid preview: %+v", req)
		}
		return permissions.Rejected, nil
	})
	if _, err := execute(newExecutor(policy, reject), name, `{"value":"hello"}`); !errors.Is(err, tools.ErrApprovalRejected) || calls.Load() != 0 {
		t.Fatalf("deny reached server: %v", err)
	}
	policy[name] = permissions.Allow
	for _, n := range []string{"list_resources", "read_resource", "list_prompts", "get_prompt"} {
		policy["mcp_remote_"+n] = permissions.Allow
	}
	e := newExecutor(policy, nil)
	if _, err := execute(e, name, `{"value":17}`); !errors.Is(err, tools.ErrInvalidArguments) || calls.Load() != 0 {
		t.Fatalf("invalid arguments reached server: %v", err)
	}
	for _, tc := range []struct{ name, raw, want string }{
		{name, `{"value":"hello"}`, `"echo":"hello"`},
		{name, `{"value":"fail"}`, "MCP server reported a tool failure"},
		{"mcp_remote_list_resources", `{}`, "memory://fixture/sample"},
		{"mcp_remote_read_resource", `{"uri":"memory://fixture/sample"}`, "AQID"},
		{"mcp_remote_read_resource", `{"uri":"file:///not-from-server"}`, "select a resource URI"},
		{"mcp_remote_list_prompts", `{}`, "example"},
		{"mcp_remote_get_prompt", `{"name":"example","arguments":{"topic":"tests"}}`, "Review tests"},
		{"mcp_remote_get_prompt", `{"name":"example"}`, "missing required prompt argument"},
	} {
		result, err := execute(e, tc.name, tc.raw)
		if err != nil || !strings.Contains(result, tc.want) || strings.Contains(result, "private provider response") {
			t.Fatalf("%s: %q, %v", tc.name, result, err)
		}
	}
	if _, err := execute(e, name, `{"value":"large"}`); !errors.Is(err, tools.ErrResultTooLarge) {
		t.Fatalf("oversized result: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.Execute(ctx, llm.ToolCall{Name: name, Arguments: json.RawMessage(`{"value":"wait"}`)}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
	s := m.servers[2]
	s.conn.revision.Add(1)
	before := calls.Load()
	if result, _ := execute(e, name, `{"value":"stale"}`); !strings.Contains(result, "catalog changed") || calls.Load() != before {
		t.Fatalf("stale catalog allowed dispatch: %q", result)
	}
	server.RemoveTools("echo")
	s.lastAttempt = time.Now().Add(-time.Minute)
	m.Refresh(t.Context())
	if _, ok := reg.Get(name); ok {
		t.Fatal("capability refresh retained removed tool")
	}
}

type approvalFunc func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error)

func (f approvalFunc) RequestApproval(ctx context.Context, r permissions.ApprovalRequest) (permissions.Outcome, error) {
	return f(ctx, r)
}

func TestMCPPeer(t *testing.T) {
	if os.Getenv("BOBA_NATIVE_MCP_PEER") != "yes" {
		return
	}
	if os.Getenv("BOBA_NOT_FOR_PEER") != "" {
		os.Exit(17)
	}
	fmt.Fprintln(os.Stderr, "private stderr fixture")
	server := fixtureServer(new(atomic.Int32))
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(18)
	}
	os.Exit(0)
}

func TestSTDIOEnvironmentAndClose(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOBA_NOT_FOR_PEER", "parent-only")
	t.Setenv("BOBA_TEST_PEER_REF", "yes")
	reg := tools.NewRegistry()
	manager := Open(t.Context(), config.MCP{Enabled: true, Servers: map[string]config.MCPServer{
		"local": {Transport: "stdio", Command: exe, Args: []string{"-test.run=^TestMCPPeer$"}, Env: map[string]string{"BOBA_NATIVE_MCP_PEER": "BOBA_TEST_PEER_REF"}},
	}}, os.Getenv, reg, "")
	defer manager.Close()
	status := manager.Status()[0]
	if status.State != "connected" || !status.StderrReceived {
		t.Fatalf("status %+v", status)
	}
	tool, ok := reg.Get("mcp_local__echo")
	if !ok {
		t.Fatal("STDIO tool missing")
	}
	if result, err := tool.Execute(t.Context(), json.RawMessage(`{"value":"local"}`)); err != nil || !strings.Contains(result, "local") {
		t.Fatalf("%q %v", result, err)
	}
	con := manager.servers[0].conn
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if !con.dead.Load() {
		t.Fatal("connection was not closed")
	}
	if result, _ := tool.Execute(t.Context(), json.RawMessage(`{"value":"late"}`)); !strings.Contains(result, "unavailable") {
		t.Fatalf("closed tool returned %q", result)
	}
}

func TestNoHTTPRedirect(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	m := Open(t.Context(), config.MCP{Enabled: true, Servers: map[string]config.MCPServer{"redirect": {Transport: "streamable_http", URL: redirect.URL}}}, nil, tools.NewRegistry(), "")
	defer m.Close()
	if reached.Load() != 0 || m.Status()[0].State != "connection_failed" {
		t.Fatal("MCP followed a redirect")
	}
}

func TestMCPNamesAndOfflineSchemaValidation(t *testing.T) {
	c := &connection{}
	registry := tools.NewRegistry()
	var got []string
	for _, name := range []string{"file.read", "file_read", strings.Repeat("x", 110)} {
		definition := &mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}
		adapted, err := newRemoteTool("fixture", c, 0, time.Second, definition)
		if err != nil {
			t.Fatal(err)
		}
		if err := registry.Register(adapted); err != nil {
			t.Fatal(err)
		}
		again, err := newRemoteTool("fixture", c, 0, time.Second, definition)
		if err != nil || adapted.Name() != again.Name() || adapted.info.RemoteName != name {
			t.Fatal("unstable name")
		}
		got = append(got, adapted.Name())
	}
	if !strings.HasPrefix(got[0], "mcp_encoded_fixture__") || got[1] != "mcp_fixture__file_read" || got[0] == got[1] || got[0] == got[2] {
		t.Fatalf("namespace collision: %v", got)
	}
	adapted, err := newRemoteTool("fixture", c, 0, time.Second, &mcp.Tool{Name: "remote_ref",
		InputSchema: map[string]any{"type": "object", "$ref": "https://example.invalid/untrusted-schema"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(adapted); err == nil {
		t.Fatal("external schema reference accepted")
	}
}
