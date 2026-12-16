package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"boba/internal/llm"
	"boba/internal/permissions"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// MaxArgumentBytes bounds tool input before any parsing.
	MaxArgumentBytes = 64 << 10
	// MaxResultBytes is the largest result passed back to the model.
	MaxResultBytes = 64 << 10
	// DefaultTimeout is the cooperative deadline per tool call.
	DefaultTimeout = 10 * time.Second
	// MaxToolTimeout bounds explicitly configured tool deadlines.
	MaxToolTimeout = 2 * time.Minute
)

var (
	// ErrUnknownTool identifies unregistered or invalid tool names.
	ErrUnknownTool = errors.New("unknown or invalid tool name")
	// ErrInvalidArguments identifies syntax, size, and schema errors.
	ErrInvalidArguments = errors.New("invalid tool arguments")
	// ErrToolFailed identifies an ordinary execution failure.
	ErrToolFailed = errors.New("tool execution failed")
	// ErrToolTimeout identifies a tool deadline reached before the run deadline.
	ErrToolTimeout = errors.New("tool execution timed out")
	// ErrResultTooLarge means the entire result was discarded.
	ErrResultTooLarge = errors.New("tool result exceeds 64 KiB and was discarded")
	// ErrInfrastructure identifies fatal executor failures. Tools can wrap it to
	// signal an infrastructure failure without exposing underlying diagnostics.
	ErrInfrastructure = errors.New("tool executor infrastructure failure")
)

// Executor mediates all calls to registered tool implementations.
type Executor struct {
	registry      *Registry
	logger        *slog.Logger
	timeout       time.Duration
	authorization Authorization
}

// NewExecutor assembles a validated executor.
func NewExecutor(registry *Registry, logger *slog.Logger, timeout time.Duration, authorization Authorization) (*Executor, error) {
	if registry == nil || logger == nil || timeout <= 0 || authorization.Policy == nil {
		return nil, ErrInfrastructure
	}
	return &Executor{registry: registry, logger: logger, timeout: timeout, authorization: authorization}, nil
}

// Execute validates one call and invokes its registered implementation at most once.
// It returns only safe errors and drops oversized results in full.
func (e *Executor) Execute(ctx context.Context, call llm.ToolCall) (result string, err error) {
	if e == nil || e.registry == nil || e.logger == nil || e.timeout <= 0 || e.authorization.Policy == nil {
		return "", ErrInfrastructure
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !permissions.ValidToolName(call.Name) {
		e.audit(ctx, "", permissions.Deny, "unknown_tool")
		return "", ErrUnknownTool
	}
	entry, ok := e.registry.lookup(call.Name)
	if !ok {
		e.audit(ctx, "", permissions.Deny, "unknown_tool")
		return "", ErrUnknownTool
	}
	start := time.Now()
	defer func() {
		e.logger.DebugContext(ctx, "tool call completed", "tool", entry.definition.Name, "duration", time.Since(start), "success", err == nil)
	}()
	if entry.validate == nil {
		return "", ErrInfrastructure
	}
	if len(call.Arguments) > MaxArgumentBytes {
		return "", fmt.Errorf("%w: input exceeds 64 KiB", ErrInvalidArguments)
	}
	// Freeze the input once. Neither the preview nor the handler can mutate it.
	snapshot := string(call.Arguments)
	if !json.Valid([]byte(snapshot)) {
		return "", fmt.Errorf("%w: expected valid JSON", ErrInvalidArguments)
	}
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(snapshot))
	if err != nil {
		return "", fmt.Errorf("%w: expected valid JSON", ErrInvalidArguments)
	}
	if err := entry.validate(value); err != nil {
		return "", fmt.Errorf("%w: input does not match the tool schema", ErrInvalidArguments)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := e.authorize(ctx, entry.definition.Name, snapshot); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	timeout := e.timeout
	if configured, ok := entry.tool.(interface{ ToolTimeout() time.Duration }); ok {
		if d := configured.ToolTimeout(); d > 0 && d <= MaxToolTimeout {
			timeout = d
		}
	}
	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err = invoke(toolCtx, entry.tool, json.RawMessage(snapshot))
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, ErrInfrastructure):
		return "", ErrInfrastructure
	case toolCtx.Err() != nil:
		return "", ErrToolTimeout
	case errors.Is(err, ErrResultTooLarge):
		return "", ErrResultTooLarge
	case err != nil:
		return "", ErrToolFailed
	case len(result) > MaxResultBytes:
		return "", ErrResultTooLarge
	default:
		return result, nil
	}
}

func invoke(ctx context.Context, tool Tool, input json.RawMessage) (output string, err error) {
	defer func() {
		if recover() != nil {
			output, err = "", ErrInfrastructure
		}
	}()
	return tool.Execute(ctx, input)
}
