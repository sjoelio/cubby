package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"cubby/internal/sqltext"
)

// cellView is what the cell viewer shows. It is a snapshot, because a query that ends
// while the viewer is open can replace the grid.
type cellView struct {
	column string
	row    int    // counted from 1
	typ    string // the column's type, or "" when unknown
	value  string
	pretty bool // the value is JSON, shown indented

	// The value as lines of the width it was last wrapped to, kept because a long value
	// is slow to wrap on every frame.
	lines []string
	width int
	top   int // the first line on screen
}

// startCellView opens the viewer on the value under the cursor.
func (m *model) startCellView() {
	g := m.gridData()
	if len(g.Rows) == 0 || len(g.Headers) == 0 {
		m.flash = "No value to view"
		return
	}
	v := &cellView{column: g.Headers[m.colCursor], row: m.rowCursor + 1, value: g.Rows[m.rowCursor][m.colCursor]}
	types := g.Types
	if m.tab == 0 {
		types = m.table().Types
	}
	if m.colCursor < len(types) {
		v.typ = types[m.colCursor]
	}
	m.viewing = v
	m.screen = screenCell
}

// viewerText is the value as the viewer lays it out: JSON indented, tabs as spaces, and
// other control characters, which would upset the terminal, as spaces.
func viewerText(s string) (string, bool) {
	pretty := false
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		var out bytes.Buffer
		if json.Indent(&out, []byte(t), "", "  ") == nil {
			s, pretty = out.String(), true
		}
	}
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\r\n", "\n"), "�")
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s), pretty
}

// wrap lays the value out to width, unless it already is.
func (v *cellView) wrap(width int) {
	if v.lines != nil && v.width == width {
		return
	}
	text, pretty := viewerText(v.value)
	v.pretty, v.width = pretty, width
	v.lines = strings.Split(ansi.Wrap(text, width, ""), "\n")
}

// cellViewSize is the room for the value: its width and how many lines show at once.
func (m *model) cellViewSize() (int, int) {
	return max(m.w-10, 20), max(m.h-12, 3)
}

func (m *model) updateCellView(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.viewing
	width, height := m.cellViewSize()
	v.wrap(width)
	switch msg.String() {
	case "esc", "q", "v":
		m.screen, m.viewing = screenMain, nil
	case "up", "k":
		v.top--
	case "down", "j":
		v.top++
	case "pgup":
		v.top -= height
	case "pgdown", " ":
		v.top += height
	case "g":
		v.top = 0
	case "G":
		v.top = len(v.lines)
	case "y":
		m.screen, m.viewing = screenMain, nil
		return m, m.copyValue(v.column, v.value)
	}
	v.top = max(min(v.top, len(v.lines)-height), 0)
	return m, nil
}

// copyValue writes one value to the clipboard, exactly as the database gave it.
func (m *model) copyValue(column, value string) tea.Cmd {
	write := m.clipboard
	done := "Copied the value of " + sqltext.Printable(column)
	return m.spawn(func() tea.Msg { return copiedMsg{done, write(value)} })
}

func (m *model) viewCellView() string {
	v := m.viewing
	width, height := m.cellViewSize()
	v.wrap(width)
	v.top = max(min(v.top, len(v.lines)-height), 0)

	about := []string{fmt.Sprintf("row %d", v.row)}
	if v.typ != "" {
		about = append(about, v.typ)
	}
	n := utf8.RuneCountInString(v.value)
	if n == 1 {
		about = append(about, "1 character")
	} else {
		about = append(about, fmt.Sprintf("%d characters", n))
	}
	if v.pretty {
		about = append(about, "JSON, indented")
	}
	title := bold.Render(clip(sqltext.Printable(v.column), width/2)) + muted.Render(clip("  ·  "+strings.Join(about, "  ·  "), width-width/2))

	shown := v.lines[v.top:min(v.top+height, len(v.lines))]
	lines := []string{title, ""}
	for _, l := range shown {
		lines = append(lines, cellStyle(v.value).Render(l))
	}
	for len(lines) < height+2 {
		lines = append(lines, "")
	}
	position := ""
	if len(v.lines) > height {
		position = fmt.Sprintf("lines %d-%d of %d", v.top+1, v.top+len(shown), len(v.lines))
	}
	accent := lipgloss.NewStyle().Foreground(cCyan).Bold(true)
	keys := lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("y") + muted.Render(" copy      ")
	if position != "" {
		keys += accent.Render("↑ ↓") + muted.Render(" scroll      ")
	}
	keys += lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc") + muted.Render(" close")
	if position != "" {
		keys += muted.Render(strings.Repeat(" ", max(width-lipgloss.Width(keys)-len(position), 2)) + position)
	}
	lines = append(lines, "", keys)
	return modal(lipgloss.NewStyle().Width(width).Render(strings.Join(lines, "\n")), cCyan)
}
