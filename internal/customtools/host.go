package customtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"boba/internal/permissions"
	"boba/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var toolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)

// Server keeps one MCP process alive until Close. Calls use the existing executor.
type Server struct {
	mu      sync.Mutex
	session *mcp.ClientSession
	cancel  context.CancelFunc
	name    string
	config  ServerConfig
	closed  bool
	Tools   []tools.Tool
}

// Start connects to a registered executable. The process receives only the
// explicitly referenced environment values, plus Windows system startup paths.
func Start(ctx context.Context, name string, cfg ServerConfig) (*Server, error) {
	if !ValidName(name) {
		return nil, errors.New("invalid custom server name")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	timeout, _ := time.ParseDuration(cfg.Timeout)
	lifetime, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(lifetime, cfg.Command, cfg.Args...)
	if os.PathSeparator == '\\' {
		for _, key := range []string{"SystemRoot", "WINDIR"} {
			if value, ok := os.LookupEnv(key); ok {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
		}
	}
	// An empty but non-nil environment prevents inheritance.
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	for key, ref := range cfg.Env {
		value, ok := os.LookupEnv(ref)
		if !ok {
			cancel()
			return nil, errors.New("custom server environment reference is missing")
		}
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stderr = io.Discard
	client := mcp.NewClient(&mcp.Implementation{Name: "boba", Version: "dev"}, nil)
	connectCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	session, err := client.Connect(connectCtx, &mcp.CommandTransport{
		Command: cmd, MaxLineLength: 128 << 10, TerminateDuration: time.Second,
	}, nil)
	if err != nil {
		cancel()
		return nil, errors.New("custom server initialization failed")
	}
	server := &Server{session: session, cancel: cancel, name: name, config: cfg}
	seen := map[string]bool{}
	for definition, err := range session.Tools(connectCtx, nil) {
		if err != nil {
			server.Close()
			return nil, errors.New("custom tool discovery failed")
		}
		if !toolName.MatchString(definition.Name) || strings.Contains(definition.Name, "__") {
			server.Close()
			return nil, errors.New("invalid custom tool name")
		}
		fullName := "custom_" + name + "__" + definition.Name
		if !permissions.ValidToolName(fullName) || seen[fullName] || len(seen) >= 128 {
			server.Close()
			return nil, errors.New("duplicate or excessive custom tools")
		}
		seen[fullName] = true
		schema, err := json.Marshal(definition.InputSchema)
		if err != nil || len(schema) > tools.MaxArgumentBytes || len(definition.Description) > 4096 || strings.TrimSpace(definition.Description) == "" {
			server.Close()
			return nil, errors.New("invalid custom tool definition")
		}
		server.Tools = append(server.Tools, &remoteTool{server, fullName, definition.Name, definition.Description, schema, timeout})
	}
	return server, nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.closeSession()
}

func (s *Server) closeSession() error {
	if s.session == nil {
		return nil
	}
	err := s.session.Close()
	s.cancel()
	s.session = nil
	return err
}

// reconnect starts a new process only for a later call. A failed call is never
// replayed, and changed tool metadata requires a new Boba session.
func (s *Server) reconnect(ctx context.Context) error {
	if s.closed {
		return errors.New("custom server closed")
	}
	if s.session != nil {
		return nil
	}
	next, err := Start(ctx, s.name, s.config)
	if err != nil {
		return err
	}
	known := make(map[string]*remoteTool, len(s.Tools))
	for _, tool := range s.Tools {
		t := tool.(*remoteTool)
		known[t.name] = t
	}
	if len(next.Tools) != len(known) {
		_ = next.Close()
		return errors.New("custom tool definitions changed")
	}
	for _, tool := range next.Tools {
		t := tool.(*remoteTool)
		old := known[t.name]
		if old == nil || old.description != t.description || string(old.schema) != string(t.schema) {
			_ = next.Close()
			return errors.New("custom tool definitions changed")
		}
	}
	s.session, s.cancel = next.session, next.cancel
	return nil
}
func (t *remoteTool) ToolTimeout() time.Duration { return t.timeout }

type remoteTool struct {
	server                    *Server
	name, remote, description string
	schema                    json.RawMessage
	timeout                   time.Duration
}

func (t *remoteTool) Name() string                 { return t.name }
func (t *remoteTool) Description() string          { return t.description }
func (t *remoteTool) InputSchema() json.RawMessage { return append(json.RawMessage(nil), t.schema...) }

// Preview uses the validated arguments and a host-chosen operation label.
func (t *remoteTool) Preview(snapshot string) (permissions.Preview, error) {
	if !json.Valid([]byte(snapshot)) {
		return permissions.Preview{}, errors.New("invalid arguments")
	}
	return permissions.Preview{Operation: "Run external tool " + t.name, Details: []permissions.Detail{{Label: "Arguments", Value: snapshot}}}, nil
}

func (t *remoteTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	t.server.mu.Lock()
	defer t.server.mu.Unlock()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err := t.server.reconnect(ctx); err != nil {
		return "", errors.New("custom server unavailable")
	}
	result, err := t.server.session.CallTool(ctx, &mcp.CallToolParams{Name: t.remote, Arguments: args})
	if err != nil {
		_ = t.server.closeSession()
		return "", errors.New("custom tool connection failed")
	}
	if result == nil {
		return "", errors.New("custom tool failed")
	}
	var data []byte
	if result.StructuredContent != nil {
		data, err = json.Marshal(result.StructuredContent)
	} else {
		var texts []string
		for _, content := range result.Content {
			text, ok := content.(*mcp.TextContent)
			if !ok {
				return "", errors.New("unsupported custom tool result")
			}
			texts = append(texts, text.Text)
		}
		data = []byte(strings.Join(texts, "\n"))
	}
	if err != nil {
		return "", errors.New("invalid custom tool result")
	}
	if result.IsError {
		data = append([]byte("Tool error: "), data...)
	}
	if len(data) > tools.MaxResultBytes {
		return "", tools.ErrResultTooLarge
	}
	return string(data), nil
}

// Group owns all servers started for one runtime.
type Group struct{ Servers []*Server }

func Open(ctx context.Context, store Store, registry *tools.Registry) (*Group, error) {
	group, err := StartGroup(ctx, store)
	if err != nil {
		return nil, err
	}
	if err := registry.RegisterBatch(group.Tools()); err != nil {
		_ = group.Close()
		return nil, err
	}
	return group, nil
}

// StartGroup discovers servers before their tools are published.
func StartGroup(ctx context.Context, store Store) (*Group, error) {
	entries, err := store.Load()
	if err != nil {
		return nil, err
	}
	group := &Group{}
	for _, name := range Names(entries) {
		server, err := Start(ctx, name, entries[name])
		if err != nil {
			if server != nil {
				_ = server.Close()
			}
			_ = group.Close()
			return nil, fmt.Errorf("custom server %s unavailable: %w", name, err)
		}
		group.Servers = append(group.Servers, server)
	}
	return group, nil
}

func (g *Group) Tools() []tools.Tool {
	if g == nil {
		return nil
	}
	var result []tools.Tool
	for _, server := range g.Servers {
		result = append(result, server.Tools...)
	}
	return result
}

func (g *Group) Close() error {
	if g == nil {
		return nil
	}
	var errs []error
	for _, server := range g.Servers {
		errs = append(errs, server.Close())
	}
	return errors.Join(errs...)
}
