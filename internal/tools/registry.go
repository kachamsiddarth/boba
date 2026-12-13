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
