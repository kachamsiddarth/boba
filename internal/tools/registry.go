// Package tools registers trusted tool implementations and validates their calls.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"

	"boba/internal/llm"
	"boba/internal/permissions"
)

// ToolAvailability describes a registered tool's current permission status.
// The definition is safe to display locally or advertise to the provider only
// when Available is true.
type ToolAvailability struct {
	Definition llm.ToolDefinition
	Decision   permissions.Decision
	Available  bool
	Reason     string
	RuleSource string
}

// Tool is a trusted implementation. Execute must honor context cancellation.
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	Execute(context.Context, json.RawMessage) (string, error)
}

type registered struct {
	tool       Tool
	definition llm.ToolDefinition
	validate   func(any) error
}

// Registry holds validated tools. Lookups and registration are safe concurrently.
// Register implementations with stable metadata and concurrency-safe methods.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]registered
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]registered)}
}

// Restricted snapshots the named registrations, sharing the already validated
// tool implementations. The owner must keep them open while the view is in use.
func (r *Registry) Restricted(names []string) *Registry {
	scoped := NewRegistry()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range names {
		if entry, ok := r.entries[name]; ok {
			scoped.entries[name] = entry
		}
	}
	return scoped
}

// Register validates and snapshots tool metadata before publishing the entry.
func (r *Registry) Register(tool Tool) error {
	return r.RegisterBatch([]Tool{tool})
}

// RegisterBatch validates all entries before publishing any of them.
func (r *Registry) RegisterBatch(batch []Tool) error {
	pending := make(map[string]registered, len(batch))
	for _, tool := range batch {
		entry, err := prepareRegistration(tool)
		if err != nil {
			return err
		}
		name := entry.definition.Name
		if _, exists := pending[name]; exists {
			return errors.New("tool name is already registered")
		}
		pending[name] = entry
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range pending {
		if _, exists := r.entries[name]; exists {
			return errors.New("tool name is already registered")
		}
	}
	if r.entries == nil {
		r.entries = make(map[string]registered)
	}
	for name, entry := range pending {
		r.entries[name] = entry
	}
	return nil
}

// Replace removes owned entries and publishes a replacement batch atomically.
// Existing tool metadata is retained if validation or collision checks fail.
func (r *Registry) Replace(owned []string, batch []Tool) error {
	pending := make(map[string]registered, len(batch))
	for _, tool := range batch {
		entry, err := prepareRegistration(tool)
		if err != nil {
			return err
		}
		if _, exists := pending[entry.definition.Name]; exists {
			return errors.New("tool name is already registered")
		}
		pending[entry.definition.Name] = entry
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	remove := make(map[string]bool, len(owned))
	for _, name := range owned {
		remove[name] = true
	}
	for name := range pending {
		if _, exists := r.entries[name]; exists && !remove[name] {
			return errors.New("tool name is already registered")
		}
	}
	for name := range remove {
		delete(r.entries, name)
	}
	for name, entry := range pending {
		r.entries[name] = entry
	}
	return nil
}

func prepareRegistration(tool Tool) (registered, error) {
	if nilTool(tool) {
		return registered{}, errors.New("tool is required")
	}
	name, description := tool.Name(), tool.Description()
	if !permissions.ValidToolName(name) {
		return registered{}, errors.New("tool name must contain 1–64 letters, digits, underscores, or hyphens")
	}
	if strings.TrimSpace(description) == "" || len(description) > 4096 {
		return registered{}, errors.New("tool description must be nonempty and at most 4096 bytes")
	}
	schema := tool.InputSchema()
	if len(schema) > MaxArgumentBytes {
		return registered{}, errors.New("tool schema exceeds 64 KiB")
	}
	schema = slices.Clone(schema)
	validate, err := compileSchema(schema)
	if err != nil {
		return registered{}, err
	}
	return registered{tool, llm.ToolDefinition{Name: name, Description: description, InputSchema: schema}, validate}, nil
}

func nilTool(tool Tool) bool {
	if tool == nil {
		return true
	}
	value := reflect.ValueOf(tool)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Interface:
		return value.IsNil()
	}
	return false
}

func (r *Registry) lookup(name string) (registered, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[name]
	return entry, ok
}

// Get returns the registered tool and whether it exists.
func (r *Registry) Get(name string) (Tool, bool) {
	entry, ok := r.lookup(name)
	return entry.tool, ok
}

func (r *Registry) snapshot() []registered {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entries := make([]registered, 0, len(r.entries))
	for _, entry := range r.entries {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b registered) int { return strings.Compare(a.definition.Name, b.definition.Name) })
	return entries
}

// List returns a new slice of tools sorted by registered name.
func (r *Registry) List() []Tool {
	var result []Tool
	for _, entry := range r.snapshot() {
		result = append(result, entry.tool)
	}
	return result
}

// Definitions returns independent copies of the provider-facing definitions.
func (r *Registry) Definitions() []llm.ToolDefinition {
	var result []llm.ToolDefinition
	for _, entry := range r.snapshot() {
		definition := entry.definition
		definition.InputSchema = slices.Clone(definition.InputSchema)
		result = append(result, definition)
	}
	return result
}

// Availability evaluates every registered tool through the same policy engine
// used by the executor. Approval-required tools are available for discovery;
// their execution still goes through the executor's approval gate.
func (r *Registry) Availability(ctx context.Context, policy permissions.PolicyEngine) ([]ToolAvailability, error) {
	if r == nil || policy == nil {
		return nil, ErrInfrastructure
	}
	entries := r.snapshot()
	result := make([]ToolAvailability, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		decision, err := policy.Evaluate(ctx, permissions.Request{Tool: entry.definition.Name})
		if err != nil {
			return nil, ErrInfrastructure
		}
		status := ToolAvailability{Definition: cloneDefinition(entry.definition), Decision: decision}
		if source, ok := policy.(interface{ ExplicitRule(string) bool }); ok {
			status.RuleSource = "default"
			if source.ExplicitRule(entry.definition.Name) {
				status.RuleSource = "explicit"
			}
		}
		switch decision {
		case permissions.Allow:
			status.Available, status.Reason = true, "permitted by active policy"
		case permissions.RequireApproval:
			status.Available, status.Reason = true, "requires interactive approval"
		case permissions.Deny:
			status.Reason = "denied by active permission policy"
		default:
			return nil, ErrInfrastructure
		}
		result = append(result, status)
	}
	return result, nil
}

// AvailableDefinitions returns only tools currently allowed or eligible for
// interactive approval. Call it before each provider request; Execute always
// evaluates the policy again to close the discovery-to-execution race.
func (r *Registry) AvailableDefinitions(ctx context.Context, policy permissions.PolicyEngine) ([]llm.ToolDefinition, error) {
	statuses, err := r.Availability(ctx, policy)
	if err != nil {
		return nil, err
	}
	var definitions []llm.ToolDefinition
	for _, status := range statuses {
		if status.Available {
			definitions = append(definitions, status.Definition)
		}
	}
	return definitions, nil
}

func cloneDefinition(definition llm.ToolDefinition) llm.ToolDefinition {
	definition.InputSchema = slices.Clone(definition.InputSchema)
	return definition
}
