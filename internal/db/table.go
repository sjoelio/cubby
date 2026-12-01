package db

import (
	"fmt"
	"slices"
	"strings"

	"cubby/internal/sqltext"
)

// ForeignKey links columns of one table to those of another, in matching order.
type ForeignKey struct {
	Schema, Table       string
	Columns             []string
	RefSchema, RefTable string
	RefColumns          []string
}

// ForeignKeysFrom groups the rows of ForeignKeysSQL into keys.
func ForeignKeysFrom(data [][]string) []ForeignKey {
	var keys []ForeignKey
	var last [3]string
	for _, r := range data {
		if id := [3]string{r[1], r[2], r[0]}; len(keys) == 0 || id != last {
			keys = append(keys, ForeignKey{Schema: r[1], Table: r[2], RefSchema: r[4], RefTable: r[5]})
			last = id
		}
		k := &keys[len(keys)-1]
		k.Columns = append(k.Columns, r[3])
		k.RefColumns = append(k.RefColumns, r[6])
	}
	return keys
}

// KnownColumns returns the columns of a table, opened or not.
func (t *Table) KnownColumns() []string {
	if t.Loaded {
		return t.Columns
	}
	return t.ListedColumns
}

type Row struct {
	Cells   []string
	Orig    []string // nil for a row that is not saved yet
	Deleted bool
	Marked  bool // chosen for copying
}

func (r Row) IsNew() bool { return r.Orig == nil }

func (r Row) IsEdited() bool {
	if r.IsNew() || r.Deleted {
		return false
	}
	for i := range r.Cells {
		if r.Cells[i] != r.Orig[i] {
			return true
		}
	}
	return false
}

type Grid struct {
	Headers []string
	Rows    [][]string
	Capped  bool         // more rows exist than were loaded
	Types   []string     // each column's type on the Results tab, or nil when unknown
	Marks   map[int]bool // rows chosen for copying, except on the Data tab: see row.marked
}

type Table struct {
	Dialect   sqltext.Dialect
	Schema    string
	Base      string // the table's name in its schema
	Name      string // what the UI shows: base, or schema.base outside the default schema
	Qualified bool   // outside the session's default schema
	Loaded    bool   // columns, rows and meta have been read
	LoadErr   string
	Columns   []string
	PK        int // -1 unless the table has a single-column primary key
	Rows      []Row
	Capped    bool // more rows exist than were loaded
	Undo      [][]Row
	Meta      [3]Grid      // Structure, Indexes, Constraints
	NotCopied map[int]bool // columns a duplicated row leaves empty: see loadMeta
	Types     []string     // each column's type, as ColumnsSQL names it
	Generated map[int]bool // columns the server computes and refuses a value for

	ListedColumns []string // read for completion, before the table is opened
	ColumnsAsked  bool     // ListedColumns was requested, whether or not that worked

	ForeignKeys []ForeignKey // from or to this table, read for completion
	KeysAsked   bool         // foreignKeys was requested, whether or not that worked
}

// Ident is the table's quoted name for use in SQL.
func (t *Table) Ident() string {
	return t.Dialect.Quote(t.Schema) + "." + t.Dialect.Quote(t.Base)
}

// Snapshot records the current rows so the next change can be undone.
func (t *Table) Snapshot() {
	cp := make([]Row, len(t.Rows))
	for i, r := range t.Rows {
		cp[i] = r
		cp[i].Cells = append([]string(nil), r.Cells...)
	}
	t.Undo = append(t.Undo, cp)
}

// DuplicateRow puts an unsaved copy below row i and returns the columns it left empty.
// A NULL cell is left out of the insert, so the server fills in the primary key.
func (t *Table) DuplicateRow(i int) []string {
	cells := slices.Clone(t.Rows[i].Cells)
	var empty []string
	for c := range cells {
		if c == t.PK || t.NotCopied[c] {
			cells[c] = "NULL"
			empty = append(empty, t.Columns[c])
		}
	}
	t.Rows = slices.Insert(t.Rows, i+1, Row{Cells: cells})
	return empty
}

func (t *Table) UndoLast() bool {
	if len(t.Undo) == 0 {
		return false
	}
	t.Rows = t.Undo[len(t.Undo)-1]
	t.Undo = t.Undo[:len(t.Undo)-1]
	return true
}

func (t *Table) Counts() (edits, inserts, deletes int) {
	for _, r := range t.Rows {
		switch {
		case r.IsNew():
			inserts++
		case r.Deleted:
			deletes++
		case r.IsEdited():
			edits++
		}
	}
	return
}

func SQLValue(s string) string {
	if s == "NULL" || s == "true" || s == "false" || sqltext.IsNumber(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Change is one pending edit: parameterized SQL to execute and text to preview.
type Change struct {
	SQL     string
	Args    []any
	Preview string
}

func sqlArg(v string) any {
	if v == "NULL" {
		return nil
	}
	return v
}

func (t *Table) Pending() []Change {
	var out []Change
	table := t.Ident()
	for _, r := range t.Rows {
		switch {
		case r.IsNew():
			var cols, quoted, marks, vals []string
			var args []any
			for i, c := range r.Cells {
				if c != "NULL" {
					cols = append(cols, t.Columns[i])
					quoted = append(quoted, t.Dialect.Quote(t.Columns[i]))
					marks = append(marks, t.Dialect.Placeholder(len(args)+1))
					vals = append(vals, SQLValue(c))
					args = append(args, c)
				}
			}
			if len(cols) == 0 {
				out = append(out, Change{
					SQL:     t.Dialect.InsertDefaults(table),
					Preview: fmt.Sprintf("INSERT INTO %s DEFAULT VALUES;", t.Name),
				})
				continue
			}
			out = append(out, Change{
				SQL: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table,
					strings.Join(quoted, ", "), strings.Join(marks, ", ")),
				Args: args,
				Preview: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);",
					t.Name, strings.Join(cols, ", "), strings.Join(vals, ", ")),
			})
		case r.Deleted:
			pk := r.Orig[t.PK]
			out = append(out, Change{
				SQL:     fmt.Sprintf("DELETE FROM %s WHERE %s = %s", table, t.Dialect.Quote(t.Columns[t.PK]), t.Dialect.Placeholder(1)),
				Args:    []any{pk},
				Preview: fmt.Sprintf("DELETE FROM %s WHERE %s = %s;", t.Name, t.Columns[t.PK], SQLValue(pk)),
			})
		case r.IsEdited():
			var cols []int
			var values []string
			for i, c := range r.Cells {
				if c != r.Orig[i] {
					cols, values = append(cols, i), append(values, c)
				}
			}
			out = append(out, t.UpdateRow(cols, values, r.Orig[t.PK]))
		}
	}
	return out
}

// UpdateRow is the change that sets columns cols to values in the row whose primary
// key is pk.
func (t *Table) UpdateRow(cols []int, values []string, pk string) Change {
	var sets, previews []string
	var args []any
	for i, c := range cols {
		sets = append(sets, t.Dialect.Quote(t.Columns[c])+" = "+t.Dialect.Placeholder(len(args)+1))
		previews = append(previews, t.Columns[c]+" = "+SQLValue(values[i]))
		args = append(args, sqlArg(values[i]))
	}
	return Change{
		SQL: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s", t.Ident(),
			strings.Join(sets, ", "), t.Dialect.Quote(t.Columns[t.PK]), t.Dialect.Placeholder(len(args)+1)),
		Args: append(args, pk),
		Preview: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s;", t.Name,
			strings.Join(previews, ", "), t.Columns[t.PK], SQLValue(pk)),
	}
}

func (t *Table) PendingSQL() []string {
	var out []string
	for _, c := range t.Pending() {
		out = append(out, c.Preview)
	}
	return out
}
