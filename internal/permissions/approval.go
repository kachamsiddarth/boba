package permissions

import "context"

// Outcome distinguishes consent, rejection, and unavailable input.
type Outcome uint8

const (
	Unavailable Outcome = iota
	Rejected
	Approved
)

// Detail is a named literal field for local display only.
type Detail struct{ Label, Value string }

// Preview contains a trusted operation summary and the relevant literal fields.
type Preview struct {
	Operation string
	Details   []Detail
}

// Previewer describes the immutable validated JSON snapshot of a tool call.
type Previewer func(tool, arguments string) (Preview, error)

// ApprovalRequest describes one operation. It carries no credential or model-supplied description.
type ApprovalRequest struct {
	Tool    string
	Preview Preview
}

// ApprovalHandler requests consent for one operation without reusing prior responses.
type ApprovalHandler interface {
	RequestApproval(context.Context, ApprovalRequest) (Outcome, error)
}
