package app

import (
	"context"
	"errors"

	"boba/internal/radar/indexing"
	"boba/internal/radar/sidecar"
)

var ErrRadarGitHubRequired = errors.New("Radar requires a valid GitHub connection")

// RadarKnowledge exposes typed, explicitly enabled local diagnostics.
func (a *Application) RadarKnowledge() (*sidecar.Knowledge, error) {
	if a.radarSidecar == nil {
		return nil, sidecar.ErrKnowledgeDisabled
	}
	return a.radarSidecar.Knowledge()
}

// NewRadarIndexer opts into discovery under explicitly selected roots. The
// existing Device Flow connection is checked before Radar activation.
func (a *Application) NewRadarIndexer(ctx context.Context, roots []string) (*indexing.Service, error) {
	knowledge, err := a.RadarKnowledge()
	if err != nil {
		return nil, err
	}
	if _, _, _, err := a.GitHubStatus(ctx); err != nil {
		return nil, errors.Join(ErrRadarGitHubRequired, err)
	}
	return indexing.New(roots, knowledge)
}
