package openai_compatible

import (
	"encoding/json"
	"strings"

	"boba/internal/llm"
)

// Wire types belong to this adapter, independently of the internal contract.
type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string  `json:"name"`
		Arguments *string `json:"arguments"`
	} `json:"function"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type chatRequest struct {
	Model             string        `json:"model"`
	Messages          []chatMessage `json:"messages"`
	Tools             []chatTool    `json:"tools,omitempty"`
	ToolChoice        string        `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool         `json:"parallel_tool_calls,omitempty"`
	IncludeReasoning  *bool         `json:"include_reasoning,omitempty"`
}

func encodeMessage(message llm.Message) (chatMessage, error) {
	wire := chatMessage{Role: string(message.Role), Content: message.Content}
	switch message.Role {
	case llm.RoleSystem, llm.RoleUser, llm.RoleAssistant, llm.RoleTool:
	default:
		return chatMessage{}, invalid("unsupported message role")
	}
	if message.Role == llm.RoleTool {
		if strings.TrimSpace(message.ToolCallID) == "" {
			return chatMessage{}, invalid("tool result requires a call ID")
		}
		wire.ToolCallID = message.ToolCallID
	} else if message.ToolCallID != "" {
		return chatMessage{}, invalid("unexpected tool result ID")
	}
	if len(message.ToolCalls) > 0 && message.Role != llm.RoleAssistant {
		return chatMessage{}, invalid("only assistant messages may request tools")
	}
	if strings.TrimSpace(message.Content) == "" && len(message.ToolCalls) == 0 && message.Role != llm.RoleTool {
		return chatMessage{}, invalid("message content is required")
	}
	for _, call := range message.ToolCalls {
		if !llm.ValidToolArguments(call.Arguments) {
			return chatMessage{}, invalid("assistant tool arguments must be a JSON object")
		}
		arguments := string(call.Arguments)
		entry := chatToolCall{ID: call.ID, Type: "function"}
		entry.Function.Name = call.Name
		entry.Function.Arguments = &arguments
		wire.ToolCalls = append(wire.ToolCalls, entry)
	}
	return wire, nil
}

func decodeMessage(wire chatMessage) (llm.Message, *llm.ProviderError) {
	if wire.Role != "assistant" || wire.ToolCallID != "" {
		return llm.Message{}, failure("expected an assistant message without a tool result ID")
	}
	if strings.TrimSpace(wire.Content) == "" && len(wire.ToolCalls) == 0 {
		return llm.Message{}, failure("assistant message contained no usable text or tool calls")
	}
	message := llm.Message{Role: llm.RoleAssistant, Content: wire.Content}
	for _, call := range wire.ToolCalls {
		switch {
		case call.Type != "function":
			return llm.Message{}, failure("unsupported assistant tool call type")
		case strings.TrimSpace(call.ID) == "":
			return llm.Message{}, failure("assistant tool call is missing its ID")
		case strings.TrimSpace(call.Function.Name) == "" || call.Function.Arguments == nil:
			return llm.Message{}, failure("assistant tool call is missing its function name or arguments")
		}
		message.ToolCalls = append(message.ToolCalls, llm.ToolCall{
			ID: call.ID, Name: call.Function.Name, Arguments: json.RawMessage(*call.Function.Arguments),
		})
	}
	return message, nil
}

type chatChoice struct {
	Message      chatMessage   `json:"message"`
	FinishReason string        `json:"finish_reason"`
	Error        *errorDetails `json:"error"`
}

type chatResponse struct {
	Choices []chatChoice  `json:"choices"`
	Error   *errorDetails `json:"error"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}
