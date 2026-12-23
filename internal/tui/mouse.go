package tui

import tea "charm.land/bubbletea/v2"

func (m *model) scrollWheel(button tea.MouseButton) {
	const linesPerWheelEvent = 3
	var delta int
	switch button {
	case tea.MouseWheelUp:
		delta = -linesPerWheelEvent
	case tea.MouseWheelDown:
		delta = linesPerWheelEvent
	default:
		return
	}
	if (m.pending != nil && m.pending.ctx.Err() == nil) || m.customScreen != nil {
		return
	}
	if m.contextPanel.open {
		m.scrollContext(delta)
		return
	}
	m.conversation.move(delta)
}

// scrollbar describes the visual viewport indicator.
type scrollbar struct {
	start, size, travel int
}

func (v *viewport) scrollbar() scrollbar {
	total, height := len(v.rows), v.height
	if total <= height || height <= 0 {
		return scrollbar{}
	}
	size := max(1, height*height/total)
	travel := height - size
	return scrollbar{start: v.top * travel / (total - height), size: size, travel: travel}
}
