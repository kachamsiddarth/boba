package tui

import (
	"errors"
	"slices"

	"boba/internal/conversation"
)

type exportDone struct {
	path string
	err  error
}

func (m *model) exportConversation() {
	switch {
	case m.exporting:
		m.add("Export", "An export is already in progress.")
		return
	case m.cancelTurn != nil:
		m.add("Export", "Finish or cancel the active turn before exporting.")
		return
	case len(m.history) == 0:
		m.add("Export", conversation.ErrEmpty.Error()+".")
		return
	}
	// Messages and their tool-call fields are immutable once the turn completes.
	history := slices.Clone(m.history)
	meta := conversation.Metadata{Workspace: m.settings.Workspace, Model: m.settings.Model}
	secret := m.settings.ExportProviderCredential
	ctx, events := m.ctx, m.approval.events
	m.exporting = true
	m.add("Export", "Exporting conversation…")
	m.worker.Go(func() {
		path, err := conversation.Export(ctx, meta, history, secret)
		select {
		case events <- exportDone{path, err}:
		case <-ctx.Done():
		}
	})
}

func (m *model) finishExport(event exportDone) {
	m.exporting = false
	if event.err != nil {
		if !errors.Is(event.err, m.ctx.Err()) {
			m.add("Export error", event.err.Error())
		}
		return
	}
	m.add("Export", "Conversation exported successfully.\n"+event.path)
}
