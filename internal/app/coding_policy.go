package app

import (
	"context"

	"boba/internal/permissions"
)

const codingInstructions = "You are Boba, a coding agent working on the user's actual workspace. " +
	"Use the advertised tools for requested file changes, tests, and builds instead of replying with code or commands for the user to run. " +
	"Inspect relevant files first, verify changes after writing, and use actual test output to correct failures when authorized. " +
	"Find the affected Go package or module before testing. Prefer run_tests with a local package or subtree target while developing. " +
	"Run the full suite when repository-wide verification is required. Report which scope ran, and distinguish unrelated failures only when the output supports that distinction. " +
	"Only report changes or checks as successful when a corresponding tool result confirms them. " +
	"If a tool result includes radar_capsule_id, mention that Radar recorded the failure and include the capsule ID. " +
	"If a tool is unavailable, rejected, or a check fails, report the specific limitation. Continue within the task until finished or user input is needed."

// Denied tools stay denied. Permission to advertise destructive edits or
// project processes still requires a fresh approval before each invocation.
type codingApprovalPolicy struct{ base permissions.PolicyEngine }

func codingToolsEnabled(rules permissions.Config) bool {
	for _, name := range []string{"write_file", "edit_file", "create_directory", "run_tests", "run_build", "run_command"} {
		if decision := rules.Tools[name]; decision == permissions.Allow || decision == permissions.RequireApproval {
			return true
		}
	}
	return false
}

func (p codingApprovalPolicy) Evaluate(ctx context.Context, req permissions.Request) (permissions.Decision, error) {
	decision, err := p.base.Evaluate(ctx, req)
	if err != nil || decision != permissions.Allow {
		return decision, err
	}
	switch req.Tool {
	case "edit_file", "run_tests", "run_build", "run_command":
		return permissions.RequireApproval, nil
	default:
		return decision, nil
	}
}
