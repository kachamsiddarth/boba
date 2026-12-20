package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

type CapsuleRelationshipKind string

const (
	CapsuleRecurrence        CapsuleRelationshipKind = "recurrence"
	CapsuleRelated           CapsuleRelationshipKind = "related"
	maxCorrelationCandidates                         = 64
)

type CapsuleRelationship struct {
	ID                                          int64
	RepositoryID, LeftCapsuleID, RightCapsuleID string
	LeftOperationID, RightOperationID           string
	Kind                                        CapsuleRelationshipKind
	Reason                                      string
	Evidence                                    RelationshipEvidence
	CreatedAt                                   time.Time
}

type RelationshipEvidence struct {
	SignatureVersion int      `json:"signature_version"`
	Signatures       []string `json:"signatures"`
	Matching         []string `json:"matching"`
	Different        []string `json:"different"`
	Unknown          []string `json:"unknown"`
}

type CorrelationDecision struct {
	OtherCapsuleID string
	Reason         string
	Relationship   *CapsuleRelationship
}

type CapsuleCorrelation struct {
	SourceReason string
	Decisions    []CorrelationDecision
	LimitReached bool
}

type failureEvidence struct {
	capsuleID             string
	execution             CapsuleExecution
	kind                  string
	signatures, compilers []string
}

// CorrelateCapsule reruns correlation for a single capsule against the most
// recent bounded page of other capsules in its checkout.
func (s *Store) CorrelateCapsule(ctx context.Context, capsuleID string) (CapsuleCorrelation, error) {
	result := CapsuleCorrelation{Decisions: []CorrelationDecision{}}
	if !validCapsuleToken(capsuleID) {
		return result, ErrInvalidCapsule
	}
	source, err := scanFailureEvidence(s.db.QueryRowContext(ctx, failureEvidenceSelect+" WHERE c.id=?", capsuleID))
	if err != nil {
		return result, err
	}
	if len(source.signatures) == 0 {
		result.SourceReason = "insufficient diagnostic evidence"
		return result, nil
	}
	rows, err := s.db.QueryContext(ctx, failureEvidenceSelect+`
 WHERE c.repo=? AND c.id<>? ORDER BY c.created_at DESC,c.id DESC LIMIT ?`,
		source.execution.RepositoryID, capsuleID, maxCorrelationCandidates+1)
	if err != nil {
		return result, ErrStore
	}
	defer rows.Close()
	for rows.Next() {
		if len(result.Decisions) == maxCorrelationCandidates {
			result.LimitReached = true
			break
		}
		other, err := scanFailureEvidence(rows)
		if err != nil {
			return result, err
		}
		result.Decisions = append(result.Decisions, compareFailures(source, other))
	}
	queryErr := rows.Err()
	closeErr := rows.Close()
	if queryErr != nil || closeErr != nil {
		return result, ErrStore
	}
	if err := s.persistCorrelation(ctx, &result); err != nil {
		return CapsuleCorrelation{}, err
	}
	return result, nil
}

func compareFailures(a, b failureEvidence) CorrelationDecision {
	decision := CorrelationDecision{OtherCapsuleID: b.capsuleID}
	x, y := a.execution, b.execution
	switch {
	case x.RepositoryID != y.RepositoryID:
		decision.Reason = "different repository"
	case len(a.signatures) == 0 || len(b.signatures) == 0:
		decision.Reason = "insufficient diagnostic evidence"
	case a.capsuleID == b.capsuleID || x.Executable != y.Executable ||
		x.WorkingDirectory != y.WorkingDirectory || *x.ExitCode != *y.ExitCode:
		decision.Reason = "different execution identity"
	default:
		r := CapsuleRelationship{RepositoryID: x.RepositoryID}
		r.Evidence = RelationshipEvidence{SignatureVersion: 1,
			Matching:  []string{"repository", "executable", "working directory", "exit code"},
			Different: []string{}, Unknown: []string{}}
		switch {
		case a.kind == b.kind && !slices.Equal(x.Arguments, y.Arguments):
			decision.Reason = "different command arguments"
		case a.kind == b.kind && slices.Equal(a.signatures, b.signatures):
			r.Kind, r.Reason = CapsuleRecurrence, "Same Go command and the same set of specific diagnostics."
			r.Evidence.Matching = append(r.Evidence.Matching, "execution kind", "ordered arguments", "diagnostic set")
			r.Evidence.Signatures = a.signatures
		case a.kind != b.kind && len(a.signatures) == 1 && len(b.signatures) == 1 &&
			len(a.compilers) == 1 && slices.Equal(a.compilers, b.compilers):
			r.Kind, r.Reason = CapsuleRelated, "Go test and Go build each reported the same specific compiler diagnostic."
			r.Evidence.Matching = append(r.Evidence.Matching, "compiler package, source location and diagnostic")
			r.Evidence.Different = append(r.Evidence.Different, "execution kind", "ordered arguments")
			r.Evidence.Signatures = a.compilers
		default:
			decision.Reason = "different or ambiguous diagnostic evidence"
		}
		if r.Kind != "" {
			r.LeftCapsuleID, r.RightCapsuleID = a.capsuleID, b.capsuleID
			r.LeftOperationID, r.RightOperationID = x.OperationID, y.OperationID
			if r.LeftCapsuleID > r.RightCapsuleID {
				r.LeftCapsuleID, r.RightCapsuleID = r.RightCapsuleID, r.LeftCapsuleID
				r.LeftOperationID, r.RightOperationID = r.RightOperationID, r.LeftOperationID
			}
			compareRelationshipProvenance(&r.Evidence, x, y)
			decision.Reason, decision.Relationship = r.Reason, &r
		}
	}
	return decision
}

func compareRelationshipProvenance(e *RelationshipEvidence, x, y CapsuleExecution) {
	var before, after executionProvenance
	_ = json.Unmarshal(x.Provenance, &before)
	_ = json.Unmarshal(y.Provenance, &after)
	for _, property := range []struct{ name, a, b string }{
		{"execution profile", before.ExecutionProfile, after.ExecutionProfile},
		{"revision", x.Commit, y.Commit},
		{"branch", x.Branch, y.Branch},
		{"dirty state", knownDirtyState(x.DirtyState), knownDirtyState(y.DirtyState)},
		{"Go executable version", before.ExecutableGoVersion, after.ExecutableGoVersion},
		{"OS", before.OS, after.OS},
		{"architecture", before.Architecture, after.Architecture},
	} {
		switch compareRecoveryEvidence(property.a, property.b) {
		case "unchanged":
			e.Matching = append(e.Matching, property.name)
		case "changed":
			e.Different = append(e.Different, property.name)
		default:
			e.Unknown = append(e.Unknown, property.name)
		}
	}
}

const failureEvidenceSelect = `SELECT c.id,c.repo,e.operation,e.executable,e.arguments,e.directory,
 e.exit_code,e.commit_sha,e.branch,e.dirty_state,e.provenance,o.content,p.content,
 coalesce(o.truncated=0 AND p.truncated=0,0)
 FROM capsules c JOIN capsule_executions e ON e.capsule_id=c.id AND e.operation=c.origin_operation AND e.outcome='FAILED'
 LEFT JOIN capsule_output o ON o.capsule_id=c.id AND o.operation=e.operation AND o.stream='stdout'
 LEFT JOIN capsule_output p ON p.capsule_id=c.id AND p.operation=e.operation AND p.stream='stderr'`

func scanFailureEvidence(row capsuleRow) (failureEvidence, error) {
	var f failureEvidence
	var arguments, provenance, stdout, stderr []byte
	var exit sql.NullInt64
	var complete bool
	e := &f.execution
	err := row.Scan(&f.capsuleID, &e.RepositoryID, &e.OperationID, &e.Executable, &arguments,
		&e.WorkingDirectory, &exit, &e.Commit, &e.Branch, &e.DirtyState, &provenance, &stdout, &stderr, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrCapsuleNotFound
	}
	if err != nil || len(arguments) > maxCapsuleEvidenceJSON || len(provenance) > maxCapsuleEvidenceJSON ||
		len(stdout) > MaxCapsuleStreamBytes || len(stderr) > MaxCapsuleStreamBytes || json.Unmarshal(arguments, &e.Arguments) != nil {
		return f, ErrStore
	}
	if !complete || !exit.Valid || exit.Int64 <= 0 || len(e.Arguments) == 0 {
		return f, nil
	}
	switch e.Arguments[0] {
	case "test":
		f.kind = "TEST"
	case "build":
		f.kind = "BUILD"
	}
	if recoveryRunner(f.kind, *e) == "" {
		return f, nil
	}
	code := int(exit.Int64)
	e.ExitCode, e.Provenance = &code, provenance
	f.signatures, f.compilers = failureSignatures(stdout, stderr)
	return f, nil
}
