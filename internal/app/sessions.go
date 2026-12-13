package app

import (
	"context"
	"fmt"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/sessions"
	"boba/internal/storage/sqlite"
)

// OpenSessions resolves storage independent of provider construction.
func OpenSessions(ctx context.Context, cfg config.Config, create bool) (sessions.Store, func() error, error) {
	path, err := cfg.Storage.Resolve(cfg.Workspace)
	if err != nil {
		return nil, nil, err
	}
	store, err := sqlite.Open(ctx, path, create)
	if err != nil {
		return nil, nil, err
	}
	return store, store.Close, nil
}

// RunSession loads one snapshot and commits only the newly completed turn.
func (s *RunService) RunSession(ctx context.Context, store sessions.Store, name, message string) (llm.Response, error) {
	if store == nil {
		return llm.Response{}, sessions.ErrUnavailable
	}
	session, history, err := store.Load(ctx, name)
	if err != nil {
		return llm.Response{}, err
	}
	response, turn, err := s.agent.Continue(ctx, history, message)
	if err != nil {
		return llm.Response{}, err
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	if err := store.Append(ctx, session, turn); err != nil {
		return llm.Response{}, fmt.Errorf("completed turn was not confirmed saved: %w", err)
	}
	return response, nil
}
