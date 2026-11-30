package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// cursorKey is the foreign key from the table that the cursor column is part of, if
// any: on the Data tab, or on a result whose table is read. A column in several keys
// takes the first.
func (m *model) cursorKey() (foreignKey, bool) {
	if m.tab == resultsTab {
		if src := m.knownSource(); src != nil {
			return src.key(m.colCursor)
		}
		return foreignKey{}, false
	}
	t := m.table()
	if m.tab != 0 || m.colCursor >= len(t.columns) {
		return foreignKey{}, false
	}
	return keyOf(t, m.colCursor)
}

// keyOf is the first foreign key from t that column c of t is part of.
func keyOf(t *dbTable, c int) (foreignKey, bool) {
	for _, k := range t.foreignKeys {
		if k.schema == t.schema && k.table == t.base && slices.Contains(k.columns, t.columns[c]) {
			return k, true
		}
	}
	return foreignKey{}, false
}

// key is the foreign key that result column c shows a column of.
func (src *resultSource) key(c int) (foreignKey, bool) {
	if c >= len(src.cols) || src.cols[c] < 0 {
		return foreignKey{}, false
	}
	return keyOf(src.table, src.cols[c])
}

// refTable is the listed table that a key references, or nil.
func (m *model) refTable(k foreignKey) int {
	return slices.IndexFunc(m.tables, func(t *dbTable) bool { return t.schema == k.refSchema && t.base == k.refTable })
}

// followKey jumps from the cell under the cursor to the row its foreign key references.
// The referenced table is read first if it is not yet, and the row is read on its own
// if it is not among the rows loaded.
func (m *model) followKey() tea.Cmd {
	if m.tab == resultsTab {
		return m.withSource(func(m *model, src *resultSource) tea.Cmd {
			k, ok := src.key(m.colCursor)
			if !ok {
				m.flash = "Not a foreign key: move to a column read as it is from a table, that references another table"
				return nil
			}
			cells := m.resultGrid.rows[m.rowCursor]
			return m.follow(k, func(col string) (string, bool) {
				i := slices.IndexFunc(src.cols, func(tc int) bool { return tc >= 0 && src.table.columns[tc] == col })
				if i < 0 {
					return "", false
				}
				return cells[i], true
			})
		})
	}
	k, ok := m.cursorKey()
	if !ok {
		m.flash = "Not a foreign key: move to a column that references another table"
		return nil
	}
	t := m.table()
	if len(t.rows) == 0 {
		return nil
	}
	cells := t.rows[m.rowCursor].cells
	return m.follow(k, func(col string) (string, bool) { return cells[slices.Index(t.columns, col)], true })
}

// follow jumps to the row that key k references, from the row whose column values
// value reads. A key column that value lacks stops it.
func (m *model) follow(k foreignKey, value func(col string) (string, bool)) tea.Cmd {
	values := make([]string, len(k.columns))
	for i, c := range k.columns {
		v, ok := value(c)
		if !ok {
			m.flash = "Add " + cleanCell(c) + " to the query's columns to follow this key"
			return nil
		}
		values[i] = v
		if values[i] == "NULL" {
			m.flash = cleanCell(c) + " is NULL: it references no row"
			return nil
		}
	}
	target := m.refTable(k)
	if target < 0 {
		name := cleanCell(k.refTable)
		if m.browsing && !m.databases {
			m.flash, m.failed = name+" is in schema "+cleanCell(k.refSchema)+": open that schema to see it", true
		} else {
			m.flash, m.failed = name+" is not listed", true
		}
		return nil
	}
	from := m.here()
	return m.loadThen(target, func(m *model) tea.Cmd { return m.landOnRow(target, k, values, from) })
}

// loadThen calls then once table i is read, reading it first if it is not yet.
func (m *model) loadThen(i int, then func(*model) tea.Cmd) tea.Cmd {
	t := m.tables[i]
	if t.loaded {
		return then(m)
	}
	if m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return nil
	}
	db := m.db
	return m.begin("Loading "+t.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		fresh, err := loadTable(ctx, db, t)
		return func(m *model) tea.Cmd {
			if err != nil {
				t.loadErr = oneLine(err)
				m.flash, m.failed = "Could not read "+t.name+": "+t.loadErr, true
				return nil
			}
			*t = *fresh
			if i >= len(m.tables) || m.tables[i] != t {
				return nil
			}
			return then(m)
		}
	})
}

// jumpPos is a place in the Data tab that O returns to. The table is named rather than
// held, because a reload replaces every table, and the row is found again by its
// primary key when it has one, because a reload can move it.
type jumpPos struct {
	schema, base string
	row, col     int
	pk           string // the row's saved primary key, if it has one
	hasPK        bool
	result       int // one more than the result tab it is on, or 0 for the Data tab
	run          int // the querySeq of that result
}

// here is where the cursor is.
func (m *model) here() jumpPos {
	if m.tab == resultsTab {
		return jumpPos{row: m.rowCursor, col: m.colCursor, result: m.resultIdx + 1, run: m.querySeq}
	}
	t := m.table()
	p := jumpPos{schema: t.schema, base: t.base, row: m.rowCursor, col: m.colCursor}
	if t.pk >= 0 && m.rowCursor < len(t.rows) && !t.rows[m.rowCursor].isNew() {
		p.pk, p.hasPK = t.rows[m.rowCursor].orig[t.pk], true
	}
	return p
}

// jumpBack returns to where the last followed key was, reading its table again if a
// reload left it unread.
func (m *model) jumpBack() tea.Cmd {
	if len(m.jumps) == 0 {
		m.flash = "Nothing to go back to: o follows a foreign key"
		return nil
	}
	p := m.jumps[len(m.jumps)-1]
	if p.result > 0 {
		m.jumps = m.jumps[:len(m.jumps)-1]
		if p.run != m.querySeq || p.result > len(m.results) {
			m.flash, m.failed = "Those results are gone: a later query replaced them", true
			return nil
		}
		m.goToTab(resultsTab + p.result - 1)
		m.focus = focusGrid
		m.rowCursor, m.colCursor = p.row, p.col
		m.clamp()
		return nil
	}
	i := slices.IndexFunc(m.tables, func(t *dbTable) bool { return t.schema == p.schema && t.base == p.base })
	if i < 0 {
		m.jumps = m.jumps[:len(m.jumps)-1]
		m.flash, m.failed = cleanCell(p.base)+" is no longer listed", true
		return nil
	}
	return m.loadThen(i, func(m *model) tea.Cmd {
		m.jumps = m.jumps[:len(m.jumps)-1]
		t, at := m.tables[i], p.row
		if p.hasPK {
			if j := slices.IndexFunc(t.rows, func(r row) bool { return !r.isNew() && r.orig[t.pk] == p.pk }); j >= 0 {
				at = j
			}
		}
		m.showRow(i, at, p.col)
		return nil
	})
}

// landOnRow shows the row of table i whose key columns hold values, and reads it when
// the table holds more rows than were loaded. O then returns to from.
func (m *model) landOnRow(i int, k foreignKey, values []string, from jumpPos) tea.Cmd {
	ref := m.tables[i]
	cols := make([]int, len(k.refColumns))
	for j, c := range k.refColumns {
		if cols[j] = slices.Index(ref.columns, c); cols[j] < 0 {
			m.flash, m.failed = ref.name+" has no column "+cleanCell(c), true
			return nil
		}
	}
	at := slices.IndexFunc(ref.rows, func(r row) bool {
		for j, c := range cols {
			if r.isNew() || r.orig[c] != values[j] {
				return false
			}
		}
		return true
	})
	if at >= 0 {
		m.jumpTo(i, at, cols[0], from)
		return nil
	}
	where := describeMatch(k.refColumns, values)
	if !ref.capped {
		m.jumpTo(i, 0, cols[0], from)
		m.flash, m.failed = "No row in "+ref.name+" has "+where, true
		return nil
	}
	if m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return nil
	}
	db := m.db
	return m.begin("Finding "+where+" in "+ref.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		found, err := readMatching(ctx, db, ref, cols, values)
		return func(m *model) tea.Cmd {
			// The table may have been reread meanwhile, but only a reload replaces m.tables.
			if i >= len(m.tables) || m.tables[i] != ref {
				return nil
			}
			switch {
			case err != nil:
				m.flash, m.failed = "Could not read "+ref.name+": "+oneLine(err), true
			case found == nil:
				m.jumpTo(i, 0, cols[0], from)
				m.flash, m.failed = "No row in "+ref.name+" has "+where, true
			default:
				// Past the loaded rows, so it goes last, where reloading drops it again.
				ref.rows = append(ref.rows, row{cells: found, orig: slices.Clone(found)})
				m.jumpTo(i, len(ref.rows)-1, cols[0], from)
				m.flash = fmt.Sprintf("Read the row with %s: it is past the first %d rows, so it is shown last", where, maxRows)
			}
			return nil
		}
	})
}

// readMatching reads the row of t whose columns cols hold values, or nil if there is none.
func readMatching(ctx context.Context, db *session, t *dbTable, cols []int, values []string) ([]string, error) {
	selectCols := make([]string, len(t.columns))
	for i, c := range t.columns {
		selectCols[i] = t.d.quote(c)
	}
	conds := make([]string, len(cols))
	args := make([]any, len(cols))
	for j, c := range cols {
		conds[j] = t.d.quote(t.columns[c]) + " = " + t.d.placeholder(j+1)
		args[j] = values[j]
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s LIMIT 1", strings.Join(selectCols, ", "), t.ident(), strings.Join(conds, " AND "))
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	_, data, _, err := readRows(rows, 0, nil)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	return data[0], nil
}

// describeMatch says which values a row must hold, as in "id = 5".
func describeMatch(columns, values []string) string {
	parts := make([]string, len(columns))
	for i, c := range columns {
		parts[i] = cleanCell(c) + " = " + cleanCell(sqlValue(values[i]))
	}
	return strings.Join(parts, ", ")
}

// jumpTo shows a row as showRow does, and remembers from for O.
func (m *model) jumpTo(i, rowIdx, col int, from jumpPos) {
	m.jumps = append(m.jumps, from)
	m.showRow(i, rowIdx, col)
}

// showRow opens table i on the Data tab with the cursor on a row and column, and puts the
// sidebar cursor on the table, showing every table if the search hides it.
func (m *model) showRow(i, rowIdx, col int) {
	m.tableIdx = i
	m.setTab(0)
	m.focus = focusGrid
	m.rowCursor, m.colCursor = rowIdx, col
	m.clamp()
	m.sideFolded = false
	find := func() int {
		return slices.IndexFunc(m.sideItems(), func(it sideItem) bool { return it.table == i })
	}
	at := find()
	if at < 0 {
		m.search.SetValue("")
		at = find()
	}
	m.sideCursor = max(at, 0)
}
