// Package mcpclient adapts configured MCP servers to Boba's tool executor.
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"boba/internal/config"
	"boba/internal/radar/events"
	"boba/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxItems = 64

type Status struct {
	Name, Transport, State, Protocol string
	Issue                            string
	Enabled, StderrReceived          bool
	Tools                            []*ToolInfo
	Resources                        []*mcp.Resource
	Prompts                          []*mcp.Prompt
	RejectedTools                    int
}

type ToolInfo struct {
	Name, RemoteName, Description string
	Schema                        json.RawMessage
}

type Activity struct{ Server, Stage string }

type Manager struct {
	mu               sync.Mutex
	servers          []*server
	registry         *tools.Registry
	startup, request time.Duration
	lookup           func(string) string
	providerKey      string
	events           []Activity
	closed           bool
}

type server struct {
	name          string
	config        config.MCPServer
	conn          *connection
	owned         []string
	status        Status
	lastAttempt   time.Time
	lastDiscovery time.Time
	revision      uint64
}

type connection struct {
	session  *mcp.ClientSession
	cleanup  func()
	stderr   diagnosticSink
	display  []events.CapsuleDisplay
	revision atomic.Uint64
	dead     atomic.Bool
}

func Open(ctx context.Context, cfg config.MCP, lookup func(string) string, registry *tools.Registry, providerKey string) *Manager {
	startup, request, _ := cfg.Timeouts()
	m := &Manager{registry: registry, startup: startup, request: request, lookup: lookup, providerKey: providerKey}
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		settings := cfg.Servers[name]
		s := &server{name: name, config: settings, status: Status{Name: name, Transport: settings.Transport, Enabled: cfg.Enabled && settings.IsEnabled(), State: "disabled"}}
		m.servers = append(m.servers, s)
	}
	// A slow endpoint cannot delay or starve discovery of another endpoint.
	var workers sync.WaitGroup
	for _, s := range m.servers {
		if !s.status.Enabled {
			continue
		}
		m.record(s.name, "connecting")
		workers.Go(func() { m.connect(ctx, s) })
	}
	workers.Wait()
	for _, s := range m.servers {
		if s.status.Enabled {
			m.recordStatus(s)
		}
	}
	return m
}

func (m *Manager) connect(ctx context.Context, s *server) {
	s.lastAttempt = time.Now()
	s.status.State = "connection_failed"
	s.status.Protocol = ""
	s.status.Issue = ""
	s.status.Tools, s.status.Resources, s.status.Prompts = nil, nil, nil
	s.status.RejectedTools = 0
	if ctx.Err() != nil {
		s.status.Issue = "MCP startup canceled"
		return
	}
	c := &connection{}
	transport, cleanup, secrets, err := transport(s.config, m.request, m.lookup, &c.stderr)
	if err != nil {
		s.status.Issue = err.Error()
		return
	}
	c.cleanup = cleanup
	c.display = append(c.display, events.NewCapsuleDisplay("", m.providerKey))
	for _, secret := range secrets {
		c.display = append(c.display, events.NewCapsuleDisplay("", secret))
	}
	change := func() { c.revision.Add(1) }
	client := mcp.NewClient(&mcp.Implementation{Name: "boba", Version: "dev"}, &mcp.ClientOptions{
		Capabilities:               &mcp.ClientCapabilities{},
		Logger:                     slog.New(slog.NewTextHandler(io.Discard, nil)),
		MultiRoundTrip:             &mcp.MultiRoundTripOptions{Disabled: true},
		ToolListChangedHandler:     func(context.Context, *mcp.ToolListChangedRequest) { change() },
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) { change() },
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) { change() },
	})
	check, cancel := context.WithTimeout(ctx, m.startup)
	defer cancel()
	c.session, err = client.Connect(check, transport, nil)
	s.status.StderrReceived = c.stderr.received.Load()
	if err != nil {
		cleanup()
		s.status.Issue = "MCP handshake failed; check endpoint, executable, and authentication"
		if check.Err() != nil {
			s.status.Issue = "MCP startup deadline or cancellation"
		}
		return
	}
	s.conn = c
	go func() {
		_ = c.session.Wait()
		c.dead.Store(true)
	}()
	s.status.Protocol = c.session.InitializeResult().ProtocolVersion
	m.discover(check, s)
}

func (m *Manager) discover(ctx context.Context, s *server) {
	s.lastDiscovery = time.Now()
	c := s.conn
	revision := c.revision.Load()
	status := Status{Name: s.name, Transport: s.config.Transport, Enabled: true, State: "discovery_failed", Protocol: s.status.Protocol, StderrReceived: c.stderr.received.Load(),
		Issue: "MCP capability catalog is invalid, unavailable, or exceeds limits"}
	var expose []tools.Tool
	capable := c.session.InitializeResult().Capabilities
	if capable == nil {
		s.status = status
		return
	}
	if capable.Tools != nil {
		definitions, err := pages(ctx, func(ctx context.Context, cursor string) ([]*mcp.Tool, string, error) {
			page, err := c.session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
			if err != nil || page == nil {
				return nil, "", errDiscovery
			}
			return page.Tools, page.NextCursor, nil
		})
		if err != nil {
			s.status = status
			return
		}
		local := tools.NewRegistry()
		known := map[string]bool{}
		for _, definition := range definitions {
			t, err := newRemoteTool(s.name, c, revision, m.request, definition)
			if err != nil {
				status.RejectedTools++
				continue
			}
			if known[t.Name()] {
				status.RejectedTools++
				s.status = status
				return
			}
			known[t.Name()] = true
			if local.Register(t) != nil {
				status.RejectedTools++
				continue
			}
			status.Tools = append(status.Tools, t.info)
			expose = append(expose, t)
		}
	}
	if capable.Resources != nil {
		result, err := pages(ctx, func(ctx context.Context, cursor string) ([]*mcp.Resource, string, error) {
			page, err := c.session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
			if err != nil || page == nil {
				return nil, "", errDiscovery
			}
			return page.Resources, page.NextCursor, nil
		})
		if err != nil {
			s.status = status
			return
		}
		known := map[string]bool{}
		for _, item := range result {
			if item == nil || !c.safeURI(item.URI) || known[item.URI] {
				continue
			}
			known[item.URI] = true
			status.Resources = append(status.Resources, &mcp.Resource{URI: item.URI, Name: c.clean(item.Name), MIMEType: c.clean(item.MIMEType), Description: c.clean(item.Description)})
		}
		expose = append(expose, catalogTools(s.name, c, revision, m.request, status.Resources, nil)...)
	}
	if capable.Prompts != nil {
		result, err := pages(ctx, func(ctx context.Context, cursor string) ([]*mcp.Prompt, string, error) {
			page, err := c.session.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
			if err != nil || page == nil {
				return nil, "", errDiscovery
			}
			return page.Prompts, page.NextCursor, nil
		})
		if err != nil {
			s.status = status
			return
		}
		known := map[string]bool{}
		for _, item := range result {
			if !validPrompt(c, item) || known[item.Name] {
				continue
			}
			known[item.Name] = true
			prompt := &mcp.Prompt{Name: item.Name, Description: c.clean(item.Description)}
			for _, arg := range item.Arguments {
				prompt.Arguments = append(prompt.Arguments, &mcp.PromptArgument{Name: arg.Name, Description: c.clean(arg.Description), Required: arg.Required})
			}
			status.Prompts = append(status.Prompts, prompt)
		}
		expose = append(expose, catalogTools(s.name, c, revision, m.request, nil, status.Prompts)...)
	}
	slices.SortFunc(status.Tools, func(a, b *ToolInfo) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(status.Resources, func(a, b *mcp.Resource) int { return strings.Compare(a.URI, b.URI) })
	slices.SortFunc(status.Prompts, func(a, b *mcp.Prompt) int { return strings.Compare(a.Name, b.Name) })
	if c.revision.Load() != revision || ctx.Err() != nil || m.registry.Replace(s.owned, expose) != nil {
		s.status = status
		return
	}
	s.owned = nil
	for _, t := range expose {
		s.owned = append(s.owned, t.Name())
	}
	status.State = "connected"
	status.Issue = ""
	s.status = status
	s.revision = revision
}

var errDiscovery = errors.New("MCP catalog discovery failed")

func pages[T any](ctx context.Context, load func(context.Context, string) ([]T, string, error)) ([]T, error) {
	var results []T
	cursor := ""
	seen := map[string]bool{}
	for range 8 {
		items, next, err := load(ctx, cursor)
		if err != nil || len(results)+len(items) > maxItems || len(next) > 4096 || seen[next] {
			return nil, errDiscovery
		}
		results = append(results, items...)
		if next == "" {
			return results, nil
		}
		seen[next] = true
		cursor = next
	}
	return nil, errDiscovery
}

func (c *connection) clean(value string) string {
	for _, display := range c.display {
		value = display.Text(value)
	}
	return value
}

func (c *connection) safeURI(raw string) bool {
	u, err := url.Parse(raw)
	return len(raw) <= 2048 && err == nil && u.IsAbs() && u.User == nil && c.clean(raw) == raw
}

func (m *Manager) record(name, stage string) {
	if len(m.events) < 64 {
		m.events = append(m.events, Activity{name, stage})
	}
}

func (m *Manager) recordStatus(s *server) {
	if s.conn != nil {
		m.record(s.name, "connected")
		m.record(s.name, "discovering")
	}
	if s.status.State == "connected" {
		m.record(s.name, "discovered")
	} else {
		m.record(s.name, s.status.State)
	}
}

func (m *Manager) DrainActivity() []Activity {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.events
	m.events = nil
	return out
}

func (m *Manager) Status() []Status {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Status, 0, len(m.servers))
	for _, s := range m.servers {
		status := s.status
		if s.conn != nil {
			status.StderrReceived = s.conn.stderr.received.Load()
			if s.conn.dead.Load() {
				status.State = "disconnected"
			}
		}
		out = append(out, status)
	}
	return out
}

// Refresh applies notifications between turns and retries a failed connection
// only on a later turn with a cooldown. It never retries an invocation.
func (m *Manager) NeedsRefresh() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	for _, s := range m.servers {
		if !s.status.Enabled {
			continue
		}
		if s.conn == nil || s.conn.dead.Load() {
			if len(s.owned) != 0 || time.Since(s.lastAttempt) >= 30*time.Second {
				return true
			}
		} else if time.Since(s.lastAttempt) >= time.Second &&
			(s.revision != s.conn.revision.Load() || s.status.State == "discovery_failed" || time.Since(s.lastDiscovery) >= 30*time.Second) {
			return true
		}
	}
	return false
}

func (m *Manager) Refresh(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, m.startup)
	defer cancel()
	for _, s := range m.servers {
		if ctx.Err() != nil {
			return
		}
		if !s.status.Enabled {
			continue
		}
		if s.conn == nil || s.conn.dead.Load() {
			if len(s.owned) != 0 {
				_ = m.registry.Replace(s.owned, nil)
				s.owned = nil
			}
			if time.Since(s.lastAttempt) < 30*time.Second {
				continue
			}
			s.close()
			m.record(s.name, "connecting")
			m.connect(ctx, s)
			m.recordStatus(s)
		} else if s.revision != s.conn.revision.Load() || s.status.State == "discovery_failed" ||
			time.Since(s.lastDiscovery) >= 30*time.Second {
			if time.Since(s.lastAttempt) < time.Second {
				continue
			}
			s.lastAttempt = time.Now()
			s.conn.revision.Add(1) // Prior adapters must fail closed if a refresh cannot reconfirm their catalog.
			m.discover(ctx, s)
			m.recordStatus(s)
		}
	}
}

func (s *server) close() {
	if s.conn == nil {
		return
	}
	s.conn.dead.Store(true)
	_ = s.conn.session.Close()
	s.conn.cleanup()
	s.conn = nil
}

func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	var wg sync.WaitGroup
	for _, s := range m.servers {
		if s.conn != nil {
			m.record(s.name, "shutdown")
		}
		wg.Go(s.close)
	}
	wg.Wait()
	return nil
}
