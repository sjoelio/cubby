package tui

import (
	"context"
	"cubby/internal/sqltext"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// A Postgres protocol message holds at most 1 GiB, whatever the server's settings.
	postgresMaxMessage = 1 << 30
	// Used when a MySQL server does not say: no default for max_allowed_packet is lower.
	mysqlFallbackPacket = 1 << 20
	// Room for what a server counts besides the statement's text.
	statementMargin = 1 << 10
)

// maxStatementBytes is how long a statement this server accepts can be. Copied rows are
// literals, not bind parameters, so length is the only limit on how many fit.
func maxStatementBytes(ctx context.Context, db *session, d sqltext.Dialect) int {
	if d == sqltext.Postgres {
		return postgresMaxMessage - statementMargin
	}
	packet := mysqlFallbackPacket
	if rows, err := db.QueryAside(ctx, "SELECT @@max_allowed_packet"); err == nil {
		if _, data, _, err := readRows(rows, 0, nil); err == nil && len(data) == 1 {
			if n, err := strconv.Atoi(data[0][0]); err == nil {
				packet = n
			}
		}
	}
	return packet - statementMargin
}

// maxRows caps rows held in memory for one result or table.
const maxRows = 1000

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

// readRows collects at most limit rows, or all when limit is 0, and reports whether
// more exist. It calls stop, when not nil, before closing rows it did not read to the end.
func readRows(rows *sql.Rows, limit int, stop func()) (headers []string, out [][]string, truncated bool, err error) {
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

type queryResult struct {
	headers   []string
	rows      [][]string
	affected  int64
	wrote     bool
	truncated bool
	elapsed   time.Duration
	err       error
	sql       string   // the statement's one-line label
	text      string   // the statement as run
	types     []string // each column's type, or nil when unknown
	skipped   bool     // an earlier statement failed, so this one did not run
}

type queryDoneMsg struct {
	id      int
	results []queryResult
}

// executeScript runs statements in order on the session, each on its own: a statement
// outside a transaction commits by itself. It stops at the first failure, because
// running on could COMMIT what the failure left half done, which leaves any
// transaction open for the user to end.
func executeScript(ctx context.Context, db *session, d sqltext.Dialect, stmts []sqltext.Statement) []queryResult {
	out := make([]queryResult, len(stmts))
	stopped := false
	for i, s := range stmts {
		if stopped {
			out[i] = queryResult{sql: s.Label, text: s.Text, skipped: true}
			continue
		}
		out[i] = execute(ctx, db, d, s.Text, !d.IsReadOnly(s.Text))
		out[i].sql, out[i].text = s.Label, s.Text
		stopped = out[i].err != nil
	}
	return out
}

// execute runs a statement. wrote says it may have changed data, so the caller
// reloads tables afterwards.
func execute(ctx context.Context, db *session, d sqltext.Dialect, text string, wrote bool) queryResult {
	start := time.Now()
	r := queryResult{wrote: wrote}
	// Cancelling a statement can end the session, which only the next one would see.
	defer db.recheck()
	if d.KeepsState(text) {
		defer db.markStateful()
	}
	defer func() {
		if r.err == nil {
			db.noteTx(d, text)
		}
	}()
	if wrote && !d.ReturnsRows(text) {
		res, err := db.ExecContext(ctx, text)
		r.err = err
		if err == nil {
			r.affected, _ = res.RowsAffected()
		}
	} else {
		// A server keeps sending rows until the query ends, and closing them
		// would wait for all of it.
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		rows, err := db.QueryContext(ctx, text)
		if err == nil {
			r.types = d.ResultTypes(rows)
			r.headers, r.rows, r.truncated, err = readRows(rows, maxRows, stop)
		}
		r.err = err
		if r.truncated {
			r.err = nil
		}
	}
	r.elapsed = time.Since(start)
	return r
}

// applyChanges runs all changes in one transaction: all apply, or none do. Every
// change targets one row, so touching none means the row changed or went away.
func applyChanges(ctx context.Context, db *session, changes []change) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range changes {
		res, err := tx.ExecContext(ctx, c.sql, c.args...)
		if err != nil {
			return fmt.Errorf("%s: %w", c.preview, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("%s: no row matched, it may have been changed or deleted", c.preview)
		}
	}
	return tx.Commit()
}

// queryAll reads metadata, which has no cap: a server may hold thousands of tables.
func queryAll(ctx context.Context, db *session, text string, args ...any) ([][]string, error) {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	_, out, _, err := readRows(rows, 0, nil)
	return out, err
}

// loadTables lists tables without reading them: a server may hold thousands. It
// lists one schema when given its name, and otherwise what the session can see.
func loadTables(ctx context.Context, db *session, d sqltext.Dialect, schema string) ([]*dbTable, error) {
	var names [][]string
	var err error
	if schema != "" {
		names, err = queryAll(ctx, db, d.SchemaTablesSQL(), schema)
	} else {
		names, err = queryAll(ctx, db, d.ListTablesSQL())
	}
	if err != nil {
		return nil, err
	}
	var tables []*dbTable
	for _, n := range names {
		t := &dbTable{d: d, schema: n[0], base: n[1], name: n[1], pk: -1}
		if n[2] != "1" {
			t.qualified = true
			t.name = n[0] + "." + n[1]
		}
		t.name = cleanCell(t.name)
		tables = append(tables, t)
	}
	return tables, nil
}

// catalog is what the sidebar lists under the active connection.
type catalog struct {
	browsing  bool     // the session has no default schema, so schemas are listed
	databases bool     // what browsing lists are the server's databases, not schemas
	schemas   []string // only while browsing
	schema    string   // the schema whose tables are listed while browsing, if any
	tables    []*dbTable
	idx       int
}

// loadCatalog lists what the session can see and reads the table named current, or
// else the first. Without a default schema, or with one chosen in the sidebar, it
// lists the schemas and the tables of the one named schema, if that is the chosen one
// and exists. A statement that replaced the chosen schema ends the choice. Failing to
// read the table is recorded on it, so the rest stay usable. A session that lists
// databases lists those instead, as schemas: see loadDatabases.
func loadCatalog(ctx context.Context, db *session, d sqltext.Dialect, schema, current string) (catalog, error) {
	if db.databases {
		return loadDatabases(ctx, db, d, schema, current)
	}
	var c catalog
	def, err := queryAll(ctx, db, d.DefaultSchemaSQL())
	if err != nil {
		return c, err
	}
	selected := db.selectedSchema()
	if selected != def[0][0] {
		db.forgetSchema()
		selected = ""
	}
	c.browsing = def[0][0] == "" || selected != ""
	if c.browsing {
		names, err := queryAll(ctx, db, d.ListSchemasSQL())
		if err != nil {
			return c, err
		}
		for _, n := range names {
			c.schemas = append(c.schemas, n[0])
			if n[0] == schema && schema == selected {
				c.schema = schema
			}
		}
		if c.schema == "" {
			return c, nil
		}
	}
	if c.tables, err = loadTables(ctx, db, d, c.schema); err != nil {
		return c, err
	}
	return c, loadCurrent(ctx, db, &c, current)
}

// loadDatabases is loadCatalog for a session that lists databases. The schema it is
// given is a database, whose tables are listed only when the session is on it: then
// they are those of every schema, as on a connection that names the database.
func loadDatabases(ctx context.Context, db *session, d sqltext.Dialect, database, current string) (catalog, error) {
	c := catalog{browsing: true, databases: true}
	names, err := queryAll(ctx, db, sqltext.ListDatabasesSQL)
	if err != nil {
		return c, err
	}
	for _, n := range names {
		c.schemas = append(c.schemas, n[0])
		if n[0] == database && database == db.database {
			c.schema = database
		}
	}
	if c.schema == "" {
		return c, nil
	}
	if c.tables, err = loadTables(ctx, db, d, ""); err != nil {
		return c, err
	}
	return c, loadCurrent(ctx, db, &c, current)
}

// loadCurrent reads the listed table named current, or else the first. A failure is
// recorded on the table, so the rest stay usable.
func loadCurrent(ctx context.Context, db *session, c *catalog, current string) error {
	for i, t := range c.tables {
		if t.name == current {
			c.idx = i
		}
	}
	if len(c.tables) > 0 {
		fresh, err := loadTable(ctx, db, c.tables[c.idx])
		if err != nil {
			c.tables[c.idx].loadErr = err.Error()
		} else {
			c.tables[c.idx] = fresh
		}
	}
	return nil
}

// loadTable reads a listed table's metadata and rows into a new dbTable.
func loadTable(ctx context.Context, db *session, ref *dbTable) (*dbTable, error) {
	t := &dbTable{d: ref.d, schema: ref.schema, base: ref.base, name: ref.name, qualified: ref.qualified, pk: -1, loaded: true}
	if err := loadMeta(ctx, db, t); err != nil {
		return nil, err
	}
	if len(t.columns) == 0 {
		return t, nil
	}
	selectCols := make([]string, len(t.columns))
	for i, c := range t.columns {
		selectCols[i] = t.d.Quote(c)
	}
	orderBy := ""
	if t.pk >= 0 {
		orderBy = t.d.Quote(t.columns[t.pk])
	}
	// One row over the cap, so readRows can tell that more exist.
	query := t.d.SelectLimited(strings.Join(selectCols, ", "), t.ident(), orderBy, maxRows+1)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	_, data, capped, err := readRows(rows, maxRows, nil)
	if err != nil {
		return nil, err
	}
	t.capped = capped
	for _, cells := range data {
		t.rows = append(t.rows, row{cells: cells, orig: append([]string(nil), cells...)})
	}
	return t, nil
}

// loadMeta reads a table's columns, indexes and constraints.
func loadMeta(ctx context.Context, db *session, t *dbTable) error {
	info, err := queryAll(ctx, db, t.d.ColumnsSQL(), t.schema, t.base)
	if err != nil {
		return err
	}
	indexRows, err := queryAll(ctx, db, t.d.IndexesSQL(), t.schema, t.base)
	if err != nil {
		return err
	}
	constraintRows, err := queryAll(ctx, db, t.d.ConstraintsSQL(), t.schema, t.base)
	if err != nil {
		return err
	}
	var pkCols []string
	for _, ix := range indexRows {
		if ix[3] == sqltext.OriginPrimary {
			pkCols = strings.Split(ix[1], ", ")
		}
	}
	structure := grid{headers: []string{"column", "type", "nullable", "default", "primary key"}}
	for i, c := range info {
		t.columns = append(t.columns, c[0])
		isPK := false
		for _, p := range pkCols {
			isPK = isPK || p == c[0]
		}
		if isPK && len(pkCols) == 1 {
			t.pk = i
		}
		// The server fills these in, and may refuse a value. A binary cell shows as text
		// that would be stored as those characters, not as the original bytes.
		if c[4] == "1" || t.d.IsBinaryType(c[1]) {
			if t.notCopied == nil {
				t.notCopied = map[int]bool{}
			}
			t.notCopied[i] = true
		}
		t.types = append(t.types, c[1])
		if c[5] == "1" {
			if t.generated == nil {
				t.generated = map[int]bool{}
			}
			t.generated[i] = true
		}
		structure.rows = append(structure.rows, []string{c[0], c[1], fmt.Sprint(c[2] == "YES"), c[3], fmt.Sprint(isPK)})
	}
	// The keys let the grid follow a reference. Without them it cannot, but the table
	// still opens, and completion asks again.
	if keyRows, err := queryAll(ctx, db, t.d.ForeignKeysSQL(), t.schema, t.base, t.schema, t.base); err == nil {
		t.foreignKeys, t.keysAsked = foreignKeysFrom(keyRows), true
	}
	t.meta = [3]grid{
		structure,
		{headers: []string{"index", "columns", "unique", "origin"}, rows: indexRows},
		{headers: []string{"constraint", "type", "definition"}, rows: constraintRows},
	}
	return nil
}
