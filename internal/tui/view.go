package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"cubby/internal/sqltext"
)

// Layout.
const (
	sidebarWidth = 28
	searchPrompt = "find "
	readOnlyTag  = " RO"
)

func (m *model) View() string {
	if m.w == 0 {
		return ""
	}
	if m.w < 70 || m.h < 18 {
		return "Terminal too small: needs at least 70x18"
	}
	switch m.screen {
	case screenSave:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewSave())
	case screenConn:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewForm())
	case screenConfirm:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewConfirm())
	case screenSchemaName:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewSchemaName())
	case screenCopy:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewCopy())
	case screenCell:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewCellView())
	}
	right := lipgloss.JoinVertical(lipgloss.Left, m.viewGrid(), m.viewQuery())
	body := lipgloss.JoinHorizontal(lipgloss.Top, m.viewSidebar(), right)
	return m.withCompletions(lipgloss.JoinVertical(lipgloss.Left, m.viewTitle(), body, m.viewStatus()))
}

func (m *model) viewTitle() string {
	logo := ""
	for i, ch := range "cubby" {
		color := []lipgloss.Color{cPink, cViolet, cBlue, cCyan, cGreen}[i]
		logo += lipgloss.NewStyle().Foreground(color).Bold(true).Render(string(ch))
	}
	if m.activeConn < 0 {
		return " " + logo + muted.Render("  ·  not connected")
	}
	c := m.conns[m.activeConn]
	title := " " + logo
	// First, so that a long name cannot push it off the screen.
	if m.db != nil && m.db.InTransaction() {
		title += muted.Render("  ·  ") + lipgloss.NewStyle().Foreground(cAmber).Bold(true).Render("transaction open")
	}
	title += muted.Render("  ·  ") + fg.Render(c.Name) + muted.Render("  ·  "+c.Kind)
	if c.Database != "" {
		title += muted.Render("  ·  " + c.Database)
	}
	if m.db != nil {
		if s := m.db.Database; s != "" {
			title += muted.Render("  ·  ") + fg.Render(sqltext.Printable(s))
		}
		if s := m.db.SelectedSchema(); s != "" {
			title += muted.Render("  ·  ") + fg.Render(sqltext.Printable(s))
		}
	}
	return lipgloss.NewStyle().MaxWidth(m.w).Render(title)
}

func (m *model) viewStatus() string {
	key := func(k, label string) string {
		return lipgloss.NewStyle().Foreground(cCyan).Bold(true).Render(k) + muted.Render(" "+label)
	}
	edits, inserts, deletes := m.table().Counts()
	if m.tab == resultsTab {
		edits, inserts, deletes = 0, 0, 0
		if r := m.shownResult(); r != nil {
			edits = r.editedRows()
		}
	}
	left := muted.Render(" no pending changes")
	if total := edits + inserts + deletes; total > 0 {
		left = " " + lipgloss.NewStyle().Foreground(cInk).Background(cAmber).Bold(true).
			Render(fmt.Sprintf(" %d pending ", total)) + " " +
			lipgloss.NewStyle().Foreground(cAmber).Render(fmt.Sprintf("~%d", edits)) + " " +
			lipgloss.NewStyle().Foreground(cGreen).Render(fmt.Sprintf("+%d", inserts)) + " " +
			lipgloss.NewStyle().Foreground(cPink).Render(fmt.Sprintf("-%d", deletes))
	}
	if m.flash != "" {
		color := cCyan
		if m.failed {
			color = cPink
		}
		left = " " + lipgloss.NewStyle().Foreground(color).Render(clip(m.flash, m.w-2))
	}
	if m.running {
		left = " " + lipgloss.NewStyle().Foreground(cAmber).Render("Running: press esc to cancel")
	}
	if m.busy != "" {
		left = " " + lipgloss.NewStyle().Foreground(cAmber).Render(clip(sqltext.Printable(m.busy)+": press esc to cancel", m.w-2))
	}
	var hints []string
	switch {
	case m.editing:
		hints = []string{key("enter", "apply"), key("esc", "cancel")}
	case m.focus == focusQuery:
		clear := key("^L", "clear")
		if m.query.Value() == "" && m.clearedQuery != "" {
			clear = key("^L", "restore")
		}
		hints = []string{key("⌘↵ ^R", "run"), clear, key("enter", "new line"), key("esc", "back")}
		if len(m.queryCompletions().items) > 0 {
			hints = []string{key("tab", "complete"), key("↑ ↓", "pick"), key("esc", "hide"), key("⌘↵ ^R", "run"), clear}
		}
	case m.focus == focusSearch:
		hints = []string{key("enter", "open"), key("↑ ↓", "pick"), key("esc", "clear")}
	case m.focus == focusSidebar:
		items := m.sideItems()
		switch {
		case m.onSchemaRow() && m.databases:
			hints = []string{key("enter", "open")}
		case m.onSchemaRow():
			hints = []string{key("enter", "open"), key("n", "new schema")}
			if m.dialect().CanRenameSchema() {
				hints = append(hints, key("e", "rename schema"))
			}
			hints = append(hints, key("x", "drop schema"))
		case m.sideCursor < len(items) && items[m.sideCursor].isConn():
			hints = []string{key("enter", "connect"), key("n", "new"), key("e", "edit"), key("d", "duplicate"), key("x", "remove")}
		case m.sideCursor < len(items):
			hints = []string{key("enter", "open"), key("n", "new connection")}
		default:
			hints = []string{key("n", "new connection")}
		}
		hints = append(hints, key("f", "find table"), key("/", "sql"), key("tab", "grid"), key("q", "quit"))
	default:
		hints = []string{key("e", "edit"), key("n", "new"), key("d", "duplicate"), key("x", "delete"), key("u", "undo"), key("^S", "save"),
			key("space", "mark"), key("a", "all"), key("y", "copy"), key("v", "view"), key("[ ]", "tabs"), key("/", "sql"), key("tab", "sidebar"), key("q", "quit")}
		if m.tab == resultsTab {
			hints = slices.Delete(hints, 1, 4)
		}
		if len(m.jumps) > 0 {
			hints = append([]string{key("O", "back")}, hints...)
		}
		if k, ok := m.cursorKey(); ok {
			hints = append([]string{key("o", "go to "+sqltext.Printable(k.RefTable))}, hints...)
		}
	}
	// Drop hints from the end when they do not fit next to the status text.
	right := strings.Join(hints, "  ")
	for len(hints) > 0 && lipgloss.Width(left)+lipgloss.Width(right)+2 > m.w {
		hints = hints[:len(hints)-1]
		right = strings.Join(hints, "  ")
	}
	gap := max(m.w-lipgloss.Width(left)-lipgloss.Width(right)-1, 1)
	return left + strings.Repeat(" ", gap) + right
}
