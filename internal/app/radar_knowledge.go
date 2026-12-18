package app

import "boba/internal/radar/sidecar"

// RadarKnowledge exposes typed, explicitly enabled local diagnostics.
func (a *Application) RadarKnowledge() (*sidecar.Knowledge, error) {
	if a.radarSidecar == nil {
		return nil, sidecar.ErrKnowledgeDisabled
	}
	return a.radarSidecar.Knowledge()
}
