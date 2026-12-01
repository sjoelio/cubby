package tui

import (
	"context"
	"cubby/internal/sqltext"
	"errors"
	"fmt"
	"slices"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// connect opens connection i and makes it the active one.
func (m *model) connect(i int) tea.Cmd {
	c := m.conns[i]
	d := sqltext.DialectFor(c.kind)
	current, schema := "", ""
	if i == m.activeConn {
		current, schema = m.table().name, m.schema
	} else if c.opened != nil {
		schema = c.opened.database
	} else if c.db != nil {
		schema = c.db.selectedSchema()
	}
	return m.begin("Connecting to "+c.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		base, opened := c.db, false
		fail := func(err error) func(*model) tea.Cmd {
			if opened {
				base.Close()
			}
			return func(m *model) tea.Cmd {
				m.conns[i].connected = false
				m.flash, m.failed = "Could not connect to "+c.name+": "+oneLine(err), true
				return nil
			}
		}
		if base == nil {
			var err error
			if base, err = openConnection(c); err != nil {
				return fail(err)
			}
			opened = true
		}
		// Statements run on the database opened in the sidebar, which lists the others
		// too. If it cannot be reached, perhaps because it was dropped, it is closed, so
		// that the connection stays usable.
		db := base
		var lost error
		if c.opened != nil {
			if lost = c.opened.PingContext(ctx); lost == nil {
				db = c.opened
			} else {
				schema, current = "", ""
			}
		}
		if db == base {
			if err := base.PingContext(ctx); err != nil {
				return fail(err)
			}
		}
		cat, err := loadCatalog(ctx, db, d, schema, current)
		if err != nil {
			return fail(err)
		}
		return func(m *model) tea.Cmd {
			m.conns[i].db, m.conns[i].connected = base, true
			if lost != nil {
				c.opened.Close()
				m.conns[i].opened, m.jumps = nil, nil
			}
			if i != m.activeConn {
				m.activeConn = i
				m.clearResults()
				m.jumps = nil
			}
			m.db = db
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.sideFolded = false
			m.selectConnRow(i)
			m.flash, m.failed = fmt.Sprintf("Connected to %s: %d table(s)", c.name, len(cat.tables)), false
			if cat.browsing && cat.schema == "" {
				m.flash = fmt.Sprintf("Connected to %s: %d %s(s)", c.name, len(cat.schemas), m.listed())
			}
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			if lost != nil {
				m.flash, m.failed = fmt.Sprintf("Connected to %s, but closed %s: %s", c.name, cleanCell(c.opened.database), oneLine(lost)), true
			}
			return nil
		}
	})
}

func (m *model) clearResults() {
	m.resultGrid, m.results, m.resultIdx = grid{}, nil, 0
	m.resultMsg, m.resultFailed = "No query yet. Press / to type one, then ctrl+enter to run it.", false
}

// leaveConnection returns the model to no active connection, as the app starts.
func (m *model) leaveConnection() {
	m.activeConn, m.db, m.jumps, m.sideFolded = -1, nil, nil, false
	m.setCatalog(catalog{})
	m.clearResults()
	m.setTab(0)
	m.search.SetValue("")
}

func (m *model) setCatalog(c catalog) {
	m.browsing, m.databases, m.schemas, m.schema = c.browsing, c.databases, c.schemas, c.schema
	m.tables, m.tableIdx = c.tables, c.idx
}

func (m *model) selectConnRow(conn int) {
	for i, it := range m.sideItems() {
		if it.conn == conn && it.isConn() {
			m.sideCursor = i
		}
	}
}

func (m *model) selectSchemaRow(schema int) {
	for i, it := range m.sideItems() {
		if it.schema == schema {
			m.sideCursor = i
		}
	}
}

// openSchema makes a schema the default for queries and lists its tables under its
// row, closing any other schema.
func (m *model) openSchema(schema string) tea.Cmd {
	db, d := m.db, m.dialect()
	return m.begin("Loading "+cleanCell(schema), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		if err := db.selectSchema(ctx, d, schema); err != nil {
			return func(m *model) tea.Cmd {
				m.flash, m.failed = "Could not use "+cleanCell(schema)+": "+oneLine(err), true
				return nil
			}
		}
		cat, err := loadCatalog(ctx, db, d, schema, "")
		return func(m *model) tea.Cmd {
			if err != nil {
				// The schema is in use now, so the old one's tables must not stay listed.
				m.schema, m.tables, m.tableIdx = "", nil, 0
				m.search.SetValue("")
				m.setTab(0)
				m.selectSchemaRow(slices.Index(m.schemas, schema))
				m.flash, m.failed = "Could not read "+cleanCell(schema)+": "+oneLine(err), true
				return nil
			}
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.schemas, cat.schema))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", cleanCell(schema), len(cat.tables)), false
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			return nil
		}
	})
}

// openDatabase opens a session on a database listed in the sidebar, for queries too,
// and lists its tables under its row. It closes the database open before, with its
// tables. If the new one fails, the old one stays open.
func (m *model) openDatabase(name string) tea.Cmd {
	i, c, d := m.activeConn, m.conns[m.activeConn], m.dialect()
	return m.begin("Opening "+cleanCell(name), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		db, err := openDatabase(c, name)
		var cat catalog
		if err == nil {
			if err = db.PingContext(ctx); err == nil {
				cat, err = loadCatalog(ctx, db, d, name, "")
			}
			if err == nil && cat.schema == "" {
				err = errors.New("the server no longer lists it")
			}
			if err != nil {
				db.Close()
			}
		}
		return func(m *model) tea.Cmd {
			if err != nil {
				m.flash, m.failed = "Could not open "+cleanCell(name)+": "+oneLine(err), true
				return nil
			}
			if old := m.conns[i].opened; old != nil {
				old.Close()
			}
			m.conns[i].opened, m.db = db, db
			// Jumps name tables of the database left behind.
			m.jumps = nil
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.schemas, name))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", cleanCell(name), len(cat.tables)), false
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			return nil
		}
	})
}

// closeDatabase ends the session of the database opened in the sidebar, so that
// statements run where the connection itself is again.
func (m *model) closeDatabase() {
	c := &m.conns[m.activeConn]
	if c.opened != nil {
		c.opened.Close()
		c.opened = nil
	}
	m.db, m.jumps = c.db, nil
}

// reloadSchema rereads the table list and the selected table after a write.
func (m *model) reloadSchema() tea.Cmd {
	db, d, current, schema := m.db, m.dialect(), m.table().name, m.schema
	return m.begin("Reloading tables", 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		cat, err := loadCatalog(ctx, db, d, schema, current)
		return func(m *model) tea.Cmd {
			if err != nil {
				m.flash, m.failed = "Could not reload tables: "+oneLine(err), true
				return nil
			}
			m.setCatalog(cat)
			m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
			m.clamp()
			return nil
		}
	})
}

// openTable reads the selected table, leaving the other tables as they are.
func (m *model) openTable() tea.Cmd {
	t, db := m.table(), m.db
	return m.begin("Loading "+t.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		fresh, err := loadTable(ctx, db, t)
		return func(m *model) tea.Cmd {
			if err != nil {
				t.loadErr = oneLine(err)
				m.flash, m.failed = "Could not read "+t.name+": "+t.loadErr, true
				return nil
			}
			*t = *fresh
			m.clamp()
			return nil
		}
	})
}

// closeAll stops running work and closes every open connection.
func (m *model) closeAll() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.busyCancel != nil {
		m.busyCancel()
	}
	m.asideCancel()
	for _, c := range m.conns {
		c.close()
	}
}

var (
	noTables   = &dbTable{name: "(no tables)", columns: []string{"-"}, pk: -1, loaded: true}
	noSchema   = &dbTable{name: "(no schema open)", columns: []string{"-"}, pk: -1, loaded: true}
	noDatabase = &dbTable{name: "(no database open)", columns: []string{"-"}, pk: -1, loaded: true}
)

func (m *model) table() *dbTable {
	if m.nothingOpen() {
		if m.databases {
			return noDatabase
		}
		return noSchema
	}
	if m.tableIdx >= len(m.tables) {
		return noTables
	}
	return m.tables[m.tableIdx]
}

// refuseSwitch explains why the listed tables cannot be replaced yet, if so.
func (m *model) refuseSwitch(action string) bool {
	switch {
	case m.running:
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
	case m.hasPending():
		m.flash, m.failed = "Save or undo pending changes before "+action, true
	default:
		return false
	}
	return true
}
