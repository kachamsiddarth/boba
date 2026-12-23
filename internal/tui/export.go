package tui

import (
	"errors"
	"slices"

	"boba/internal/conversation"
	"boba/internal/llm"
)

type exportDone struct {
	path string
	err  error
}

func (m *model) exportConversation() {
	if m.exporting {
		m.add("Export", "An export is already in progress.")
		return
	}
	var activity []conversation.Activity
	for _, item := range m.entries {
		if item.inHistory || item.label == "Export" || item.label == "Export error" {
			continue
		}
		activity = append(activity, conversation.Activity{Label: item.label, Text: item.text})
	}
	if len(m.history) == 0 && len(activity) == 0 {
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
		path, err := conversation.ExportWithActivity(ctx, meta, history, activity, secret)
		select {
		case events <- exportDone{path, err}:
		case <-ctx.Done():
		}
	})
}

func (m *model) markExportedTurn(turn []llm.Message) {
	start := m.turnEntryStart
	if start >= 0 && start < len(m.entries) && m.entries[start].label == "You" {
		m.entries[start].inHistory = true
	}
	if turn[len(turn)-1].Role == llm.RoleAssistant {
		m.entries[len(m.entries)-1].inHistory = true
	}
	for _, message := range turn {
		if message.Role != llm.RoleTool {
			continue
		}
		// Completed tool results are already rendered in full from history.
		for i := max(0, start); i < len(m.entries); i++ {
			switch m.entries[i].label {
			case "Tool result", "Tool error", "Tool interrupted":
				m.entries[i].inHistory = true
			}
		}
		break
	}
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
