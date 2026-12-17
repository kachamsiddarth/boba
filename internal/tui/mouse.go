package tui

import tea "charm.land/bubbletea/v2"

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
	start := v.top * travel / (total - height)
	return scrollbar{start: start, size: size, travel: travel}
}

func (m *model) mouse(event tea.MouseMsg) {
	if _, release := event.(tea.MouseReleaseMsg); release {
		m.scrollDragging = false
		return
	}
	if m.pending != nil || m.width < 12 || m.height < 5 {
		return
	}
	position := event.Mouse()
	if m.contextPanel.open {
		if _, wheel := event.(tea.MouseWheelMsg); wheel {
			switch position.Button {
			case tea.MouseWheelUp:
				m.scrollContext(-3)
			case tea.MouseWheelDown:
				m.scrollContext(3)
			}
		}
		return
	}
	row := position.Y - m.headerHeight()
	inConversation := row >= 0 && row < m.conversation.height && position.X >= 0 && position.X < m.width
	bar := m.conversation.scrollbar()
	switch event.(type) {
	case tea.MouseWheelMsg:
		if !inConversation {
			return
		}
		switch position.Button {
		case tea.MouseWheelUp:
			m.conversation.move(-3)
		case tea.MouseWheelDown:
			m.conversation.move(3)
		}
	case tea.MouseClickMsg:
		if !inConversation || position.Button != tea.MouseLeft || bar.travel == 0 ||
			position.X != m.inset()+m.contentWidth()-1 {
			return
		}
		m.scrollDragging = true
		m.scrollGrab = bar.size / 2
		if row >= bar.start && row < bar.start+bar.size {
			m.scrollGrab = row - bar.start
			return
		}
		m.moveThumb(row, bar.travel)
	case tea.MouseMotionMsg:
		if m.scrollDragging && bar.travel > 0 {
			m.moveThumb(row, bar.travel)
		}
	}
}

func (m *model) moveThumb(row, travel int) {
	position := min(travel, max(0, row-m.scrollGrab))
	last := len(m.conversation.rows) - m.conversation.height
	m.conversation.top = (position*last + travel/2) / travel
}
