package tui

import (
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Warm Charcoal keeps ordinary transcript rows on a single surface.
const (
	backgroundColor = "#1C1B1F"
	surfaceColor    = "#242228"
	elevatedColor   = "#302A32"
	accentColor     = "#E9A0B1"
	secondaryAccent = "#B97889"
	borderColor     = "#49343F"
	separatorColor  = "#79505F"
	textColor       = "#E8E2E5"
	metadataColor   = "#AFA6AD"
	successColor    = "#8CCFAD"
	errorColor      = "#E58B98"
	warningColor    = "#D8BE91"
)

var (
	textStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(textColor))
	muted     = textStyle.Foreground(lipgloss.Color(metadataColor))
	rose      = textStyle.Foreground(lipgloss.Color(accentColor))
	yellow    = textStyle.Foreground(lipgloss.Color(warningColor))
	green     = textStyle.Foreground(lipgloss.Color(successColor))
	red       = textStyle.Foreground(lipgloss.Color(errorColor))
	cursor    = rose.Bold(true).Underline(true)
	frameBG   = ansi.Style{}.BackgroundColor(lipgloss.Color(backgroundColor)).String()
	frameText = ansi.Style{}.ForegroundColor(lipgloss.Color(textColor)).String()
)
