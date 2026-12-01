// Package db talks to the database servers: it opens connections and sessions, reads
// the catalog, tables and query results, and writes the changes made to a table.
package db

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"cubby/internal/sqltext"
)

const (
	// A Postgres protocol message holds at most 1 GiB, whatever the server's settings.
	postgresMaxMessage = 1 << 30
	// Used when a MySQL server does not say: no default for max_allowed_packet is lower.
	mysqlFallbackPacket = 1 << 20
	// Room for what a server counts besides the statement's text.
	statementMargin = 1 << 10
)

// MaxStatementBytes is how long a statement this server accepts can be. Copied rows are
// literals, not bind parameters, so length is the only limit on how many fit.
func MaxStatementBytes(ctx context.Context, db *Session, d sqltext.Dialect) int {
	if d == sqltext.Postgres {
		return postgresMaxMessage - statementMargin
	}
	packet := mysqlFallbackPacket
	if rows, err := db.QueryAside(ctx, "SELECT @@max_allowed_packet"); err == nil {
		if _, data, _, err := ReadRows(rows, 0, nil); err == nil && len(data) == 1 {
			if n, err := strconv.Atoi(data[0][0]); err == nil {
				packet = n
			}
		}
	}
	return packet - statementMargin
}

// MaxRows caps rows held in memory for one result or table.
const MaxRows = 1000

func formatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		if !utf8.Valid(x) {
			return "0x" + hex.EncodeToString(x)
		}
		return string(x)
	case string:
		return strings.ToValidUTF8(x, "\uFFFD")
	case float64:
		return formatFloat(x, 64)
	case float32:
		return formatFloat(float64(x), 32)
	case time.Time:
		out := x.Format("2006-01-02 15:04:05.999999")
		if _, offset := x.Zone(); offset != 0 {
			out += x.Format("-07:00")
		}
		return out
	}
	return fmt.Sprint(v)
}

// formatFloat writes ordinary values in full: fmt would show 1000000 as 1e+06.
func formatFloat(x float64, bits int) string {
	if a := math.Abs(x); a != 0 && (a < 1e-6 || a >= 1e21) {
		return strconv.FormatFloat(x, 'e', -1, bits)
	}
	return strconv.FormatFloat(x, 'f', -1, bits)
}

// ReadRows collects at most limit rows, or all when limit is 0, and reports whether
// more exist. It calls stop, when not nil, before closing rows it did not read to the end.
func ReadRows(rows *sql.Rows, limit int, stop func()) (headers []string, out [][]string, truncated bool, err error) {
	defer rows.Close()
	if headers, err = rows.Columns(); err != nil {
		return nil, nil, false, err
	}
	dest := make([]any, len(headers))
	ptrs := make([]any, len(headers))
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	for rows.Next() {
		if limit > 0 && len(out) == limit {
			if stop != nil {
				stop()
			}
			return headers, out, true, nil
		}
		if err = rows.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		cells := make([]string, len(dest))
		for i, v := range dest {
			cells[i] = formatValue(v)
		}
		out = append(out, cells)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, false, err
	}
	return headers, out, false, nil
}

type QueryResult struct {
	Headers   []string
	Rows      [][]string
	Affected  int64
	Wrote     bool
	Truncated bool
	Elapsed   time.Duration
	Err       error
	SQL       string   // the statement's one-line label
	Text      string   // the statement as run
	Types     []string // each column's type, or nil when unknown
	Skipped   bool     // an earlier statement failed, so this one did not run
}

// ExecuteScript runs statements in order on the session, each on its own: a statement
// outside a transaction commits by itself. It stops at the first failure, because
// running on could COMMIT what the failure left half done, which leaves any
// transaction open for the user to end.
func ExecuteScript(ctx context.Context, db *Session, d sqltext.Dialect, stmts []sqltext.Statement) []QueryResult {
	out := make([]QueryResult, len(stmts))
	stopped := false
	for i, s := range stmts {
		if stopped {
			out[i] = QueryResult{SQL: s.Label, Text: s.Text, Skipped: true}
			continue
		}
		out[i] = execute(ctx, db, d, s.Text, !d.IsReadOnly(s.Text))
		out[i].SQL, out[i].Text = s.Label, s.Text
		stopped = out[i].Err != nil
	}
	return out
}

// execute runs a statement. wrote says it may have changed data, so the caller
// reloads tables afterwards.
func execute(ctx context.Context, db *Session, d sqltext.Dialect, text string, wrote bool) QueryResult {
	start := time.Now()
	r := QueryResult{Wrote: wrote}
	// Cancelling a statement can end the session, which only the next one would see.
	defer db.Recheck()
	if d.KeepsState(text) {
		defer db.markStateful()
	}
	defer func() {
		if r.Err == nil {
			db.NoteTx(d, text)
		}
	}()
	if wrote && !d.ReturnsRows(text) {
		res, err := db.ExecContext(ctx, text)
		r.Err = err
		if err == nil {
			r.Affected, _ = res.RowsAffected()
		}
	} else {
		// A server keeps sending rows until the query ends, and closing them
		// would wait for all of it.
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		rows, err := db.QueryContext(ctx, text)
		if err == nil {
			r.Types = d.ResultTypes(rows)
			r.Headers, r.Rows, r.Truncated, err = ReadRows(rows, MaxRows, stop)
		}
		r.Err = err
		if r.Truncated {
			r.Err = nil
		}
	}
	r.Elapsed = time.Since(start)
	return r
}

// ApplyChanges runs all changes in one transaction: all apply, or none do. Every
// change targets one row, so touching none means the row changed or went away.
func ApplyChanges(ctx context.Context, db *Session, changes []Change) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range changes {
		res, err := tx.ExecContext(ctx, c.SQL, c.Args...)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Preview, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("%s: no row matched, it may have been changed or deleted", c.Preview)
		}
	}
	return tx.Commit()
}

// QueryAll reads metadata, which has no cap: a server may hold thousands of tables.
func QueryAll(ctx context.Context, db *Session, text string, args ...any) ([][]string, error) {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	_, out, _, err := ReadRows(rows, 0, nil)
	return out, err
}

// loadTables lists tables without reading them: a server may hold thousands. It
// lists one schema when given its name, and otherwise what the session can see.
func loadTables(ctx context.Context, db *Session, d sqltext.Dialect, schema string) ([]*Table, error) {
	var names [][]string
	var err error
	if schema != "" {
		names, err = QueryAll(ctx, db, d.SchemaTablesSQL(), schema)
	} else {
		names, err = QueryAll(ctx, db, d.ListTablesSQL())
	}
	if err != nil {
		return nil, err
	}
	var tables []*Table
	for _, n := range names {
		t := &Table{Dialect: d, Schema: n[0], Base: n[1], Name: n[1], PK: -1}
		if n[2] != "1" {
			t.Qualified = true
			t.Name = n[0] + "." + n[1]
		}
		t.Name = sqltext.Printable(t.Name)
		tables = append(tables, t)
	}
	return tables, nil
}

// Catalog is what the sidebar lists under the active connection.
type Catalog struct {
	Browsing  bool     // the session has no default schema, so schemas are listed
	Databases bool     // what browsing lists are the server's databases, not schemas
	Schemas   []string // only while browsing
	Schema    string   // the schema whose tables are listed while browsing, if any
	Tables    []*Table
	Idx       int
}

// LoadCatalog lists what the session can see and reads the table named current, or
// else the first. Without a default schema, or with one chosen in the sidebar, it
// lists the schemas and the tables of the one named schema, if that is the chosen one
// and exists. A statement that replaced the chosen schema ends the choice. Failing to
// read the table is recorded on it, so the rest stay usable. A session that lists
// databases lists those instead, as schemas: see loadDatabases.
func LoadCatalog(ctx context.Context, db *Session, d sqltext.Dialect, schema, current string) (Catalog, error) {
	if db.Databases {
		return loadDatabases(ctx, db, d, schema, current)
	}
	var c Catalog
	def, err := QueryAll(ctx, db, d.DefaultSchemaSQL())
	if err != nil {
		return c, err
	}
	selected := db.SelectedSchema()
	if selected != def[0][0] {
		db.forgetSchema()
		selected = ""
	}
	c.Browsing = def[0][0] == "" || selected != ""
	if c.Browsing {
		names, err := QueryAll(ctx, db, d.ListSchemasSQL())
		if err != nil {
			return c, err
		}
		for _, n := range names {
			c.Schemas = append(c.Schemas, n[0])
			if n[0] == schema && schema == selected {
				c.Schema = schema
			}
		}
		if c.Schema == "" {
			return c, nil
		}
	}
	if c.Tables, err = loadTables(ctx, db, d, c.Schema); err != nil {
		return c, err
	}
	return c, loadCurrent(ctx, db, &c, current)
}

// loadDatabases is LoadCatalog for a session that lists databases. The schema it is
// given is a database, whose tables are listed only when the session is on it: then
// they are those of every schema, as on a connection that names the database.
func loadDatabases(ctx context.Context, db *Session, d sqltext.Dialect, database, current string) (Catalog, error) {
	c := Catalog{Browsing: true, Databases: true}
	names, err := QueryAll(ctx, db, sqltext.ListDatabasesSQL)
	if err != nil {
		return c, err
	}
	for _, n := range names {
		c.Schemas = append(c.Schemas, n[0])
		if n[0] == database && database == db.Database {
			c.Schema = database
		}
	}
	if c.Schema == "" {
		return c, nil
	}
	if c.Tables, err = loadTables(ctx, db, d, ""); err != nil {
		return c, err
	}
	return c, loadCurrent(ctx, db, &c, current)
}

// loadCurrent reads the listed table named current, or else the first. A failure is
// recorded on the table, so the rest stay usable.
func loadCurrent(ctx context.Context, db *Session, c *Catalog, current string) error {
	for i, t := range c.Tables {
		if t.Name == current {
			c.Idx = i
		}
	}
	if len(c.Tables) > 0 {
		fresh, err := LoadTable(ctx, db, c.Tables[c.Idx])
		if err != nil {
			c.Tables[c.Idx].LoadErr = err.Error()
		} else {
			c.Tables[c.Idx] = fresh
		}
	}
	return nil
}

// LoadTable reads a listed table's metadata and rows into a new Table.
func LoadTable(ctx context.Context, db *Session, ref *Table) (*Table, error) {
	t := &Table{Dialect: ref.Dialect, Schema: ref.Schema, Base: ref.Base, Name: ref.Name, Qualified: ref.Qualified, PK: -1, Loaded: true}
	if err := loadMeta(ctx, db, t); err != nil {
		return nil, err
	}
	if len(t.Columns) == 0 {
		return t, nil
	}
	selectCols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		selectCols[i] = t.Dialect.Quote(c)
	}
	orderBy := ""
	if t.PK >= 0 {
		orderBy = t.Dialect.Quote(t.Columns[t.PK])
	}
	// One row over the cap, so ReadRows can tell that more exist.
	query := t.Dialect.SelectLimited(strings.Join(selectCols, ", "), t.Ident(), orderBy, MaxRows+1)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	_, data, capped, err := ReadRows(rows, MaxRows, nil)
	if err != nil {
		return nil, err
	}
	t.Capped = capped
	for _, cells := range data {
		t.Rows = append(t.Rows, Row{Cells: cells, Orig: append([]string(nil), cells...)})
	}
	return t, nil
}

// loadMeta reads a table's columns, indexes and constraints.
func loadMeta(ctx context.Context, db *Session, t *Table) error {
	info, err := QueryAll(ctx, db, t.Dialect.ColumnsSQL(), t.Schema, t.Base)
	if err != nil {
		return err
	}
	indexRows, err := QueryAll(ctx, db, t.Dialect.IndexesSQL(), t.Schema, t.Base)
	if err != nil {
		return err
	}
	constraintRows, err := QueryAll(ctx, db, t.Dialect.ConstraintsSQL(), t.Schema, t.Base)
	if err != nil {
		return err
	}
	var pkCols []string
	for _, ix := range indexRows {
		if ix[3] == sqltext.OriginPrimary {
			pkCols = strings.Split(ix[1], ", ")
		}
	}
	structure := Grid{Headers: []string{"column", "type", "nullable", "default", "primary key"}}
	for i, c := range info {
		t.Columns = append(t.Columns, c[0])
		isPK := false
		for _, p := range pkCols {
			isPK = isPK || p == c[0]
		}
		if isPK && len(pkCols) == 1 {
			t.PK = i
		}
		// The server fills these in, and may refuse a value. A binary cell shows as text
		// that would be stored as those characters, not as the original bytes.
		if c[4] == "1" || t.Dialect.IsBinaryType(c[1]) {
			if t.NotCopied == nil {
				t.NotCopied = map[int]bool{}
			}
			t.NotCopied[i] = true
		}
		t.Types = append(t.Types, c[1])
		if c[5] == "1" {
			if t.Generated == nil {
				t.Generated = map[int]bool{}
			}
			t.Generated[i] = true
		}
		structure.Rows = append(structure.Rows, []string{c[0], c[1], fmt.Sprint(c[2] == "YES"), c[3], fmt.Sprint(isPK)})
	}
	// The keys let the grid follow a reference. Without them it cannot, but the table
	// still opens, and completion asks again.
	if keyRows, err := QueryAll(ctx, db, t.Dialect.ForeignKeysSQL(), t.Schema, t.Base, t.Schema, t.Base); err == nil {
		t.ForeignKeys, t.KeysAsked = ForeignKeysFrom(keyRows), true
	}
	t.Meta = [3]Grid{
		structure,
		{Headers: []string{"index", "columns", "unique", "origin"}, Rows: indexRows},
		{Headers: []string{"constraint", "type", "definition"}, Rows: constraintRows},
	}
	return nil
}
