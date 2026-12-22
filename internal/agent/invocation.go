package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"boba/internal/llm"
)

// ToolInvocation identifies an attempted call without retaining model arguments
// or the raw provider ID. Executors still authorize the call independently.
type ToolInvocation struct {
	RunID, CallFingerprint, Tool string
	RunState                     any `json:"-"`
}

type invocationKey struct{}

func withToolInvocation(ctx context.Context, runID string, call llm.ToolCall, state any) context.Context {
	fingerprint := sha256.Sum256([]byte(runID + "\x00" + call.ID))
	invocation := ToolInvocation{
		RunID: runID, CallFingerprint: hex.EncodeToString(fingerprint[:]), Tool: call.Name, RunState: state,
	}
	return context.WithValue(ctx, invocationKey{}, invocation)
}

func ToolInvocationFromContext(ctx context.Context) (ToolInvocation, bool) {
	value, ok := ctx.Value(invocationKey{}).(ToolInvocation)
	return value, ok
}
