// Package integrations manages compiled-in integrations for one run service.
package integrations

import (
	"errors"
	"sync"

	"boba/internal/tools"
)

// Integration supplies existing Boba tools. Initialization must be local.
type Integration interface {
	ID() string
	Initialize() error
	Tools() []tools.Tool
	Close() error
}

type Manager struct {
	started  []Integration
	once     sync.Once
	closeErr error
}

// Start initializes integrations and publishes their tools as a single batch.
// A failed start closes every attempted integration, including a partial start.
func Start(registry *tools.Registry, integrations ...Integration) (*Manager, error) {
	if registry == nil {
		return nil, errors.New("integration registry is required")
	}
	ids := make(map[string]bool, len(integrations))
	for _, integration := range integrations {
		if integration == nil {
			return nil, errors.New("integration is required")
		}
		id := integration.ID()
		if id == "" || ids[id] {
			return nil, errors.New("missing or duplicate integration ID")
		}
		ids[id] = true
	}
	m := &Manager{}
	var batch []tools.Tool
	for _, integration := range integrations {
		m.started = append(m.started, integration)
		if err := integration.Initialize(); err != nil {
			return nil, errors.Join(errors.New("integration initialization failed"), m.Close())
		}
		batch = append(batch, integration.Tools()...)
	}
	if err := registry.RegisterBatch(batch); err != nil {
		return nil, errors.Join(errors.New("integration tool registration failed"), m.Close())
	}
	return m, nil
}

// Close releases resources in reverse initialization order. It is idempotent.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.once.Do(func() {
		for i := len(m.started) - 1; i >= 0; i-- {
			if err := m.started[i].Close(); err != nil {
				m.closeErr = errors.New("integration shutdown failed")
			}
		}
	})
	return m.closeErr
}
