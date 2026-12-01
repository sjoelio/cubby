package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// connect opens connection i and makes it the active one.
func (m *model) connect(i int) tea.Cmd {
	c := m.conns[i]
	d := sqltext.DialectFor(c.Kind)
	current, schema := "", ""
	if i == m.activeConn {
		current, schema = m.table().Name, m.schema
	} else if c.Opened != nil {
		schema = c.Opened.Database
	} else if c.DB != nil {
		schema = c.DB.SelectedSchema()
	}
	return m.begin("Connecting to "+c.Name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		base, opened := c.DB, false
		fail := func(err error) func(*model) tea.Cmd {
			if opened {
				base.Close()
			}
			return func(m *model) tea.Cmd {
				m.conns[i].Connected = false
				m.flash, m.failed = "Could not connect to "+c.Name+": "+oneLine(err), true
				return nil
			}
		}
		if base == nil {
			var err error
			if base, err = db.OpenConnection(c); err != nil {
				return fail(err)
			}
			opened = true
		}
		// Statements run on the database opened in the sidebar, which lists the others
		// too. If it cannot be reached, perhaps because it was dropped, it is closed, so
		// that the connection stays usable.
		sess := base
		var lost error
		if c.Opened != nil {
			if lost = c.Opened.PingContext(ctx); lost == nil {
				sess = c.Opened
			} else {
				schema, current = "", ""
			}
		}
		if sess == base {
			if err := base.PingContext(ctx); err != nil {
				return fail(err)
			}
		}
		cat, err := db.LoadCatalog(ctx, sess, d, schema, current)
		if err != nil {
			return fail(err)
		}
		return func(m *model) tea.Cmd {
			m.conns[i].DB, m.conns[i].Connected = base, true
			if lost != nil {
				c.Opened.Close()
				m.conns[i].Opened, m.jumps = nil, nil
			}
			if i != m.activeConn {
				m.activeConn = i
				m.clearResults()
				m.jumps = nil
			}
			m.db = sess
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.sideFolded = false
			m.selectConnRow(i)
			m.flash, m.failed = fmt.Sprintf("Connected to %s: %d table(s)", c.Name, len(cat.Tables)), false
			if cat.Browsing && cat.Schema == "" {
				m.flash = fmt.Sprintf("Connected to %s: %d %s(s)", c.Name, len(cat.Schemas), m.listed())
			}
			if t := m.table(); t.LoadErr != "" {
				m.flash, m.failed = "Could not read "+t.Name+": "+sqltext.Printable(t.LoadErr), true
			}
			if lost != nil {
				m.flash, m.failed = fmt.Sprintf("Connected to %s, but closed %s: %s", c.Name, sqltext.Printable(c.Opened.Database), oneLine(lost)), true
			}
			return nil
		}
	})
}

func (m *model) clearResults() {
	m.resultGrid, m.results, m.resultIdx = db.Grid{}, nil, 0
	m.resultMsg, m.resultFailed = "No query yet. Press / to type one, then ctrl+enter to run it.", false
}

// leaveConnection returns the model to no active connection, as the app starts.
func (m *model) leaveConnection() {
	m.activeConn, m.db, m.jumps, m.sideFolded = -1, nil, nil, false
	m.setCatalog(db.Catalog{})
	m.clearResults()
	m.setTab(0)
	m.search.SetValue("")
}

func (m *model) setCatalog(c db.Catalog) {
	m.browsing, m.databases, m.schemas, m.schema = c.Browsing, c.Databases, c.Schemas, c.Schema
	m.tables, m.tableIdx = c.Tables, c.Idx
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
	sess, d := m.db, m.dialect()
	return m.begin("Loading "+sqltext.Printable(schema), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		if err := sess.SelectSchema(ctx, d, schema); err != nil {
			return func(m *model) tea.Cmd {
				m.flash, m.failed = "Could not use "+sqltext.Printable(schema)+": "+oneLine(err), true
				return nil
			}
		}
		cat, err := db.LoadCatalog(ctx, sess, d, schema, "")
		return func(m *model) tea.Cmd {
			if err != nil {
				// The schema is in use now, so the old one's tables must not stay listed.
				m.schema, m.tables, m.tableIdx = "", nil, 0
				m.search.SetValue("")
				m.setTab(0)
				m.selectSchemaRow(slices.Index(m.schemas, schema))
				m.flash, m.failed = "Could not read "+sqltext.Printable(schema)+": "+oneLine(err), true
				return nil
			}
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.Schemas, cat.Schema))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", sqltext.Printable(schema), len(cat.Tables)), false
			if t := m.table(); t.LoadErr != "" {
				m.flash, m.failed = "Could not read "+t.Name+": "+sqltext.Printable(t.LoadErr), true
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
	return m.begin("Opening "+sqltext.Printable(name), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		sess, err := db.OpenDatabase(c, name)
		var cat db.Catalog
		if err == nil {
			if err = sess.PingContext(ctx); err == nil {
				cat, err = db.LoadCatalog(ctx, sess, d, name, "")
			}
			if err == nil && cat.Schema == "" {
				err = errors.New("the server no longer lists it")
			}
			if err != nil {
				sess.Close()
			}
		}
		return func(m *model) tea.Cmd {
			if err != nil {
				m.flash, m.failed = "Could not open "+sqltext.Printable(name)+": "+oneLine(err), true
				return nil
			}
			if old := m.conns[i].Opened; old != nil {
				old.Close()
			}
			m.conns[i].Opened, m.db = sess, sess
			// Jumps name tables of the database left behind.
			m.jumps = nil
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.Schemas, name))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", sqltext.Printable(name), len(cat.Tables)), false
			if t := m.table(); t.LoadErr != "" {
				m.flash, m.failed = "Could not read "+t.Name+": "+sqltext.Printable(t.LoadErr), true
			}
			return nil
		}
	})
}

// closeDatabase ends the session of the database opened in the sidebar, so that
// statements run where the connection itself is again.
func (m *model) closeDatabase() {
	c := &m.conns[m.activeConn]
	if c.Opened != nil {
		c.Opened.Close()
		c.Opened = nil
	}
	m.db, m.jumps = c.DB, nil
}

// reloadSchema rereads the table list and the selected table after a write.
func (m *model) reloadSchema() tea.Cmd {
	sess, d, current, schema := m.db, m.dialect(), m.table().Name, m.schema
	return m.begin("Reloading tables", 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		cat, err := db.LoadCatalog(ctx, sess, d, schema, current)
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
	t, sess := m.table(), m.db
	return m.begin("Loading "+t.Name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		fresh, err := db.LoadTable(ctx, sess, t)
		return func(m *model) tea.Cmd {
			if err != nil {
				t.LoadErr = oneLine(err)
				m.flash, m.failed = "Could not read "+t.Name+": "+t.LoadErr, true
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
		c.Close()
	}
}

var (
	noTables   = &db.Table{Name: "(no tables)", Columns: []string{"-"}, PK: -1, Loaded: true}
	noSchema   = &db.Table{Name: "(no schema open)", Columns: []string{"-"}, PK: -1, Loaded: true}
	noDatabase = &db.Table{Name: "(no database open)", Columns: []string{"-"}, PK: -1, Loaded: true}
)

func (m *model) table() *db.Table {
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
