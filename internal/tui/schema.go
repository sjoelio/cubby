package tui

import (
	"context"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// schemaChange is a change to a schema, on its way through the name box and the
// confirmation.
type schemaChange struct {
	from, to                 string // from is empty for a new schema, to for a dropped one
	title, doing, done, fail string // what the UI says at each step
}

// onSchemaRow reports whether the sidebar's keys act on a schema.
func (m *model) onSchemaRow() bool {
	if m.focus != focusSidebar {
		return false
	}
	items := m.sideItems()
	return m.sideCursor < len(items) && items[m.sideCursor].schema >= 0
}

// refuseSchemaChange explains why no schema can change yet, if so.
func (m *model) refuseSchemaChange() bool {
	const action = "changing a schema"
	if m.refuseReadOnly() {
		return true
	}
	if m.refuseSwitch(action) {
		return true
	}
	// On MySQL the statement would commit the transaction, and on Postgres a rollback
	// would undo the statement.
	if m.db != nil && m.db.InTransaction() {
		m.flash, m.failed = "A transaction is open: run COMMIT or ROLLBACK before "+action, true
		return true
	}
	return false
}

func (m *model) newSchema() tea.Cmd {
	if m.refuseSchemaChange() {
		return nil
	}
	m.change = &schemaChange{}
	return m.askSchemaName("")
}

func (m *model) renameSchema(name string) tea.Cmd {
	if !m.dialect().CanRenameSchema() {
		m.flash, m.failed = "MySQL has no statement to rename a schema", true
		return nil
	}
	if m.refuseSchemaChange() {
		return nil
	}
	m.change = &schemaChange{from: name}
	return m.askSchemaName(name)
}

// dropSchema asks first. The title says what happens to the tables, which differs by
// server: MySQL drops them with the schema, and Postgres refuses unless it is empty.
func (m *model) dropSchema(name string) {
	if m.refuseSchemaChange() {
		return
	}
	shown := sqltext.Printable(name)
	title := "Drop schema " + shown + " and every table in it? This cannot be undone."
	if m.dialect() == sqltext.Postgres {
		title = "Drop schema " + shown + "? The server refuses if anything is still in it."
	}
	m.change = &schemaChange{
		from:  name,
		title: title,
		doing: "Dropping " + shown,
		done:  "Dropped schema " + shown,
		fail:  "Could not drop " + shown,
	}
	m.confirmSQL = m.dialect().DropSchemaSQL(name)
	m.screen = screenConfirm
}

func (m *model) askSchemaName(start string) tea.Cmd {
	m.schemaName = newInput("")
	m.schemaName.Width = 40
	m.schemaName.SetValue(start)
	m.schemaName.CursorEnd()
	m.formMsg = ""
	m.screen = screenSchemaName
	return m.schemaName.Focus()
}

func (m *model) updateSchemaName(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen, m.change = screenMain, nil
		return m, nil
	case "enter":
		name := strings.TrimSpace(m.schemaName.Value())
		c := m.change
		switch name {
		case "":
			m.formMsg = "Name is required"
			return m, nil
		case c.from:
			m.screen, m.change = screenMain, nil
			m.flash = "Name unchanged"
			return m, nil
		}
		c.to = name
		shown := sqltext.Printable(name)
		if c.from == "" {
			c.title = "Create this schema?"
			c.doing = "Creating " + shown
			c.done = "Created schema " + shown
			c.fail = "Could not create " + shown
			m.confirmSQL = m.dialect().CreateSchemaSQL(name)
		} else {
			old := sqltext.Printable(c.from)
			c.title = "Rename this schema?"
			c.doing = "Renaming " + old
			c.done = "Renamed schema " + old + " to " + shown
			c.fail = "Could not rename " + old
			m.confirmSQL = m.dialect().RenameSchemaSQL(c.from, name)
		}
		m.schemaName.Blur()
		m.screen = screenConfirm
		return m, nil
	}
	m.formMsg = ""
	var cmd tea.Cmd
	m.schemaName, cmd = m.schemaName.Update(msg)
	return m, cmd
}

// applySchemaChange runs a confirmed change and rereads what the sidebar lists.
func (m *model) applySchemaChange(c schemaChange, stmt string) tea.Cmd {
	sess, d, open, current := m.db, m.dialect(), m.schema, m.table().Name
	changedOpen := c.from != "" && c.from == open
	next := open
	if changedOpen {
		next = c.to
	}
	// Dropping a schema takes as long as dropping everything in it.
	return m.begin(c.doing, 5*time.Minute, func(ctx context.Context) func(*model) tea.Cmd {
		if _, err := sess.ExecContext(ctx, stmt); err != nil {
			text := c.fail + ": " + oneLine(err)
			if ctx.Err() != nil {
				text = "Stopped waiting: the server may still finish this statement"
			}
			return func(m *model) tea.Cmd {
				m.flash, m.failed = text, true
				return nil
			}
		}
		// The session still names the old schema, which no longer exists.
		var reselect error
		if c.from != "" && c.to != "" && sess.SelectedSchema() == c.from {
			reselect = sess.SelectSchema(ctx, d, c.to)
		}
		cat, err := db.LoadCatalog(ctx, sess, d, next, current)
		return func(m *model) tea.Cmd {
			m.flash, m.failed = c.done, false
			if err != nil {
				m.flash, m.failed = c.done+", but could not reload: "+oneLine(err), true
				// The old name no longer holds these tables.
				if changedOpen {
					m.schema, m.tables, m.tableIdx = "", nil, 0
				}
			} else {
				m.setCatalog(cat)
			}
			if reselect != nil {
				m.flash, m.failed = c.done+", but could not use it: "+oneLine(reselect), true
			}
			if changedOpen && m.schema == "" {
				m.search.SetValue("")
				m.setTab(0)
			}
			m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
			// The server may store another name, such as a shortened one.
			if i := slices.Index(m.schemas, c.to); i >= 0 {
				m.selectSchemaRow(i)
			}
			m.clamp()
			return nil
		}
	})
}

func (m *model) viewSchemaName() string {
	title := "New schema"
	if m.change.from != "" {
		title = "Rename schema " + sqltext.Printable(m.change.from)
	}
	lines := []string{bold.Render(clip(title, max(m.w-10, 20))), "", m.schemaName.View(), ""}
	if m.formMsg != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(cPink).Render("✗ "+m.formMsg), "")
	}
	lines = append(lines,
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" next      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cCyan)
}
