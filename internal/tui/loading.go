package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

const bubbleInterval = 180 * time.Millisecond

var bubbleFrames = [...]string{"◌", "◉", "●", "◉"}
var asciiFrames = [...]string{"o", "O", "@", "O"}

type loadingAnimation struct {
	frame int
	seq   uint64
	stop  context.CancelFunc
}

type bubbleTick uint64

func (m *model) loading() bool {
	return (m.cancelTurn != nil && m.pending == nil && m.activity != "Canceling") ||
		m.radar.cancel != nil || m.capsuleBusy || m.githubCancel != nil ||
		m.exporting || (m.customScreen != nil && m.customScreen.stage == "running")
}

func (m *model) loadingLabel(label string) string {
	if !m.loading() {
		return label
	}
	if m.settings.ASCII {
		return asciiFrames[m.animation.frame] + " " + label
	}
	return bubbleFrames[m.animation.frame] + " " + label
}

func (m *model) workStatus() string {
	switch {
	case m.cancelTurn != nil && m.activity != "":
		return m.activity
	case m.capsuleBusy:
		return "Loading capsule data…"
	case m.exporting:
		return "Exporting conversation…"
	case m.customScreen != nil && m.customScreen.stage == "running":
		return "Working with custom tools…"
	default:
		return m.status()
	}
}

func (m *model) Update(event tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	a := &m.animation
	if tick, ok := event.(bubbleTick); ok {
		if a.stop != nil && a.seq == uint64(tick) {
			a.stop()
			a.stop = nil
			a.frame = (a.frame + 1) % len(bubbleFrames)
		}
	} else {
		_, cmd = m.update(event)
	}
	if !m.loading() {
		if a.stop != nil {
			a.stop()
			a.stop = nil
		}
		a.frame = 0
		return m, cmd
	}
	if a.stop != nil {
		return m, cmd
	}
	ctx, stop := context.WithCancel(m.ctx)
	a.stop = stop
	a.seq++
	tick := bubbleTick(a.seq)
	return m, tea.Batch(cmd, func() tea.Msg {
		timer := time.NewTimer(bubbleInterval)
		defer timer.Stop()
		select {
		case <-timer.C:
			return tick
		case <-ctx.Done():
			return nil
		}
	})
}
