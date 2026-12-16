// Package toolsdk provides typed tools over MCP stdio.
package toolsdk

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server owns the MCP server. Standard output is reserved for the protocol.
type Server struct {
	server *mcp.Server
	Logger *slog.Logger
	mu     sync.Mutex
	names  map[string]bool
}

// ToolError provides a machine-readable error for a tool handler.
// Messages must be safe to share with the calling agent.
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e ToolError) Error() string {
	data, _ := json.Marshal(e)
	return string(data)
}

func NewServer(name string) *Server {
	return &Server{
		server: mcp.NewServer(&mcp.Implementation{Name: name, Version: "0.1.0"}, nil),
		Logger: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		names:  make(map[string]bool),
	}
}

// AddTool infers and validates schemas using the official MCP SDK.
// In must be a struct or map. Handlers should observe ctx cancellation.
func AddTool[In, Out any](s *Server, name, description string, handler func(context.Context, In) (Out, error)) (err error) {
	if s == nil || handler == nil || !regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`).MatchString(name) || description == "" {
		return errors.New("invalid tool registration")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names[name] {
		return errors.New("duplicate tool name")
	}
	defer func() {
		if recover() != nil {
			err = errors.New("invalid tool schema")
		}
	}()
	mcp.AddTool(s.server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
			output, err := handler(ctx, input)
			return nil, output, err
		})
	s.names[name] = true
	return nil
}

// Serve runs until the client disconnects or the context is canceled.
func (s *Server) Serve(ctx context.Context) error {
	return s.server.Run(ctx, &mcp.StdioTransport{MaxLineLength: 128 << 10})
}

// ServeUntilInterrupt handles terminal interruption for standalone servers.
func (s *Server) ServeUntilInterrupt() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return s.Serve(ctx)
}
