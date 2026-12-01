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

// sideItem is one sidebar row: a connection when schema and table are both -1.
type sideItem struct {
	conn   int
	schema int // index into model.schemas for a schema row, else -1
	table  int // index into model.tables for a table row, else -1
}

func (it sideItem) isConn() bool { return it.schema < 0 && it.table < 0 }

// listed names what the sidebar lists under the connection while browsing.
func (m *model) listed() string {
	if m.databases {
		return "database"
	}
	return "schema"
}

// nothingOpen reports that the sidebar lists schemas or databases and none is open.
func (m *model) nothingOpen() bool { return m.browsing && m.schema == "" }

func (m *model) sideItems() []sideItem {
	var items []sideItem
	for c := range m.conns {
		items = append(items, sideItem{c, -1, -1})
		if c != m.activeConn || m.sideFolded {
			continue
		}
		if !m.browsing {
			items = append(items, m.tableItems(c)...)
			continue
		}
		for s, name := range m.schemas {
			items = append(items, sideItem{c, s, -1})
			if name == m.schema {
				items = append(items, m.tableItems(c)...)
			}
		}
	}
	return items
}

// tableItems returns a row for each table that matches the search.
func (m *model) tableItems(conn int) []sideItem {
	var items []sideItem
	needle := strings.ToLower(strings.TrimSpace(m.search.Value()))
	for t, table := range m.tables {
		if strings.Contains(strings.ToLower(m.sideName(table)), needle) {
			items = append(items, sideItem{conn, -1, t})
		}
	}
	return items
}

// sideName is a table's name in the sidebar. While browsing schemas, the schema row
// above it already says which schema it is in. A database row does not.
func (m *model) sideName(t *db.Table) string {
	if m.browsing && !m.databases {
		return sqltext.Printable(t.Base)
	}
	return t.Name
}

func (m *model) updateSidebar(key string) (tea.Model, tea.Cmd) {
	if m.databases && m.onSchemaRow() && (key == "n" || key == "e" || key == "x") {
		m.flash, m.failed = "These are databases: create, rename or drop one with SQL", true
		return m, nil
	}
	if key == "n" {
		if m.onSchemaRow() {
			return m, m.newSchema()
		}
		return m, m.openForm()
	}
	items := m.sideItems()
	if len(items) == 0 {
		return m, nil
	}
	switch key {
	case "up", "k":
		if m.sideCursor > 0 {
			m.sideCursor--
		}
	case "down", "j":
		if m.sideCursor < len(items)-1 {
			m.sideCursor++
		}
	case "left", "h":
		// Go up a level: from a table or a closed schema to the row it sits under, and
		// close an open schema or the list under the active connection.
		it := items[m.sideCursor]
		switch {
		case it.schema >= 0 && m.schemas[it.schema] == m.schema:
			return m.updateSidebar("enter")
		case !it.isConn():
			for i := m.sideCursor - 1; i >= 0; i-- {
				if items[i].isConn() || it.table >= 0 && items[i].schema >= 0 {
					m.sideCursor = i
					break
				}
			}
		case it.conn == m.activeConn:
			m.sideFolded = true
		}
	case "right", "l":
		if it := items[m.sideCursor]; it.isConn() && it.conn == m.activeConn {
			m.sideFolded = false
		}
	case "enter":
		it := items[m.sideCursor]
		if it.isConn() {
			if m.refuseSwitch("reconnecting") {
				return m, nil
			}
			return m, m.connect(it.conn)
		}
		if it.schema >= 0 {
			action := "changing " + m.listed()
			if m.refuseSwitch(action) {
				return m, nil
			}
			name := m.schemas[it.schema]
			// On Postgres, a rollback would undo the change of schema, and closing the
			// session of a database would roll it back.
			if (name != m.schema || m.databases) && m.db != nil && m.db.InTransaction() {
				m.flash, m.failed = "A transaction is open: run COMMIT or ROLLBACK before "+action, true
				return m, nil
			}
			if name != m.schema {
				if m.databases {
					return m, m.openDatabase(name)
				}
				return m, m.openSchema(name)
			}
			if m.databases {
				m.closeDatabase()
			}
			m.schema, m.tables, m.tableIdx = "", nil, 0
			m.search.SetValue("")
			m.selectSchemaRow(it.schema)
			m.clamp()
			return m, nil
		}
		if !m.tables[it.table].Loaded && m.running {
			m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
			return m, nil
		}
		m.tableIdx = it.table
		m.setTab(0)
		m.focus = focusGrid
		if !m.table().Loaded {
			return m, m.openTable()
		}
	case "e":
		it := items[m.sideCursor]
		if it.schema >= 0 {
			return m, m.renameSchema(m.schemas[it.schema])
		}
		if it.isConn() {
			return m, m.editConnection(it.conn)
		}
	case "d":
		it := items[m.sideCursor]
		if !it.isConn() {
			m.flash = "Only connections and rows can be duplicated"
			return m, nil
		}
		m.duplicateConnection(it.conn)
	case "x":
		it := items[m.sideCursor]
		if it.schema >= 0 {
			m.dropSchema(m.schemas[it.schema])
			return m, nil
		}
		if !it.isConn() {
			return m, nil
		}
		c := m.conns[it.conn]
		if it.conn == m.activeConn {
			m.flash, m.failed = "Only an inactive connection can be removed", true
			return m, nil
		}
		c.Close()
		m.conns = append(m.conns[:it.conn], m.conns[it.conn+1:]...)
		if it.conn < m.activeConn {
			m.activeConn--
		}
		m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
		note := m.persistConns()
		m.flash, m.failed = "Removed connection "+c.Name+note, note != ""
	case "esc":
		m.clearSearch()
	}
	return m, nil
}

// duplicateConnection adds a copy of connection i's settings, without its session, at
// the end of the list: running work refers to connections by index.
func (m *model) duplicateConnection(i int) {
	c := m.conns[i]
	base := c.Name + " copy"
	c.Name, c.DB, c.Opened, c.Connected = base, nil, nil, false
	for n := 2; slices.ContainsFunc(m.conns, func(o db.Connection) bool { return o.Name == c.Name }); n++ {
		c.Name = fmt.Sprintf("%s %d", base, n)
	}
	m.conns = append(m.conns, c)
	m.selectConnRow(len(m.conns) - 1)
	note := m.persistConns()
	m.flash, m.failed = "Added "+c.Name+": press enter to connect"+note, note != ""
}

func (m *model) startSearch() tea.Cmd {
	if len(m.tables) == 0 {
		m.flash = "No tables to search"
		if m.nothingOpen() {
			m.flash = "Open a " + m.listed() + " first: the search covers its tables"
		}
		return nil
	}
	m.focus = focusSearch
	m.sideFolded = false
	if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
		m.selectFirstTable()
	}
	return m.search.Focus()
}

func (m *model) updateSearch(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.flash, m.failed = "", false
	switch msg.String() {
	case "esc":
		m.clearSearch()
		m.focus = focusSidebar
		m.search.Blur()
		return m, nil
	case "up", "ctrl+p":
		m.moveToTable(-1)
		return m, nil
	case "down", "ctrl+n":
		m.moveToTable(1)
		return m, nil
	case "enter":
		if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
			m.flash = "No table matches"
			return m, nil
		}
		m.focus = focusSidebar
		m.search.Blur()
		return m.updateSidebar("enter")
	}
	before := m.search.Value()
	var cmd tea.Cmd
	m.search, cmd = m.search.Update(msg)
	if m.search.Value() != before {
		m.selectFirstTable()
		if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
			m.flash = "No table matches"
		}
	}
	return m, cmd
}

// selectFirstTable moves the cursor to the first table the search shows, if any.
func (m *model) selectFirstTable() {
	items := m.sideItems()
	i := slices.IndexFunc(items, func(it sideItem) bool { return it.table >= 0 })
	if i < 0 {
		i = min(m.sideCursor, len(items)-1)
	}
	m.sideCursor = max(i, 0)
}

// moveToTable moves the cursor to the next or previous table the search shows.
func (m *model) moveToTable(delta int) {
	items := m.sideItems()
	for i := m.sideCursor + delta; i >= 0 && i < len(items); i += delta {
		if items[i].table >= 0 {
			m.sideCursor = i
			return
		}
	}
}

// clearSearch shows every table again, with the cursor still on the same row.
func (m *model) clearSearch() {
	items := m.sideItems()
	var at sideItem
	if m.sideCursor < len(items) {
		at = items[m.sideCursor]
	}
	m.search.SetValue("")
	m.sideCursor = max(slices.Index(m.sideItems(), at), 0)
}

func (m *model) viewSidebar() string {
	active := m.focus == focusSidebar || m.focus == focusSearch
	inner := sidebarWidth - 2
	searchBar := m.search.View()
	if m.focus != focusSearch && m.search.Value() == "" {
		searchBar = muted.Render(searchPrompt + "press f")
	}
	lines := []string{bold.Render("Connections"), lipgloss.NewStyle().MaxWidth(inner).Render(searchBar)}
	// Scroll: a server can have more tables than fit. Borders and headers take 4 rows.
	visible := max(m.h-6, 1)
	first := max(m.sideCursor-visible+1, 0)
	for i, it := range m.sideItems() {
		if i < first || i >= first+visible {
			continue
		}
		var line string
		style := fg
		// Tables sit one level deeper when listed under a schema.
		indent := ""
		if m.browsing {
			indent = "  "
		}
		switch {
		case it.isConn():
			c := m.conns[it.conn]
			arrow := "▸ "
			if it.conn == m.activeConn && !m.sideFolded {
				arrow = "▾ "
			}
			dot := muted.Render("○")
			if c.Connected {
				dot = lipgloss.NewStyle().Foreground(cGreen).Render("●")
			}
			width, tag := inner-5, ""
			if c.ReadOnly {
				width, tag = width-len(readOnlyTag), lipgloss.NewStyle().Foreground(cAmber).Render(readOnlyTag)
			}
			line = muted.Render(arrow) + fg.Bold(true).Render(fit(c.Name, width)) + tag + " " + dot
		case it.schema >= 0:
			name := m.schemas[it.schema]
			arrow := "▸ "
			if name == m.schema {
				arrow = "▾ "
			}
			line = muted.Render("  "+arrow) + fg.Render(fit(sqltext.Printable(name), inner-4))
		default:
			t := m.tables[it.table]
			prefix := "    "
			if it.table == m.tableIdx {
				prefix = "  › "
				style = lipgloss.NewStyle().Foreground(cCyan).Bold(true)
			}
			name := m.sideName(t)
			if len(t.PendingSQL()) > 0 {
				name += " *"
			}
			line = style.Render(fit(indent+prefix+name, inner))
		}
		if active && i == m.sideCursor {
			text := ""
			switch {
			case it.isConn():
				text = m.conns[it.conn].Name
				if m.conns[it.conn].ReadOnly {
					text = fit(text, inner-len(readOnlyTag)) + readOnlyTag
				}
			case it.schema >= 0:
				text = "  " + sqltext.Printable(m.schemas[it.schema])
			default:
				text = indent + "    " + m.sideName(m.tables[it.table])
			}
			line = lipgloss.NewStyle().Foreground(cInk).Background(cViolet).Bold(true).Render(fit(text, inner))
		}
		lines = append(lines, line)
	}
	return pane(strings.Join(lines, "\n"), sidebarWidth, m.h-2, active)
}
