package indexing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"boba/internal/radar/sidecar"
)

var ErrStaleResult = errors.New("Radar result is stale or no longer available")

// WaitIdle confirms that the sidecar has drained its single knowledge operation.
// Canceling the Go request alone cannot confirm native inference has ended.
func (s *Service) WaitIdle(ctx context.Context) error {
	backend, ok := s.backend.(interface {
		Capabilities(context.Context) (sidecar.Capabilities, error)
	})
	if !ok {
		return sidecar.ErrKnowledgeDisabled
	}
	interval := time.NewTicker(150 * time.Millisecond)
	defer interval.Stop()
	for {
		_, err := backend.Capabilities(ctx)
		var remote *sidecar.RemoteError
		if !errors.As(err, &remote) || remote.Code != -32002 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-interval.C:
		}
	}
}

type preferenceBackend interface {
	SetPreference(context.Context, string, sidecar.Candidate) error
	Pins(context.Context, []string, int) (sidecar.PinPage, error)
}

func (s *Service) RepositoryStats(ctx context.Context) ([]sidecar.RepositoryStat, error) {
	backend, ok := s.backend.(interface {
		RepositoryStats(context.Context, []string) ([]sidecar.RepositoryStat, error)
	})
	if !ok {
		return nil, sidecar.ErrKnowledgeDisabled
	}
	repositories := s.Repositories()
	if len(repositories) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(repositories))
	for _, repo := range repositories {
		ids = append(ids, repo.ID)
	}
	return backend.RepositoryStats(ctx, ids)
}

// ResultID identifies one specific file snapshot and chunk across searches.
func ResultID(ref sidecar.Candidate) string {
	return sum([]byte(ref.RepositoryID + ":" + ref.ChunkID + ":" + ref.Fingerprint))
}

func validReference(ref sidecar.Candidate) bool {
	return digestString(ref.RepositoryID) && digestString(ref.ChunkID) && digestString(ref.Fingerprint) &&
		portablePath(ref.Path) && strings.Count(ref.Path, "/") <= maxDepth &&
		ref.Language != "" && language(ref.Path) == ref.Language && ref.StartLine > 0 &&
		ref.EndLine >= ref.StartLine && !math.IsNaN(ref.Score) && ref.Score >= -1 && ref.Score <= 1
}

func (s *Service) Inspect(ctx context.Context, ref sidecar.Candidate) (Match, error) {
	if !validReference(ref) {
		return Match{}, ErrSearchInput
	}
	repos, err := s.searchRepositories([]string{ref.RepositoryID})
	if err != nil {
		return Match{}, err
	}
	backend, ok := s.backend.(retrievalBackend)
	if !ok {
		return Match{}, sidecar.ErrKnowledgeDisabled
	}
	bodies, err := backend.CandidateBodies(ctx, []sidecar.CandidateKey{ref.CandidateKey})
	if err != nil {
		return Match{}, err
	}
	if len(bodies) != 1 {
		return Match{}, sidecar.ErrProtocol
	}
	body := bodies[0]
	lines, reason := currentSourceLines(ctx, repos[ref.RepositoryID], ref)
	if err := ctx.Err(); err != nil {
		return Match{}, err
	}
	if reason != "" {
		return Match{}, fmt.Errorf("%w: %s", ErrStaleResult, reason)
	}
	if body == nil {
		return Match{}, fmt.Errorf("%w: indexed chunk no longer available", ErrStaleResult)
	}
	if !utf8.ValidString(body.Content) || len(body.Content) == 0 || len(body.Content) > 448 ||
		sum([]byte(body.Content)) != body.ContentHash {
		return Match{}, sidecar.ErrProtocol
	}
	if !matchesSource(lines, ref, body.Content) {
		return Match{}, fmt.Errorf("%w: indexed excerpt no longer matches the source range", ErrStaleResult)
	}
	return Match{ref, body.Content}, nil
}

func (s *Service) SetPreference(ctx context.Context, action string, ref sidecar.Candidate) error {
	if !validReference(ref) {
		return ErrSearchInput
	}
	switch action {
	case "pin", "dismiss":
		if _, err := s.Inspect(ctx, ref); err != nil {
			return err
		}
	case "unpin":
		if _, err := s.searchRepositories([]string{ref.RepositoryID}); err != nil {
			return err
		}
	default:
		return ErrSearchInput
	}
	backend, ok := s.backend.(preferenceBackend)
	if !ok {
		return sidecar.ErrKnowledgeDisabled
	}
	return backend.SetPreference(ctx, action, ref)
}

func (s *Service) Pins(ctx context.Context, offset int) (sidecar.PinPage, error) {
	if offset < 0 || offset >= 1024 {
		return sidecar.PinPage{}, ErrSearchInput
	}
	backend, ok := s.backend.(preferenceBackend)
	if !ok {
		return sidecar.PinPage{}, sidecar.ErrKnowledgeDisabled
	}
	repositories := s.Repositories()
	if len(repositories) == 0 {
		return sidecar.PinPage{}, nil
	}
	ids := make([]string, 0, len(repositories))
	for _, repo := range repositories {
		ids = append(ids, repo.ID)
	}
	page, err := backend.Pins(ctx, ids, offset)
	if err != nil {
		return sidecar.PinPage{}, err
	}
	if len(page.References) > 8 {
		return sidecar.PinPage{}, sidecar.ErrProtocol
	}
	for _, ref := range page.References {
		if !validReference(ref) {
			return sidecar.PinPage{}, sidecar.ErrProtocol
		}
		if _, err := s.searchRepositories([]string{ref.RepositoryID}); err != nil {
			return sidecar.PinPage{}, err
		}
	}
	return page, nil
}
