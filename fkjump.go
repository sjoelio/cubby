package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// cursorKey is the foreign key from the table that the Data tab's cursor column is part
// of, if any. A column in several keys takes the first.
func (m *model) cursorKey() (foreignKey, bool) {
	t := m.table()
	if m.tab != 0 || m.colCursor >= len(t.columns) {
		return foreignKey{}, false
	}
	col := t.columns[m.colCursor]
	for _, k := range t.foreignKeys {
		if k.schema == t.schema && k.table == t.base && slices.Contains(k.columns, col) {
			return k, true
		}
	}
	return foreignKey{}, false
}

// refTable is the listed table that a key references, or nil.
func (m *model) refTable(k foreignKey) int {
	return slices.IndexFunc(m.tables, func(t *dbTable) bool { return t.schema == k.refSchema && t.base == k.refTable })
}

// followKey jumps from the cell under the cursor to the row its foreign key references.
// The referenced table is read first if it is not yet, and the row is read on its own
// if it is not among the rows loaded.
func (m *model) followKey() tea.Cmd {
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
	values := make([]string, len(k.columns))
	for i, c := range k.columns {
		values[i] = cells[slices.Index(t.columns, c)]
		if values[i] == "NULL" {
			m.flash = cleanCell(c) + " is NULL: it references no row"
			return nil
		}
	}
	target := m.refTable(k)
	if target < 0 {
		name := cleanCell(k.refTable)
		if m.browsing {
			m.flash, m.failed = name+" is in schema "+cleanCell(k.refSchema)+": open that schema to see it", true
		} else {
			m.flash, m.failed = name+" is not listed", true
		}
		return nil
	}
	ref := m.tables[target]
	if !ref.loaded && m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return nil
	}
	if ref.loaded {
		return m.landOnRow(target, k, values)
	}
	db := m.db
	return m.begin("Loading "+ref.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		fresh, err := loadTable(ctx, db, ref)
		return func(m *model) tea.Cmd {
			if err != nil {
				ref.loadErr = oneLine(err)
				m.flash, m.failed = "Could not read "+ref.name+": "+ref.loadErr, true
				return nil
			}
			*ref = *fresh
			if target >= len(m.tables) || m.tables[target] != ref {
				return nil
			}
			return m.landOnRow(target, k, values)
		}
	})
}

// landOnRow shows the row of table i whose key columns hold values, and reads it when
// the table holds more rows than were loaded.
func (m *model) landOnRow(i int, k foreignKey, values []string) tea.Cmd {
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
		m.showRow(i, at, cols[0])
		return nil
	}
	where := describeMatch(k.refColumns, values)
	if !ref.capped {
		m.showRow(i, 0, cols[0])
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
				m.showRow(i, 0, cols[0])
				m.flash, m.failed = "No row in "+ref.name+" has "+where, true
			default:
				// Past the loaded rows, so it goes last, where reloading drops it again.
				ref.rows = append(ref.rows, row{cells: found, orig: slices.Clone(found)})
				m.showRow(i, len(ref.rows)-1, cols[0])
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

// showRow opens table i on the Data tab with the cursor on a row and column, and puts the
// sidebar cursor on the table, showing every table if the search hides it.
func (m *model) showRow(i, rowIdx, col int) {
	m.tableIdx = i
	m.setTab(0)
	m.focus = focusGrid
	m.rowCursor, m.colCursor = rowIdx, col
	m.clamp()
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
