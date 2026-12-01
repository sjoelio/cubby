package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"cubby/internal/complete"
	"cubby/internal/db"
	"cubby/internal/sqltext"
	"cubby/internal/store"
)

// queryState reads the completions at the SQL box's cursor, even while hidden.
func (m *model) queryState() complete.Set {
	lines := strings.Split(m.query.Value(), "\n")
	row := m.query.Line()
	if row >= len(lines) {
		return complete.Set{}
	}
	info := m.query.LineInfo()
	current := []rune(lines[row])
	col := min(info.StartColumn+info.ColumnOffset, len(current))
	before := strings.Join(append(lines[:row:row], string(current[:col])), "\n")
	after := strings.Join(append([]string{string(current[col:])}, lines[row+1:]...), "\n")
	return complete.CompletionsWith(before, after, m.tables, m.dialect(), m.joinHistory())
}

// queryCompletions returns what the SQL box offers at its cursor.
func (m *model) queryCompletions() complete.Set {
	if m.suggHidden {
		return complete.Set{}
	}
	return m.queryState()
}

// acceptCompletion replaces the word being typed with item. A keyword brings its
// space, so that what follows it is offered at once.
func (m *model) acceptCompletion(c complete.Set, item complete.Suggestion) tea.Cmd {
	for range []rune(c.Tail) {
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyDelete})
	}
	for range []rune(c.Prefix) {
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	if item.Link != nil {
		m.rememberJoin(*item.Link)
	}
	addSpace := c.SpaceAfter && (item.Kind == complete.KindKeyword || item.Kind == complete.KindType)
	text := item.Text
	if addSpace {
		text += " "
	}
	// Paste keeps the textarea from reading words like "end" or "left" as keys.
	var cmd tea.Cmd
	m.query, cmd = m.query.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true})
	m.suggIdx, m.suggHidden, m.suggSpace = 0, !addSpace, addSpace
	return cmd
}

// absorbAddedSpace keeps habits working after a keyword brought its own space: a
// typed space is not doubled, and punctuation closes up to the word. It reports
// whether nothing is left of msg.
func (m *model) absorbAddedSpace(msg tea.KeyMsg) (tea.KeyMsg, bool) {
	if !m.suggSpace {
		return msg, false
	}
	m.suggSpace = false
	if msg.Paste || (msg.Type != tea.KeyRunes && msg.Type != tea.KeySpace) || len(msg.Runes) == 0 {
		return msg, false
	}
	switch msg.Runes[0] {
	case ' ':
		msg.Runes = msg.Runes[1:]
		return msg, len(msg.Runes) == 0
	case ';', ',', ')':
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	return msg, false
}

// columnsMsg carries columns read for completion.
type columnsMsg struct {
	columns map[*db.Table][]string
}

// fetchColumns reads the columns of tables the statement names, once per table.
// Failing leaves those tables without column completion until the next reload: it
// must not interrupt typing.
func (m *model) fetchColumns() tea.Cmd {
	need := m.queryState().Need
	if len(need) == 0 || m.db == nil {
		return nil
	}
	type target struct {
		table               *db.Table
		query, schema, base string
	}
	targets := make([]target, len(need))
	for i, t := range need {
		t.ColumnsAsked = true
		targets[i] = target{t, t.Dialect.ColumnsSQL(), t.Schema, t.Base}
	}
	sess, parent := m.db, m.asideCtx
	return m.spawn(func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		found := map[*db.Table][]string{}
		for _, t := range targets {
			rows, err := sess.QueryAside(ctx, t.query, t.schema, t.base)
			if err != nil {
				continue
			}
			if _, data, _, err := db.ReadRows(rows, 0, nil); err == nil {
				names := make([]string, len(data))
				for i, r := range data {
					names[i] = r[0]
				}
				found[t.table] = names
			}
		}
		return columnsMsg{found}
	})
}

// applyColumns stores columns that were read. The list changes under the cursor, so
// the selection returns to its top.
func (m *model) applyColumns(msg columnsMsg) {
	for t, names := range msg.columns {
		t.ListedColumns = names
	}
	if len(msg.columns) > 0 {
		m.suggIdx = 0
	}
}

// foreignKeysMsg carries foreign keys read for completion.
type foreignKeysMsg struct {
	keys map[*db.Table][]db.ForeignKey
}

// fetchForCompletion reads what completion lacks about the tables the statement names.
func (m *model) fetchForCompletion() tea.Cmd {
	return tea.Batch(m.fetchColumns(), m.fetchForeignKeys())
}

// fetchForeignKeys reads the foreign keys of tables the statement names, once per
// table. Like fetchColumns, it stays silent on failure: joins are then offered
// without a condition, as plain tables.
func (m *model) fetchForeignKeys() tea.Cmd {
	need := m.queryState().NeedKeys
	if len(need) == 0 || m.db == nil {
		return nil
	}
	type target struct {
		table               *db.Table
		query, schema, base string
	}
	targets := make([]target, len(need))
	for i, t := range need {
		t.KeysAsked = true
		targets[i] = target{t, t.Dialect.ForeignKeysSQL(), t.Schema, t.Base}
	}
	sess, parent := m.db, m.asideCtx
	return m.spawn(func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		found := map[*db.Table][]db.ForeignKey{}
		for _, t := range targets {
			rows, err := sess.QueryAside(ctx, t.query, t.schema, t.base, t.schema, t.base)
			if err != nil {
				continue
			}
			if _, data, _, err := db.ReadRows(rows, 0, nil); err == nil {
				found[t.table] = db.ForeignKeysFrom(data)
			}
		}
		return foreignKeysMsg{found}
	})
}

// applyForeignKeys stores keys that were read. The list changes under the cursor, so
// the selection returns to its top.
func (m *model) applyForeignKeys(msg foreignKeysMsg) {
	for t, keys := range msg.keys {
		t.ForeignKeys = keys
	}
	if len(msg.keys) > 0 {
		m.suggIdx = 0
	}
}

// viewQueryHeader is the SQL label, with the selected completion's place in the list.
func (m *model) viewQueryHeader() string {
	label := muted.Render("SQL")
	items := m.queryCompletions().Items
	if len(items) == 0 {
		return label
	}
	return label + muted.Render(fmt.Sprintf("  %d/%d", m.suggIdx%len(items)+1, len(items)))
}

const (
	popupRows      = 6
	popupNameWidth = 72 // room for a join's condition
	popupKindWidth = 8  // "function"
)

// withCompletions draws the completion list over the rows above the SQL box, lined
// up with the word being typed. The textarea does not tell how far it has scrolled,
// so the list sits above the box rather than next to the cursor's row.
func (m *model) withCompletions(view string) string {
	if m.focus != focusQuery {
		return view
	}
	set := m.queryCompletions()
	if len(set.Items) == 0 {
		return view
	}
	const padding = 3 // around the name, and between it and the kind
	left := sidebarWidth + 1
	boxWidth := m.w - sidebarWidth - 2
	selected := m.suggIdx % len(set.Items)
	rows := min(popupRows, len(set.Items), m.gridHeight()-1)
	first := max(selected-rows+1, 0)
	shown := set.Items[first : first+rows]

	// A name comes from the server, so it must not reach the terminal as it is.
	nameWidth := 1
	for _, it := range shown {
		nameWidth = max(nameWidth, lipgloss.Width(sqltext.Printable(it.Text)))
	}
	nameWidth = min(nameWidth, popupNameWidth, boxWidth-popupKindWidth-padding)
	width := nameWidth + popupKindWidth + padding

	gutter := max(boxWidth-m.query.Width(), 0)
	x := left + gutter + m.query.LineInfo().CharOffset - lipgloss.Width(set.Prefix)
	x = max(min(x, m.w-1-width), left)

	lines := strings.Split(view, "\n")
	top := 1 + m.gridHeight() - rows // Below the title, ending on the row above the box.
	for i, it := range shown {
		name := fit(sqltext.Printable(it.Text), nameWidth)
		kind := fit(it.Kind, popupKindWidth)
		var row string
		if first+i == selected {
			row = lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true).Render(" " + name + " " + kind + " ")
		} else {
			row = fg.Background(cRowBg).Render(" "+name+" ") + muted.Background(cRowBg).Render(kind+" ")
		}
		y := top + i
		lines[y] = ansi.Truncate(lines[y], x, "") + row + ansi.TruncateLeft(lines[y], x+width, "")
	}
	return strings.Join(lines, "\n")
}

// joinHistory is the history of the open connection, if any.
func (m *model) joinHistory() complete.JoinHistory {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return nil
	}
	return m.joins[m.conns[m.activeConn].Name]
}

// rememberJoin puts an accepted join first in the open connection's history, and
// saves it. A failed save is shown, but the history stays until quit.
func (m *model) rememberJoin(l complete.JoinLink) {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return
	}
	if m.joins == nil {
		m.joins = map[string]complete.JoinHistory{}
	}
	name := m.conns[m.activeConn].Name
	if m.joins[name] == nil {
		m.joins[name] = complete.JoinHistory{}
	}
	m.joins[name].Add(l)
	if m.joinsPath == "" {
		return
	}
	if err := store.SaveJoins(m.joinsPath, m.joins); err != nil {
		m.flash, m.failed = "Recent joins not saved: "+oneLine(err), true
	}
}
