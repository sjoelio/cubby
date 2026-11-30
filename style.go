package main

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
)

// Theme.
var (
	cFg     = lipgloss.Color("#C0CAF5")
	cMuted  = lipgloss.Color("#565F89")
	cBorder = lipgloss.Color("#3B4261")
	cViolet = lipgloss.Color("#BB9AF7")
	cCyan   = lipgloss.Color("#7DCFFF")
	cBlue   = lipgloss.Color("#7AA2F7")
	cGreen  = lipgloss.Color("#9ECE6A")
	cAmber  = lipgloss.Color("#E0AF68")
	cPink   = lipgloss.Color("#F7768E")
	cRowBg  = lipgloss.Color("#292E42")
	cCellBg = lipgloss.Color("#7AA2F7")
	cMarkBg = lipgloss.Color("#283457")
	cInk    = lipgloss.Color("#16161E")

	fg    = lipgloss.NewStyle().Foreground(cFg)
	muted = lipgloss.NewStyle().Foreground(cMuted)
	bold  = lipgloss.NewStyle().Foreground(cViolet).Bold(true)
)

var (
	numberRe = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
)

func oneLine(err error) string { return cleanCell(err.Error()) }

func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	width := lipgloss.Width(s)
	if width > w {
		r := []rune(s)
		r = r[:min(len(r), w)]
		for len(r) > 0 && lipgloss.Width(string(r))+1 > w {
			r = r[:len(r)-1]
		}
		s = string(r) + "…"
		width = lipgloss.Width(s)
	}
	return s + strings.Repeat(" ", max(w-width, 0))
}

// clip shortens s to w columns without padding it.
func clip(s string, w int) string {
	if lipgloss.Width(s) <= w {
		return s
	}
	return fit(s, w)
}

// cleanCell makes text from a database safe to print on one line. Control
// characters would break the layout, and escape sequences would reach the terminal.
func cleanCell(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// cellText is a value as the grid shows it. Only the start of a long value is
// measured and drawn: a single cell can hold megabytes.
func cellText(s string) string {
	const longest = 256
	if len(s) > longest {
		s = strings.ToValidUTF8(s[:longest], "")
	}
	return cleanCell(s)
}

func pane(content string, w, h int, active bool) string {
	color := cBorder
	if active {
		color = cViolet
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(color).
		Width(w - 2).
		Height(h - 2).
		MaxHeight(h).
		Render(content)
}

func cellStyle(v string) lipgloss.Style {
	switch {
	case v == "NULL":
		return muted.Italic(true)
	case v == "true":
		return lipgloss.NewStyle().Foreground(cGreen)
	case v == "false":
		return lipgloss.NewStyle().Foreground(cPink)
	case numberRe.MatchString(v):
		return lipgloss.NewStyle().Foreground(cCyan)
	case dateRe.MatchString(v):
		return lipgloss.NewStyle().Foreground(cViolet)
	}
	return fg
}

func modal(content string, color lipgloss.Color) string {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(color).
		Padding(1, 2).
		Render(content)
}

func highlightSQL(s string) string {
	style := lipgloss.NewStyle().Foreground(cFg)
	switch {
	case strings.HasPrefix(s, "UPDATE"):
		style = lipgloss.NewStyle().Foreground(cAmber)
	case strings.HasPrefix(s, "INSERT"):
		style = lipgloss.NewStyle().Foreground(cGreen)
	case strings.HasPrefix(s, "DELETE"):
		style = lipgloss.NewStyle().Foreground(cPink)
	}
	return style.Render(s)
}
