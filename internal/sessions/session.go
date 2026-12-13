// Package sessions defines completed conversation turns and durable storage.
package sessions

import (
	"context"
	"errors"
	"regexp"
	"time"

	"boba/internal/llm"
)

var (
	ErrInvalidName     = errors.New("session name must be 1 to 64 lowercase letters, digits, underscores, or hyphens")
	ErrNotFound        = errors.New("session not found; create it with boba sessions new NAME")
	ErrExists          = errors.New("session name already exists")
	ErrConflict        = errors.New("session changed during this run; reload it before retrying")
	ErrLimit           = errors.New("session history exceeds its safety limit; start a new session")
	ErrCorrupt         = errors.New("session transcript is invalid; use a different session or restore a backup")
	ErrMissingDatabase = errors.New("session database does not exist")
	ErrUnavailable     = errors.New("session database is unavailable")
)

const (
	MaxMessages = 10000
	MaxBytes    = 32 << 20
)

var namePattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return ErrInvalidName
	}
	return nil
}

// Session has an immutable ID and an optimistic concurrency revision.
type Session struct {
	ID, Name             string
	CreatedAt, UpdatedAt time.Time
	Revision             int64
}

// Store returns a consistent session snapshot and commits only complete turns.
type Store interface {
	Create(context.Context, string) (Session, error)
	List(context.Context) ([]Session, error)
	Load(context.Context, string) (Session, []llm.Message, error)
	Append(context.Context, Session, []llm.Message) error
	Delete(context.Context, string) error
}

// ValidateHistory checks provider message ordering without interpreting tool arguments.
func ValidateHistory(messages []llm.Message) error {
	if len(messages) > MaxMessages {
		return ErrLimit
	}
	if _, _, err := llm.CompletedTurns(messages); err != nil {
		return ErrCorrupt
	}
	return nil
}

// ValidateTurn accepts exactly one complete user-to-final-assistant exchange.
func ValidateTurn(messages []llm.Message) error {
	if len(messages) > MaxMessages {
		return ErrLimit
	}
	if err := llm.ValidateCompletedTurn(messages); err != nil {
		return ErrCorrupt
	}
	return nil
}
