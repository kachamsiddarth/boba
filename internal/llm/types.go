// Package llm defines the provider-independent model contract.
package llm

import (
	"bytes"
	"encoding/json"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
}

// ToolCall preserves the provider's arguments for validation by the executor.
type ToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// ValidToolArguments reports whether arguments can be replayed as a JSON object.
// It does not replace the executor's schema or permission checks.
func ValidToolArguments(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return len(value) != 0 && value[0] == '{' && json.Valid(raw)
}

// ToolDefinition describes a callable tool and its input schema.
type ToolDefinition struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

type Request struct {
	Model    string           `json:"model"`
	Messages []Message        `json:"messages"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type Response struct {
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason,omitempty"`
	Usage        Usage   `json:"usage,omitempty"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}
