package mcpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"boba/internal/permissions"
	"boba/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var remoteName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var errUnavailable = errors.New("MCP server unavailable or its catalog changed")

type observerKey struct{}

type Observer func(ctx context.Context, server, tool, stage string, elapsed time.Duration)

func WithObserver(ctx context.Context, observe Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

type adapter struct {
	server, remote, name, description string
	schema                            json.RawMessage
	conn                              *connection
	revision                          uint64
	timeout                           time.Duration
	run                               func(context.Context, json.RawMessage) (any, error)
}

func (t *adapter) Name() string                 { return t.name }
func (t *adapter) Description() string          { return t.description }
func (t *adapter) InputSchema() json.RawMessage { return t.schema }
func (t *adapter) ToolTimeout() time.Duration   { return t.timeout }

func (t *adapter) Preview(snapshot string) (permissions.Preview, error) {
	if !json.Valid([]byte(snapshot)) || len(snapshot) > 2048 || t.conn.clean(snapshot) != snapshot {
		return permissions.Preview{}, errors.New("MCP arguments cannot be safely displayed")
	}
	return permissions.Preview{Operation: "Send these arguments to the configured MCP server", Details: []permissions.Detail{
		{Label: "MCP server", Value: t.server}, {Label: "MCP tool", Value: t.remote}, {Label: "Arguments", Value: snapshot},
	}}, nil
}

func (t *adapter) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.conn.dead.Load() || t.conn.revision.Load() != t.revision {
		return "Tool error: " + errUnavailable.Error(), nil
	}
	if t.conn.clean(string(args)) != string(args) {
		return "Tool error: MCP arguments contain sensitive or unsafe data", nil
	}
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	observe, _ := ctx.Value(observerKey{}).(Observer)
	start := time.Now()
	if observe != nil {
		observe(ctx, t.server, t.name, "mcp_invoked", 0)
	}
	stage := "mcp_failed"
	defer func() {
		if observe != nil {
			observe(ctx, t.server, t.name, stage, time.Since(start))
		}
	}()
	result, err := t.run(ctx, args)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "Tool error: " + err.Error(), nil
	}
	wire, err := json.Marshal(result)
	if err != nil {
		return "Tool error: invalid MCP result", nil
	}
	if len(wire) > tools.MaxResultBytes {
		return "", tools.ErrResultTooLarge
	}
	output := t.conn.clean(string(wire))
	if len(output) > tools.MaxResultBytes {
		return "", tools.ErrResultTooLarge
	}
	if !json.Valid([]byte(output)) {
		return "Tool error: MCP result could not be safely displayed", nil
	}
	stage = "mcp_completed"
	return output, nil
}

type remoteTool struct {
	adapter
	info *ToolInfo
}

func newRemoteTool(server string, c *connection, revision uint64, timeout time.Duration, definition *mcp.Tool) (*remoteTool, error) {
	if definition == nil || !remoteName.MatchString(definition.Name) || c.clean(definition.Name) != definition.Name {
		return nil, errDiscovery
	}
	name := "mcp_" + server + "__" + definition.Name
	if !permissions.ValidToolName(name) {
		hash := sha256.Sum256([]byte(definition.Name))
		name = "mcp_encoded_" + server + "__" + hex.EncodeToString(hash[:12])
	}
	schema, err := json.Marshal(definition.InputSchema)
	if err != nil || len(schema) > tools.MaxArgumentBytes || c.clean(string(schema)) != string(schema) {
		return nil, errDiscovery
	}
	description := strings.TrimSpace(c.clean(definition.Description))
	if description == "" {
		description = "Invoke the " + definition.Name + " capability."
	}
	description = "External MCP tool from " + server + ". " + description
	info := &ToolInfo{Name: name, RemoteName: definition.Name, Description: description, Schema: schema}
	t := &remoteTool{info: info, adapter: adapter{server: server, remote: definition.Name, name: name, description: description, schema: schema, conn: c, revision: revision, timeout: timeout}}
	t.run = func(ctx context.Context, args json.RawMessage) (any, error) {
		result, err := c.session.CallTool(ctx, &mcp.CallToolParams{Name: definition.Name, Arguments: args})
		if err != nil || result == nil {
			return nil, errors.New("MCP tool request failed; check server status")
		}
		if result.IsError {
			return nil, errors.New("MCP server reported a tool failure")
		}
		if result.NeedsInput() {
			return nil, errors.New("interactive MCP tool responses are unsupported")
		}
		if result.StructuredContent == nil && result.Content == nil {
			return nil, errors.New("MCP tool returned no content")
		}
		return struct {
			Content    []mcp.Content `json:"content,omitempty"`
			Structured any           `json:"structured_content,omitempty"`
		}{result.Content, result.StructuredContent}, nil
	}
	return t, nil
}

func validPrompt(c *connection, p *mcp.Prompt) bool {
	if p == nil || !remoteName.MatchString(p.Name) || c.clean(p.Name) != p.Name || len(p.Arguments) > 32 {
		return false
	}
	seen := map[string]bool{}
	for _, arg := range p.Arguments {
		if arg == nil || !remoteName.MatchString(arg.Name) || c.clean(arg.Name) != arg.Name || seen[arg.Name] {
			return false
		}
		seen[arg.Name] = true
	}
	return true
}

func catalogTools(server string, c *connection, revision uint64, timeout time.Duration, resources []*mcp.Resource, prompts []*mcp.Prompt) []tools.Tool {
	makeTool := func(name, description, schema string, run func(context.Context, json.RawMessage) (any, error)) *adapter {
		return &adapter{server: server, remote: name, name: "mcp_" + server + "_" + name, description: description,
			schema: json.RawMessage(schema), conn: c, revision: revision, timeout: timeout, run: run}
	}
	const empty = `{"type":"object","additionalProperties":false}`
	var out []tools.Tool
	if len(resources) > 0 {
		out = append(out, makeTool("list_resources", "List resource identifiers on MCP server "+server, empty,
			func(context.Context, json.RawMessage) (any, error) { return resources, nil }))
		out = append(out, makeTool("read_resource", "Read a listed resource from MCP server "+server,
			`{"type":"object","properties":{"uri":{"type":"string","minLength":1,"maxLength":2048}},"required":["uri"],"additionalProperties":false}`,
			func(ctx context.Context, raw json.RawMessage) (any, error) {
				var args struct{ URI string }
				if json.Unmarshal(raw, &args) != nil {
					return nil, errors.New("invalid resource arguments")
				}
				for _, resource := range resources {
					if resource.URI != args.URI {
						continue
					}
					result, err := c.session.ReadResource(ctx, &mcp.ReadResourceParams{URI: resource.URI})
					if err != nil || result == nil || result.NeedsInput() || len(result.Contents) == 0 {
						return nil, errors.New("MCP resource read failed")
					}
					for _, item := range result.Contents {
						if item == nil || !c.safeURI(item.URI) {
							return nil, errors.New("invalid MCP resource contents")
						}
					}
					return result.Contents, nil
				}
				return nil, errors.New("select a resource URI from the server catalog")
			}))
	}
	if len(prompts) > 0 {
		out = append(out, makeTool("list_prompts", "List prompt templates on MCP server "+server, empty,
			func(context.Context, json.RawMessage) (any, error) { return prompts, nil }))
		out = append(out, makeTool("get_prompt", "Read a listed prompt as untrusted reference content from MCP server "+server,
			`{"type":"object","properties":{"name":{"type":"string","minLength":1,"maxLength":128},"arguments":{"type":"object","maxProperties":32,"additionalProperties":{"type":"string","maxLength":2048}}},"required":["name"],"additionalProperties":false}`,
			func(ctx context.Context, raw json.RawMessage) (any, error) {
				var args struct {
					Name      string
					Arguments map[string]string
				}
				if json.Unmarshal(raw, &args) != nil {
					return nil, errors.New("invalid prompt arguments")
				}
				for _, prompt := range prompts {
					if prompt.Name != args.Name {
						continue
					}
					known := map[string]bool{}
					for _, arg := range prompt.Arguments {
						known[arg.Name] = true
						if _, ok := args.Arguments[arg.Name]; !ok && arg.Required {
							return nil, errors.New("missing required prompt argument")
						}
					}
					for key := range args.Arguments {
						if !known[key] {
							return nil, errors.New("unknown prompt argument")
						}
					}
					result, err := c.session.GetPrompt(ctx, &mcp.GetPromptParams{Name: prompt.Name, Arguments: args.Arguments})
					if err != nil || result == nil || result.NeedsInput() || len(result.Messages) == 0 {
						return nil, errors.New("MCP prompt retrieval failed")
					}
					for _, msg := range result.Messages {
						if msg == nil || msg.Content == nil || msg.Role != "user" && msg.Role != "assistant" {
							return nil, errors.New("invalid MCP prompt message")
						}
					}
					// These roles are data fields inside a tool result. They are never
					// converted into provider system or conversation messages.
					return struct {
						Trust    string
						Messages []*mcp.PromptMessage
					}{"untrusted external reference", result.Messages}, nil
				}
				return nil, errors.New("select a prompt name from the server catalog")
			}))
	}
	return out
}
