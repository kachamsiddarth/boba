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
}

type invocationKey struct{}

func withToolInvocation(ctx context.Context, runID string, call llm.ToolCall) context.Context {
	fingerprint := sha256.Sum256([]byte(runID + "\x00" + call.ID))
	return context.WithValue(ctx, invocationKey{}, ToolInvocation{
		RunID: runID, CallFingerprint: hex.EncodeToString(fingerprint[:]), Tool: call.Name,
	})
}

func ToolInvocationFromContext(ctx context.Context) (ToolInvocation, bool) {
	value, ok := ctx.Value(invocationKey{}).(ToolInvocation)
	return value, ok
}
