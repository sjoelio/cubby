package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Many schemas link tables by naming alone, with no foreign key declared: a column
// respondent_id holds an id of respondents. Completion offers those links too, after
// the declared ones, where the other table is listed and no key covers the column.

// guessedKeysQuery returns the query, and its arguments, for the columns of t's schema
// named after t, such as respondent_id for respondents.
func (t *dbTable) guessedKeysQuery() (string, []any) {
	names := singulars(t.base)
	args := []any{t.schema}
	marks := make([]string, len(names))
	for i, n := range names {
		args = append(args, n+"_id")
		marks[i] = "?"
		if t.d == dPostgres {
			marks[i] = fmt.Sprintf("$%d", i+2)
		}
	}
	schema := "?"
	if t.d == dPostgres {
		schema = "$1"
	}
	query := `SELECT TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = ` + schema + ` AND COLUMN_NAME IN (` + strings.Join(marks, ", ") + `)
		ORDER BY 1, 2`
	return query, args
}

// guessedKeysFrom turns the rows of guessedKeysQuery into links to the table base. The
// referenced column is id until the table's columns say otherwise.
func guessedKeysFrom(schema, base string, data [][]string) []foreignKey {
	var keys []foreignKey
	for _, r := range data {
		if strings.EqualFold(r[0], base) {
			continue
		}
		keys = append(keys, foreignKey{
			schema: schema, table: r[0], columns: []string{r[1]},
			refSchema: schema, refTable: base, refColumns: []string{"id"},
		})
	}
	return keys
}

// singulars returns what a table's name could be for one row, the name itself first.
func singulars(name string) []string {
	lower := strings.ToLower(name)
	out := []string{name}
	switch {
	case strings.HasSuffix(lower, "ies"):
		out = append(out, name[:len(name)-3]+"y", name[:len(name)-1])
	case strings.HasSuffix(lower, "es"):
		out = append(out, name[:len(name)-1], name[:len(name)-2])
	case strings.HasSuffix(lower, "s") && !strings.HasSuffix(lower, "ss"):
		out = append(out, name[:len(name)-1])
	}
	return out
}

// plurals returns what a table holding stem could be called, the plain plural first.
func plurals(stem string) []string {
	out := []string{stem + "s", stem + "es"}
	if lower := strings.ToLower(stem); strings.HasSuffix(lower, "y") {
		out = append(out, stem[:len(stem)-1]+"ies")
	}
	return append(out, stem)
}

// idColumn returns t's column named id. Before t's columns are read, it assumes one.
func (t *dbTable) idColumn() (string, bool) {
	columns := t.knownColumns()
	if len(columns) == 0 {
		return "id", true
	}
	for _, c := range columns {
		if strings.EqualFold(c, "id") {
			return c, true
		}
	}
	return "", false
}

// declares reports whether a key that t knows of already holds the column of k.
func (t *dbTable) declares(k foreignKey) bool {
	for _, d := range t.foreignKeys {
		if strings.EqualFold(d.schema, k.schema) && strings.EqualFold(d.table, k.table) &&
			slices.ContainsFunc(d.columns, func(c string) bool { return strings.EqualFold(c, k.columns[0]) }) {
			return true
		}
	}
	return false
}

// links returns the foreign keys from or to t, then the links that column names
// suggest: t's own columns such as user_id to users.id, and the columns elsewhere
// named after t.
func (t *dbTable) links(tables []*dbTable) []foreignKey {
	keys := slices.Clone(t.foreignKeys)
	covered := func(k foreignKey, other *dbTable) bool {
		return t.declares(k) || (other != nil && other.declares(k))
	}
	for _, c := range t.knownColumns() {
		if len(c) <= 3 || !strings.EqualFold(c[len(c)-3:], "_id") {
			continue
		}
		for _, name := range plurals(c[:len(c)-3]) {
			to := findTable(tables, t.schema, name)
			if to == nil || to == t {
				continue
			}
			if id, ok := to.idColumn(); ok {
				k := foreignKey{schema: t.schema, table: t.base, columns: []string{c}, refSchema: to.schema, refTable: to.base, refColumns: []string{id}}
				if !covered(k, to) {
					keys = append(keys, k)
				}
			}
			break
		}
	}
	if id, ok := t.idColumn(); ok {
		for _, k := range t.guessedKeys {
			other := findTable(tables, k.schema, k.table)
			if other == nil || covered(k, other) {
				continue
			}
			k.refColumns = []string{id}
			keys = append(keys, k)
		}
	}
	return keys
}

// joinLink is what is remembered of an accepted join: the table it starts from, and
// the table and columns it links to, both in lower case.
type joinLink struct {
	from, to string
}

func newJoinLink(from *dbTable, schema, base string, toColumns, fromColumns []string) joinLink {
	return joinLink{
		from: strings.ToLower(from.schema + "." + from.base),
		to:   strings.ToLower(fmt.Sprintf("%s.%s(%s)=(%s)", schema, base, strings.Join(toColumns, ","), strings.Join(fromColumns, ","))),
	}
}

// joinHistory holds, for each table, the joins last accepted from it, newest first.
type joinHistory map[string][]string

const joinsKept = 10 // per table

// add puts l first, once.
func (h joinHistory) add(l joinLink) {
	recent := slices.DeleteFunc(slices.Clone(h[l.from]), func(s string) bool { return s == l.to })
	recent = slices.Insert(recent, 0, l.to)
	h[l.from] = recent[:min(len(recent), joinsKept)]
}

// sorted puts the joins accepted before first, newest first, and keeps the order of
// the rest.
func (h joinHistory) sorted(cs []candidate) []candidate {
	if len(h) == 0 {
		return cs
	}
	age := func(c candidate) int {
		if c.link != nil {
			if i := slices.Index(h[c.link.from], c.link.to); i >= 0 {
				return i
			}
		}
		return joinsKept
	}
	slices.SortStableFunc(cs, func(a, b candidate) int { return age(a) - age(b) })
	return cs
}

// joinHistory is the history of the open connection, if any.
func (m *model) joinHistory() joinHistory {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return nil
	}
	return m.joins[m.conns[m.activeConn].name]
}

// rememberJoin puts an accepted join first in the open connection's history, and
// saves it. A failed save is shown, but the history stays until quit.
func (m *model) rememberJoin(l joinLink) {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return
	}
	if m.joins == nil {
		m.joins = map[string]joinHistory{}
	}
	name := m.conns[m.activeConn].name
	if m.joins[name] == nil {
		m.joins[name] = joinHistory{}
	}
	m.joins[name].add(l)
	if m.joinsPath == "" {
		return
	}
	if err := saveJoins(m.joinsPath, m.joins); err != nil {
		m.flash, m.failed = "Recent joins not saved: "+oneLine(err), true
	}
}

// loadJoins reads the join history. A missing file means none is kept yet.
func loadJoins(path string) (map[string]joinHistory, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]joinHistory{}, nil
	}
	if err != nil {
		return nil, err
	}
	joins := map[string]joinHistory{}
	if err := json.Unmarshal(data, &joins); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return joins, nil
}

func saveJoins(path string, joins map[string]joinHistory) error {
	data, err := json.MarshalIndent(joins, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// joinsPathBeside is the file for the join history, next to the connections file.
func joinsPathBeside(connsPath string) string {
	return filepath.Join(filepath.Dir(connsPath), "joins.json")
}
