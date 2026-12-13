// Package sessions defines completed conversation turns and durable storage.
package sessions

import (
	"context"
	"errors"
	"regexp"
	"strings"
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
	i := 0
	for i < len(messages) && messages[i].Role == llm.RoleSystem {
		if !plain(messages[i]) {
			return ErrCorrupt
		}
		i++
	}
	for i < len(messages) {
		next, err := consumeTurn(messages, i)
		if err != nil {
			return err
		}
		i = next
	}
	return nil
}

// ValidateTurn accepts exactly one complete user-to-final-assistant exchange.
func ValidateTurn(messages []llm.Message) error {
	if len(messages) > MaxMessages {
		return ErrLimit
	}
	next, err := consumeTurn(messages, 0)
	if err != nil {
		return err
	}
	if next != len(messages) {
		return ErrCorrupt
	}
	return nil
}

func plain(m llm.Message) bool {
	return strings.TrimSpace(m.Content) != "" && len(m.ToolCalls) == 0 && m.ToolCallID == "" && m.ToolName == ""
}

func consumeTurn(messages []llm.Message, at int) (int, error) {
	if at >= len(messages) || messages[at].Role != llm.RoleUser || !plain(messages[at]) {
		return 0, ErrCorrupt
	}
	at++
	for at < len(messages) {
		m := messages[at]
		at++
		if m.Role != llm.RoleAssistant || m.ToolCallID != "" || m.ToolName != "" {
			return 0, ErrCorrupt
		}
		if len(m.ToolCalls) == 0 {
			if !plain(m) {
				return 0, ErrCorrupt
			}
			return at, nil
		}
		ids := make(map[string]bool, len(m.ToolCalls))
		for _, call := range m.ToolCalls {
			if at >= len(messages) || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || ids[call.ID] {
				return 0, ErrCorrupt
			}
			ids[call.ID] = true
			result := messages[at]
			at++
			if result.Role != llm.RoleTool || result.ToolCallID != call.ID || result.ToolName != call.Name || len(result.ToolCalls) != 0 {
				return 0, ErrCorrupt
			}
		}
	}
	return 0, ErrCorrupt
}
