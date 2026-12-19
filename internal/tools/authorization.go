package tools

import (
	"context"
	"errors"
	"log/slog"

	"boba/internal/permissions"
)

var (
	// ErrPermissionDenied means policy did not permit execution.
	ErrPermissionDenied = errors.New("tool unavailable because the current permission policy denies it")
	// ErrApprovalRejected means the user did not grant approval.
	ErrApprovalRejected = errors.New("tool approval was not granted")
	// ErrApprovalUnavailable means this run could not obtain safe approval.
	ErrApprovalUnavailable = errors.New("tool approval unavailable; an interactive approval is required")
)

// Authorization supplies the trusted policy and optional approval path.
type Authorization struct {
	Policy   permissions.PolicyEngine
	Approval permissions.ApprovalHandler
	Preview  permissions.Previewer
}

type requireApprovalKey struct{}

// WithRequiredApproval requires a trusted interactive approval even for calls
// that policy normally allows. Policy denials still take precedence.
func WithRequiredApproval(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireApprovalKey{}, true)
}

func (e *Executor) authorize(ctx context.Context, name, snapshot string) error {
	decision, err := e.authorization.Policy.Evaluate(ctx, permissions.Request{Tool: name})
	if ctx.Err() != nil {
		e.audit(ctx, name, permissions.Deny, "policy_canceled")
		return ctx.Err()
	}
	if err != nil {
		e.audit(ctx, name, permissions.Deny, "policy_error")
		return ErrInfrastructure
	}
	switch decision {
	case permissions.Allow:
		if ctx.Value(requireApprovalKey{}) == true {
			e.audit(ctx, name, permissions.RequireApproval, "untrusted_reference")
			return e.approve(ctx, name, snapshot)
		}
		e.audit(ctx, name, decision, "policy_allowed")
		return nil
	case permissions.Deny:
		e.audit(ctx, name, decision, "policy_denied")
		return ErrPermissionDenied
	case permissions.RequireApproval:
		e.audit(ctx, name, decision, "approval_required")
		return e.approve(ctx, name, snapshot)
	default:
		e.audit(ctx, name, permissions.Deny, "invalid_policy_decision")
		return ErrInfrastructure
	}
}

func (e *Executor) approve(ctx context.Context, name, snapshot string) error {
	if e.authorization.Approval == nil || e.authorization.Preview == nil {
		e.audit(ctx, name, permissions.Deny, "approval_unavailable")
		return ErrApprovalUnavailable
	}
	preview, err := e.authorization.Preview(name, snapshot)
	if err != nil || preview.Operation == "" {
		e.audit(ctx, name, permissions.Deny, "preview_unavailable")
		return ErrApprovalUnavailable
	}
	if err := ctx.Err(); err != nil {
		e.audit(ctx, name, permissions.Deny, "approval_canceled")
		return err
	}
	outcome, err := e.authorization.Approval.RequestApproval(ctx, permissions.ApprovalRequest{Tool: name, Preview: preview})
	switch {
	case ctx.Err() != nil:
		e.audit(ctx, name, permissions.Deny, "approval_canceled")
		return ctx.Err()
	case err != nil:
		e.audit(ctx, name, permissions.Deny, "approval_error")
		return ErrApprovalUnavailable
	case outcome == permissions.Approved:
		e.audit(ctx, name, permissions.Allow, "approval_granted")
		return nil
	case outcome == permissions.Rejected:
		e.audit(ctx, name, permissions.Deny, "approval_rejected")
		return ErrApprovalRejected
	default:
		e.audit(ctx, name, permissions.Deny, "approval_unavailable")
		return ErrApprovalUnavailable
	}
}

func (e *Executor) audit(ctx context.Context, name string, decision permissions.Decision, reason string) {
	attrs := []slog.Attr{slog.String("decision", string(decision)), slog.String("reason", reason)}
	if name != "" {
		attrs = append(attrs, slog.String("tool", name))
	}
	e.logger.LogAttrs(ctx, slog.LevelInfo, "tool authorization", attrs...)
}
