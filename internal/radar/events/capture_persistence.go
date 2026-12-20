package events

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"
)

func (s *Store) saveFailedCapture(ctx context.Context, kind string, c *commandCapture, start, finish string) {
	switch c.execution.Outcome {
	case CapsuleExecutionFailed:
	case CapsuleExecutionCanceled:
		c.options.warning("Radar skipped Bug Capsule capture for a canceled command.")
		return
	case CapsuleExecutionTimedOut:
		c.options.warning("Radar skipped Bug Capsule capture for a timed-out command.")
		return
	default:
		c.options.warning("Radar skipped Bug Capsule capture because no supported nonzero process exit was observed.")
		return
	}
	write, cancel := c.options.evidenceContext(ctx, 5*time.Second)
	defer cancel()
	title := "Go test execution failed"
	if kind == "BUILD" {
		title = "Go build execution failed"
	}
	capsule, err := s.CreateCapsule(write, title, c.execution)
	if err != nil {
		c.options.warning("Radar could not save the Bug Capsule.")
		return
	}
	if c.options.OnCapsuleSaved != nil {
		c.options.OnCapsuleSaved(capsule.ID)
	}

	var missing []string
	for _, out := range []CapsuleOutput{c.stdout, c.stderr} {
		err := s.StoreCapsuleOutput(write, capsule.ID, c.execution.OperationID, out)
		if errors.Is(err, ErrCapsuleConflict) {
			// A retry must not overwrite the original captured stream.
			saved, readErr := s.CapsuleOutput(write, capsule.ID, c.execution.OperationID, out.Stream)
			if readErr == nil && bytes.Equal(saved.Content, out.Content) && saved.Truncated == out.Truncated &&
				saved.Redacted == out.Redacted && bytes.Equal(saved.Metadata, out.Metadata) {
				err = nil
			}
		}
		if err != nil {
			missing = append(missing, out.Stream)
		}
	}
	hasOutput := len(missing) == 0
	for _, link := range []struct{ fingerprint, role string }{{start, "started"}, {finish, "failure"}} {
		var eventID int64
		err := s.db.QueryRowContext(write, "SELECT id FROM events WHERE repo=? AND fingerprint=?",
			c.execution.RepositoryID, link.fingerprint).Scan(&eventID)
		if err == nil {
			err = s.LinkCapsuleEvent(write, capsule.ID, eventID, link.role)
		}
		if err != nil && !errors.Is(err, ErrCapsuleConflict) {
			missing = append(missing, "Radar "+link.role+" event link")
		}
	}
	if len(missing) != 0 {
		c.options.warning("Radar saved Bug Capsule " + capsule.ID + " with partial evidence. Could not save " + strings.Join(missing, ", ") + ".")
	} else {
		c.options.warning("Radar saved Bug Capsule " + capsule.ID + ".")
	}
	if hasOutput {
		correlate, cancel := c.options.evidenceContext(ctx, 3*time.Second)
		defer cancel()
		if _, err := s.CorrelateCapsule(correlate, capsule.ID); err != nil {
			c.options.warning("Radar could not save Bug Capsule relationships.")
		}
	}
}
