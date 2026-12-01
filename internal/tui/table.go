package tui

import (
	"cubby/internal/sqltext"
	"fmt"
	"slices"
	"strings"
)

type row struct {
	cells   []string
	orig    []string // nil for a row that is not saved yet
	deleted bool
	marked  bool // chosen for copying
}

func (r row) isNew() bool { return r.orig == nil }

func (r row) isEdited() bool {
	if r.isNew() || r.deleted {
		return false
	}
	for i := range r.cells {
		if r.cells[i] != r.orig[i] {
			return true
		}
	}
	return false
}

type grid struct {
	headers []string
	rows    [][]string
	capped  bool         // more rows exist than were loaded
	types   []string     // each column's type on the Results tab, or nil when unknown
	marks   map[int]bool // rows chosen for copying, except on the Data tab: see row.marked
}

type dbTable struct {
	d         sqltext.Dialect
	schema    string
	base      string // the table's name in its schema
	name      string // what the UI shows: base, or schema.base outside the default schema
	qualified bool   // outside the session's default schema
	loaded    bool   // columns, rows and meta have been read
	loadErr   string
	columns   []string
	pk        int // -1 unless the table has a single-column primary key
	rows      []row
	capped    bool // more rows exist than were loaded
	undo      [][]row
	meta      [3]grid      // Structure, Indexes, Constraints
	notCopied map[int]bool // columns a duplicated row leaves empty: see loadMeta
	types     []string     // each column's type, as ColumnsSQL names it
	generated map[int]bool // columns the server computes and refuses a value for

	listedColumns []string // read for completion, before the table is opened
	columnsAsked  bool     // listedColumns was requested, whether or not that worked

	foreignKeys []foreignKey // from or to this table, read for completion
	keysAsked   bool         // foreignKeys was requested, whether or not that worked
}

// ident is the table's quoted name for use in SQL.
func (t *dbTable) ident() string {
	return t.d.Quote(t.schema) + "." + t.d.Quote(t.base)
}

// snapshot records the current rows so the next change can be undone.
func (t *dbTable) snapshot() {
	cp := make([]row, len(t.rows))
	for i, r := range t.rows {
		cp[i] = r
		cp[i].cells = append([]string(nil), r.cells...)
	}
	t.undo = append(t.undo, cp)
}

// duplicateRow puts an unsaved copy below row i and returns the columns it left empty.
// A NULL cell is left out of the insert, so the server fills in the primary key.
func (t *dbTable) duplicateRow(i int) []string {
	cells := slices.Clone(t.rows[i].cells)
	var empty []string
	for c := range cells {
		if c == t.pk || t.notCopied[c] {
			cells[c] = "NULL"
			empty = append(empty, cleanCell(t.columns[c]))
		}
	}
	t.rows = slices.Insert(t.rows, i+1, row{cells: cells})
	return empty
}

func (t *dbTable) undoLast() bool {
	if len(t.undo) == 0 {
		return false
	}
	t.rows = t.undo[len(t.undo)-1]
	t.undo = t.undo[:len(t.undo)-1]
	return true
}

func (t *dbTable) counts() (edits, inserts, deletes int) {
	for _, r := range t.rows {
		switch {
		case r.isNew():
			inserts++
		case r.deleted:
			deletes++
		case r.isEdited():
			edits++
		}
	}
	return
}

func sqlValue(s string) string {
	if s == "NULL" || s == "true" || s == "false" || sqltext.IsNumber(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// change is one pending edit: parameterized SQL to execute and text to preview.
type change struct {
	sql     string
	args    []any
	preview string
}

func sqlArg(v string) any {
	if v == "NULL" {
		return nil
	}
	return v
}

func (t *dbTable) pending() []change {
	var out []change
	table := t.ident()
	for _, r := range t.rows {
		switch {
		case r.isNew():
			var cols, quoted, marks, vals []string
			var args []any
			for i, c := range r.cells {
				if c != "NULL" {
					cols = append(cols, t.columns[i])
					quoted = append(quoted, t.d.Quote(t.columns[i]))
					marks = append(marks, t.d.Placeholder(len(args)+1))
					vals = append(vals, sqlValue(c))
					args = append(args, c)
				}
			}
			if len(cols) == 0 {
				out = append(out, change{
					sql:     t.d.InsertDefaults(table),
					preview: fmt.Sprintf("INSERT INTO %s DEFAULT VALUES;", t.name),
				})
				continue
			}
			out = append(out, change{
				sql: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table,
					strings.Join(quoted, ", "), strings.Join(marks, ", ")),
				args: args,
				preview: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);",
					t.name, strings.Join(cols, ", "), strings.Join(vals, ", ")),
			})
		case r.deleted:
			pk := r.orig[t.pk]
			out = append(out, change{
				sql:     fmt.Sprintf("DELETE FROM %s WHERE %s = %s", table, t.d.Quote(t.columns[t.pk]), t.d.Placeholder(1)),
				args:    []any{pk},
				preview: fmt.Sprintf("DELETE FROM %s WHERE %s = %s;", t.name, t.columns[t.pk], sqlValue(pk)),
			})
		case r.isEdited():
			var cols []int
			var values []string
			for i, c := range r.cells {
				if c != r.orig[i] {
					cols, values = append(cols, i), append(values, c)
				}
			}
			out = append(out, t.updateRow(cols, values, r.orig[t.pk]))
		}
	}
	return out
}

// updateRow is the change that sets columns cols to values in the row whose primary
// key is pk.
func (t *dbTable) updateRow(cols []int, values []string, pk string) change {
	var sets, previews []string
	var args []any
	for i, c := range cols {
		sets = append(sets, t.d.Quote(t.columns[c])+" = "+t.d.Placeholder(len(args)+1))
		previews = append(previews, t.columns[c]+" = "+sqlValue(values[i]))
		args = append(args, sqlArg(values[i]))
	}
	return change{
		sql: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s", t.ident(),
			strings.Join(sets, ", "), t.d.Quote(t.columns[t.pk]), t.d.Placeholder(len(args)+1)),
		args: append(args, pk),
		preview: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s;", t.name,
			strings.Join(previews, ", "), t.columns[t.pk], sqlValue(pk)),
	}
}

func (t *dbTable) pendingSQL() []string {
	var out []string
	for _, c := range t.pending() {
		out = append(out, c.preview)
	}
	return out
}
