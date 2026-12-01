package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

func (m *model) updateGrid(key string) (tea.Model, tea.Cmd) {
	g := m.gridData()
	t := m.table()
	switch key {
	case "up", "k":
		m.rowCursor--
	case "down", "j":
		m.rowCursor++
	case "left", "h":
		m.colCursor--
	case "right", "l":
		m.colCursor++
	case "pgup":
		m.rowCursor -= m.visibleRows()
	case "pgdown":
		m.rowCursor += m.visibleRows()
	case "g":
		m.rowCursor = 0
	case "G":
		m.rowCursor = len(g.Rows) - 1
	case "e", "enter":
		if m.tab == resultsTab {
			if m.running {
				m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
				return m, nil
			}
			if len(g.Rows) == 0 || m.refuseReadOnly() {
				return m, nil
			}
			return m, m.withSource((*model).editResultCell)
		}
		if !m.canEdit() {
			return m, nil
		}
		if len(t.Rows) == 0 {
			return m, nil
		}
		if t.Rows[m.rowCursor].Deleted {
			m.flash, m.failed = "Row is marked for deletion: press u to undo", true
			return m, nil
		}
		m.editing = true
		m.cell.SetValue(t.Rows[m.rowCursor].Cells[m.colCursor])
		m.cellStart = m.cell.Value()
		m.cell.CursorEnd()
		return m, m.cell.Focus()
	case "n", "d", "x":
		if m.tab == resultsTab && len(g.Headers) > 0 {
			m.flash = "Rows of a result can be edited, not added or deleted: do that on the Data tab"
			return m, nil
		}
	}
	switch key {
	case "n":
		if !m.canEdit() {
			return m, nil
		}
		t.Snapshot()
		cells := make([]string, len(t.Columns))
		for i := range cells {
			cells[i] = "NULL"
		}
		t.Rows = append(t.Rows, db.Row{Cells: cells})
		m.rowCursor = len(t.Rows) - 1
	case "d":
		if !m.canEdit() || len(t.Rows) == 0 {
			return m, nil
		}
		if t.Rows[m.rowCursor].Deleted {
			m.flash, m.failed = "Row is marked for deletion: press u to undo", true
			return m, nil
		}
		t.Snapshot()
		m.flash = "Duplicated row"
		if empty := t.DuplicateRow(m.rowCursor); len(empty) > 0 {
			for i, c := range empty {
				empty[i] = sqltext.Printable(c)
			}
			m.flash += " without " + strings.Join(empty, ", ")
		}
		m.rowCursor++
	case "x":
		if !m.canEdit() {
			return m, nil
		}
		if len(t.Rows) == 0 || t.Rows[m.rowCursor].Deleted {
			return m, nil
		}
		t.Snapshot()
		if t.Rows[m.rowCursor].IsNew() {
			t.Rows = append(t.Rows[:m.rowCursor], t.Rows[m.rowCursor+1:]...)
		} else {
			t.Rows[m.rowCursor].Deleted = true
		}
	case " ":
		if len(g.Rows) > 0 {
			m.setMarked(m.rowCursor, !m.isMarked(m.rowCursor))
			m.rowCursor++
		}
	case "a":
		m.toggleAllMarks(len(g.Rows))
	case "esc":
		m.clearMarks(len(g.Rows))
	case "y":
		m.startCopy()
	case "v":
		m.startCellView()
	case "o":
		return m, m.followKey()
	case "O":
		return m, m.jumpBack()
	}
	m.clamp()
	return m, nil
}

// canEdit reports whether the grid can change, and explains when it cannot.
func (m *model) canEdit() bool {
	// A write reloads the tables when it ends, which would discard the edit.
	if m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return false
	}
	if m.tab != 0 {
		m.flash = tabs[m.tab] + " is read-only"
		return false
	}
	if m.nothingOpen() {
		m.flash = "No " + m.listed() + " open: press enter on one in the sidebar"
		return false
	}
	if !m.table().Loaded {
		m.flash = m.table().Name + " is not loaded: press enter on it in the sidebar"
		return false
	}
	if m.refuseReadOnly() {
		return false
	}
	if m.table().PK < 0 {
		m.flash = m.table().Name + " is read-only: it has no single-column primary key"
		return false
	}
	return true
}

func (m *model) updateCell(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.editing = false
		m.cell.Blur()
		return m, nil
	case "enter":
		// The input flattens line breaks, so compare with what it showed: pressing
		// enter without typing must not rewrite the stored text.
		if v := m.cell.Value(); v != m.cellStart {
			if r := m.shownResult(); r != nil {
				if src := m.knownSource(); src != nil {
					r.setCell(src, m.rowCursor, m.colCursor, v)
				}
			} else {
				t := m.table()
				t.Snapshot()
				t.Rows[m.rowCursor].Cells[m.colCursor] = v
			}
		}
		m.editing = false
		m.cell.Blur()
		return m, nil
	}
	var cmd tea.Cmd
	m.cell, cmd = m.cell.Update(msg)
	return m, cmd
}

// tabCount counts the tabs: the fixed ones, then one per result of the last run.
func (m *model) tabCount() int { return resultsTab + max(len(m.results), 1) }

// tabPos is the selected tab's place among all tabs, results included.
func (m *model) tabPos() int {
	if m.tab == resultsTab {
		return resultsTab + m.resultIdx
	}
	return m.tab
}

// goToTab selects the tab at place p among all tabs, results included.
func (m *model) goToTab(p int) {
	if p < resultsTab {
		m.setTab(p)
		return
	}
	m.selectResult(p - resultsTab)
	m.setTab(resultsTab)
}

func (m *model) setTab(t int) {
	m.tab = t
	m.rowCursor, m.colCursor = 0, 0
}

func (m *model) gridData() db.Grid {
	t := m.table()
	if m.tab == resultsTab {
		return m.resultGrid
	}
	if m.tab > 0 {
		return t.Meta[m.tab-1]
	}
	g := db.Grid{Headers: t.Columns, Capped: t.Capped}
	for _, r := range t.Rows {
		g.Rows = append(g.Rows, r.Cells)
	}
	return g
}

func (m *model) clamp() {
	g := m.gridData()
	m.rowCursor = min(m.rowCursor, len(g.Rows)-1)
	m.rowCursor = max(m.rowCursor, 0)
	m.colCursor = min(m.colCursor, len(g.Headers)-1)
	m.colCursor = max(m.colCursor, 0)
}

func (m *model) gridHeight() int { return m.h - 2 - m.queryHeight() }

// visibleRows is the pane height minus borders, tabs, header, rule and footer.
func (m *model) visibleRows() int {
	return max(m.gridHeight()-6, 1)
}

// viewTabs draws the tabs, one per result of the last run after the fixed ones, scrolled
// so that the selected tab shows.
func (m *model) viewTabs(width int) string {
	labels := make([]string, 0, m.tabCount())
	for _, name := range tabs[:resultsTab] {
		labels = append(labels, " "+name+" ")
	}
	several := len(m.results) > 1
	if several {
		for i, r := range m.results {
			labels = append(labels, fmt.Sprintf(" #%d %s ", i+1, r.short))
		}
	} else {
		labels = append(labels, " "+tabs[resultsTab]+" ")
	}
	failed := func(p int) bool { return several && p >= resultsTab && m.results[p-resultsTab].failed }

	head := bold.Render(m.table().Name) + "  "
	const moreWidth = 2 // room for the marks that say more tabs are off screen
	room := func(from, to int) int {
		used := 0
		for _, l := range labels[from:to] {
			used += lipgloss.Width(l)
		}
		return used
	}
	pos := m.tabPos()
	if room(pos, pos+1)+2*moreWidth > width-lipgloss.Width(head) {
		head = "" // the table name gives way before the selected tab does
	}
	avail := width - lipgloss.Width(head)
	first := pos
	for first > 0 && room(first-1, pos+1) <= avail-2*moreWidth {
		first--
	}
	last := pos + 1
	for last < len(labels) && room(first, last+1) <= avail-2*moreWidth {
		last++
	}

	var out strings.Builder
	out.WriteString(head)
	if first > 0 {
		out.WriteString(muted.Render("‹ "))
	}
	for p := first; p < last; p++ {
		style := muted
		switch {
		case p == pos && failed(p):
			style = lipgloss.NewStyle().Foreground(cInk).Background(cPink).Bold(true)
		case p == pos:
			style = lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true)
		case failed(p):
			style = lipgloss.NewStyle().Foreground(cPink)
		}
		out.WriteString(style.Render(labels[p]))
	}
	if last < len(labels) {
		out.WriteString(muted.Render(" ›"))
	}
	return lipgloss.NewStyle().MaxWidth(width).Render(out.String())
}

const (
	markerWidth = 3 // a row's mark, then its pending state
	sepWidth    = 3 // " │ " between columns
	// narrowCell is the width a column is cut to when the columns do not all fit.
	narrowCell = 26
)

// columnWidths lays out the grid's columns in inner columns of screen. A column
// is as wide as its longest value when all of them fit. Otherwise each is cut to
// narrowCell, and the room that leaves is shared out among the cut columns, so
// that a value is cut only when the screen is too narrow for it.
func columnWidths(g db.Grid, inner int) []int {
	// No column is wider than the screen, so that the grid can scroll to each one.
	widest := max(inner-markerWidth-sepWidth, 1)
	full := make([]int, len(g.Headers))
	widths := make([]int, len(g.Headers))
	room := inner - markerWidth
	for c, h := range g.Headers {
		head := lipgloss.Width(cellText(h))
		full[c], widths[c] = head, head
		for _, r := range g.Rows {
			v := lipgloss.Width(cellText(r[c]))
			full[c] = max(full[c], v)
			widths[c] = max(widths[c], min(v, narrowCell))
		}
		full[c] = min(full[c], widest)
		widths[c] = min(widths[c], full[c])
		room -= widths[c] + sepWidth
	}
	// Share the room evenly among the columns still cut, one column at a time
	// so that it is never left over.
	for room > 0 {
		var cut []int
		for c := range widths {
			if widths[c] < full[c] {
				cut = append(cut, c)
			}
		}
		if len(cut) == 0 {
			break
		}
		share := max(room/len(cut), 1)
		for _, c := range cut {
			add := min(share, full[c]-widths[c], room)
			widths[c] += add
			room -= add
		}
	}
	return widths
}

func (m *model) viewGrid() string {
	width := m.w - sidebarWidth
	inner := width - 2
	g := m.gridData()
	t := m.table()
	isData := m.tab == 0
	active := m.focus == focusGrid

	widths := columnWidths(g, inner)

	// Scroll horizontally until the cursor column fits.
	firstCol := 0
	for firstCol < m.colCursor {
		used := markerWidth
		for c := firstCol; c <= m.colCursor; c++ {
			used += widths[c] + sepWidth
		}
		if used <= inner {
			break
		}
		firstCol++
	}

	sep := muted.Render(" │ ")
	var header, rule []string
	used := markerWidth
	lastCol := firstCol
	for c := firstCol; c < len(g.Headers); c++ {
		if c > firstCol && used+widths[c]+sepWidth > inner {
			break
		}
		used += widths[c] + sepWidth
		lastCol = c
		header = append(header, lipgloss.NewStyle().Foreground(cBlue).Bold(true).Render(fit(cellText(g.Headers[c]), widths[c])))
		rule = append(rule, muted.Render(strings.Repeat("─", widths[c])))
	}
	lines := []string{m.viewTabs(inner)}
	lines = append(lines,
		strings.Repeat(" ", markerWidth)+strings.Join(header, sep),
		strings.Repeat(" ", markerWidth)+strings.Join(rule, muted.Render("─┼─")),
	)
	above := len(lines)

	visible := m.visibleRows()
	start := max(m.rowCursor-visible+1, 0)
	for ri := start; ri < min(start+visible, len(g.Rows)); ri++ {
		lines = append(lines, m.viewRow(g, ri, firstCol, lastCol, widths, isData, active))
	}
	if m.tab == resultsTab && len(g.Headers) == 0 {
		color := cCyan
		if m.resultFailed {
			color = cPink
		}
		body := lipgloss.NewStyle().Foreground(color).Width(inner).Render(m.resultMsg)
		wrapped := strings.Split(body, "\n")
		lines = append(lines, wrapped[:min(len(wrapped), visible)]...)
	}
	for len(lines) < visible+above {
		lines = append(lines, "")
	}
	footer := fmt.Sprintf("rows %d-%d of %d", min(start+1, len(g.Rows)), min(start+visible, len(g.Rows)), len(g.Rows))
	switch {
	case m.tab != resultsTab && m.nothingOpen():
		footer = "no " + m.listed() + " open: press enter on one in the sidebar"
	case m.tab != resultsTab && !t.Loaded:
		footer = "not loaded: press enter on it in the sidebar"
		if t.LoadErr != "" {
			footer = sqltext.Printable(t.LoadErr)
		}
	case m.tab == resultsTab && len(g.Headers) == 0:
		footer = ""
	case m.tab == resultsTab:
		footer = m.resultMsg
		if src := m.knownSource(); src != nil && src.pk >= 0 && src.table.PK >= 0 {
			footer += "  ·  rows of " + src.table.Name
		}
	case isData && t.PK < 0:
		footer += "  ·  read-only: no single-column primary key"
	case isData:
		footer += "  ·  primary key " + sqltext.Printable(t.Columns[t.PK])
		if t.Capped {
			footer += fmt.Sprintf("  ·  first %d rows only", db.MaxRows)
		}
	}
	if m.showsSeveralResults() {
		sql := m.results[m.resultIdx].sql
		if footer != "" {
			sql = "  ·  " + sql
		}
		footer += sql
	}
	if n := m.markedCount(len(g.Rows)); n > 0 {
		footer = fmt.Sprintf("%d marked  ·  %s", n, footer)
	}
	footer = clip(footer, inner)
	lines = append(lines, muted.Render(footer))
	return pane(strings.Join(lines, "\n"), width, m.gridHeight(), active)
}

func (m *model) viewRow(g db.Grid, ri, firstCol, lastCol int, widths []int, isData, active bool) string {
	marker, markerStyle := "  ", lipgloss.NewStyle()
	var state lipgloss.Style
	hasState := false
	var r db.Row
	var orig []string // what the row held when read, to show what changed
	if isData {
		r = m.table().Rows[ri]
		orig = r.Orig
		switch {
		case r.IsNew():
			marker, hasState = "+ ", true
			state = lipgloss.NewStyle().Foreground(cGreen)
		case r.Deleted:
			marker, hasState = "- ", true
			state = lipgloss.NewStyle().Foreground(cPink).Strikethrough(true)
		case r.IsEdited():
			marker = "~ "
			state = lipgloss.NewStyle().Foreground(cAmber)
		}
		markerStyle = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
		if r.IsNew() {
			markerStyle = markerStyle.Foreground(cGreen)
		} else if r.Deleted {
			markerStyle = markerStyle.Foreground(cPink)
		}
	} else if res := m.shownResult(); res != nil && ri < len(res.orig) {
		orig = res.orig[ri]
		if !slices.Equal(orig, g.Rows[ri]) {
			marker, state = "~ ", lipgloss.NewStyle().Foreground(cAmber)
		}
		markerStyle = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
	}
	isCursorRow := active && ri == m.rowCursor
	marked := m.isMarked(ri)
	withBg := func(s lipgloss.Style) lipgloss.Style {
		switch {
		case isCursorRow:
			return s.Background(cRowBg)
		case marked:
			return s.Background(cMarkBg)
		}
		return s
	}
	mark := withBg(lipgloss.NewStyle()).Render(" ")
	if marked {
		mark = withBg(lipgloss.NewStyle().Foreground(cCyan).Bold(true)).Render("●")
	}

	parts := make([]string, 0, lastCol-firstCol+1)
	for c := firstCol; c <= lastCol; c++ {
		v := g.Rows[ri][c]
		style := cellStyle(v)
		switch {
		case hasState:
			style = state
		case orig != nil && !r.Deleted && orig[c] != v:
			style = state.Bold(true)
		}
		text := fit(cellText(v), widths[c])
		switch {
		case m.editing && ri == m.rowCursor && c == m.colCursor:
			m.cell.Width = max(widths[c]-1, 1)
			parts = append(parts, lipgloss.NewStyle().Width(widths[c]).MaxWidth(widths[c]).Render(m.cell.View()))
		case isCursorRow && c == m.colCursor:
			parts = append(parts, lipgloss.NewStyle().Foreground(cInk).Background(cCellBg).Bold(true).Render(text))
		default:
			parts = append(parts, withBg(style).Render(text))
		}
	}
	return mark + withBg(markerStyle).Render(marker) + strings.Join(parts, withBg(muted).Render(" │ "))
}
