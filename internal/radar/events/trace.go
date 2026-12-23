package events

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"boba/internal/permissions"
)

const KindAgentTrace = "AGENT_TRACE"

// AgentTrace contains only local correlation and numeric runtime metadata.
// Task, reference, arguments, tool output and provider errors are excluded.
type AgentTrace struct {
	ExecutionID       string `json:"execution_id"`
	ChildExecutionID  string `json:"child_execution_id,omitempty"`
	BatchID           string `json:"batch_id,omitempty"`
	AgentID           string `json:"agent_id"`
	Role              string `json:"role"`
	Stage             string `json:"stage"`
	SkillName         string `json:"skill_name,omitempty"`
	MCPServer         string `json:"mcp_server,omitempty"`
	MCPTool           string `json:"mcp_tool,omitempty"`
	Assignment        int    `json:"assignment,omitempty"`
	ProviderRequests  int    `json:"provider_requests,omitempty"`
	ProviderLimit     int    `json:"provider_limit,omitempty"`
	ToolAttempts      int    `json:"tool_attempts,omitempty"`
	ToolLimit         int    `json:"tool_limit,omitempty"`
	ChildAdmissions   int    `json:"child_admissions,omitempty"`
	ChildLimit        int    `json:"child_limit,omitempty"`
	ChildRequests     int    `json:"child_requests,omitempty"`
	ChildRequestLimit int    `json:"child_request_limit,omitempty"`
	ChildToolAttempts int    `json:"child_tool_attempts,omitempty"`
	ChildToolLimit    int    `json:"child_tool_limit,omitempty"`
	ElapsedMS         int64  `json:"elapsed_ms,omitempty"`
	TaskBytes         int    `json:"task_bytes,omitempty"`
	ReferenceBytes    int    `json:"reference_bytes,omitempty"`
	OmittedEvents     int    `json:"omitted_events,omitempty"`
}

type TimedTrace struct {
	At    time.Time
	Trace AgentTrace
}

func validTrace(t AgentTrace) bool {
	if !permissions.ValidToolName(t.ExecutionID) || !permissions.ValidToolName(t.AgentID) ||
		(t.ChildExecutionID != "" && !permissions.ValidToolName(t.ChildExecutionID)) ||
		(t.BatchID != "" && !validID(t.BatchID)) || (t.Role != "mom" && t.Role != "child") {
		return false
	}
	switch t.Stage {
	case "mcp_connecting", "mcp_connected", "mcp_connection_failed", "mcp_discovering", "mcp_discovered", "mcp_discovery_failed", "mcp_shutdown":
		return permissions.ValidToolName(t.MCPServer) && t.MCPTool == ""
	case "mcp_invoked", "mcp_completed", "mcp_failed":
		return permissions.ValidToolName(t.MCPServer) && permissions.ValidToolName(t.MCPTool)
	case "skill_loaded", "skill_resource_read":
		return t.SkillName == "" || permissions.ValidToolName(t.SkillName)
	case "skill_load_failed":
		return t.SkillName == ""
	case "started", "resumed", "completed", "failed", "cancelled", "deadline_exceeded", "paused",
		"delegation_requested", "delegation_rejected", "assignment_admitted", "assignment_rejected", "batch_completed", "results_returned":
		return true
	}
	return false
}

// AppendTrace reuses Radar's append path and storage limits. A separate
// retention allowance keeps trace activity from evicting engineering events.
func (s *Store) AppendTrace(ctx context.Context, repo, segment string, input []TimedTrace, retention time.Duration) error {
	if len(input) == 0 {
		return nil
	}
	if len(input) > 128 || !permissions.ValidToolName(segment) {
		return ErrStore
	}
	batch := make([]Event, 0, len(input))
	for i, item := range input {
		if !validTrace(item.Trace) || item.At.IsZero() {
			return ErrStore
		}
		batch = append(batch, Event{Repo: repo, Kind: KindAgentTrace, At: item.At.UTC(), Source: "agent",
			Fingerprint: digest("trace\x00" + segment + "\x00" + strconv.Itoa(i)), Data: Metadata{Trace: &input[i].Trace}})
	}
	cutoff := s.now().Add(-retention)
	return s.appendBatch(ctx, repo, batch, nil, &cutoff)
}

// Trace returns a forward page by parent or child execution ID.
func (s *Store) Trace(ctx context.Context, execution string, after int64, limit int) ([]Event, error) {
	if !permissions.ValidToolName(execution) || after < 0 || limit < 1 || limit > 100 {
		return nil, errors.New("invalid agent trace page")
	}
	if execution == "latest" {
		err := s.db.QueryRowContext(ctx, `SELECT json_extract(data,'$.trace.execution_id')
 FROM events WHERE kind='AGENT_TRACE' ORDER BY id DESC LIMIT 1`).Scan(&execution)
		if errors.Is(err, sql.ErrNoRows) {
			return []Event{}, nil
		}
		if err != nil {
			return nil, ErrStore
		}
	}
	return s.readEvents(ctx, `SELECT id,repo,kind,at,source,branch,commit_sha,fingerprint,data FROM events
 WHERE kind='AGENT_TRACE' AND id>? AND (json_extract(data,'$.trace.execution_id')=?
 OR json_extract(data,'$.trace.child_execution_id')=?) ORDER BY id LIMIT ?`, after, execution, execution, limit)
}
