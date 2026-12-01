package tui

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// cannedConnector answers each query whose text it knows with fixed rows, and any
// other with no rows. It records what it was asked, for tests of what the catalog reads.
type cannedConnector struct {
	answers map[string][][]string
	asked   *[]string
}

func (c cannedConnector) Connect(context.Context) (driver.Conn, error) { return cannedConn{c}, nil }

func (c cannedConnector) Driver() driver.Driver { return nil }

type cannedConn struct{ c cannedConnector }

func (cn cannedConn) Prepare(string) (driver.Stmt, error) { return nil, fmt.Errorf("not supported") }

func (cn cannedConn) Close() error { return nil }

func (cn cannedConn) Begin() (driver.Tx, error) { return nil, fmt.Errorf("not supported") }

func (cn cannedConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*cn.c.asked = append(*cn.c.asked, query)
	rows := cn.c.answers[query]
	width := 1
	if len(rows) > 0 {
		width = len(rows[0])
	}
	return &cannedRows{width: width, rows: rows}, nil
}

type cannedRows struct {
	width int
	rows  [][]string
}

func (r *cannedRows) Columns() []string {
	cols := make([]string, r.width)
	for i := range cols {
		cols[i] = fmt.Sprint("c", i)
	}
	return cols
}

func (r *cannedRows) Close() error { return nil }

func (r *cannedRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	for i, v := range r.rows[0] {
		dest[i] = v
	}
	r.rows = r.rows[1:]
	return nil
}

// cannedSession returns a session on cannedConnector, and what it gets asked.
func cannedSession(t *testing.T, answers map[string][][]string) (*db.Session, *[]string) {
	t.Helper()
	asked := &[]string{}
	s := db.NewSession(sql.OpenDB(cannedConnector{answers: answers, asked: asked}))
	t.Cleanup(func() { s.Close() })
	return s, asked
}

func TestCatalogWithoutAPostgresDatabaseListsDatabases(t *testing.T) {
	answers := map[string][][]string{
		sqltext.ListDatabasesSQL: {{"platform"}, {"postgres"}, {"survey"}},
		sqltext.Postgres.ListTablesSQL(): {
			{"public", "answers", "1"},
			{"public", "questions", "1"},
			{"audit", "log", "0"},
		},
	}

	// Without a database open, only the databases are listed.
	base, asked := cannedSession(t, answers)
	base.Databases = true
	cat, err := db.LoadCatalog(context.Background(), base, sqltext.Postgres, "survey", "")
	if err != nil {
		t.Fatal(err)
	}
	if !cat.Browsing || !cat.Databases || cat.Schema != "" || len(cat.Tables) != 0 {
		t.Fatalf("catalog = %+v", cat)
	}
	if got := fmt.Sprint(cat.Schemas); got != "[platform postgres survey]" {
		t.Fatalf("databases = %s", got)
	}
	if got := fmt.Sprint(*asked); got != fmt.Sprint([]string{sqltext.ListDatabasesSQL}) {
		t.Fatalf("asked %v", *asked)
	}

	// On a database's session, its tables are listed under its row, other schemas
	// qualified, and the first is read.
	sess, _ := cannedSession(t, answers)
	sess.Databases, sess.Database = true, "survey"
	cat, err = db.LoadCatalog(context.Background(), sess, sqltext.Postgres, "survey", "")
	if err != nil {
		t.Fatal(err)
	}
	if cat.Schema != "survey" || !cat.Databases {
		t.Fatalf("catalog = %+v", cat)
	}
	var names []string
	for _, tb := range cat.Tables {
		names = append(names, tb.Name)
	}
	if got := fmt.Sprint(names); got != "[answers questions audit.log]" {
		t.Fatalf("tables = %s", got)
	}
	if !cat.Tables[0].Loaded {
		t.Fatal("the first table was not read")
	}

	// A database other than the session's lists no tables.
	cat, err = db.LoadCatalog(context.Background(), sess, sqltext.Postgres, "platform", "")
	if err != nil || cat.Schema != "" || len(cat.Tables) != 0 {
		t.Fatalf("catalog = %+v, %v", cat, err)
	}
}

// A Postgres connection that names its database lists that database's tables, as before.
func TestCatalogWithANamedPostgresDatabaseIsUnchanged(t *testing.T) {
	s, err := db.OpenConnection(db.Connection{Kind: "Postgres", Database: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s.Databases {
		t.Fatal("a named database browses databases")
	}
	sess, asked := cannedSession(t, map[string][][]string{
		sqltext.Postgres.DefaultSchemaSQL(): {{"public"}},
		sqltext.Postgres.ListTablesSQL():    {{"public", "orders", "1"}},
	})
	cat, err := db.LoadCatalog(context.Background(), sess, sqltext.Postgres, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cat.Browsing || cat.Databases || len(cat.Tables) != 1 || cat.Tables[0].Name != "orders" {
		t.Fatalf("catalog = %+v", cat)
	}
	if slices.Contains(*asked, sqltext.ListDatabasesSQL) {
		t.Fatalf("asked for databases: %v", *asked)
	}
}

// offlineDatabases returns a model on a Postgres connection without a database, with
// the database survey open. Opening another needs a server: see TestServers.
func offlineDatabases(t *testing.T) *model {
	t.Helper()
	m := offline(t, 120, 30)
	m.conns[0].Database = ""
	m.browsing, m.databases, m.schemas, m.schema = true, true, []string{"platform", "postgres", "survey"}, "survey"
	m.tables[0].Schema, m.tables[0].Name, m.tables[0].Qualified = "audit", "audit.invoices", true
	base, _ := cannedSession(t, nil)
	opened, _ := cannedSession(t, nil)
	base.Databases, opened.Databases, opened.Database = true, true, "survey"
	m.conns[0].DB, m.conns[0].Opened, m.db = base, opened, opened
	m.focus, m.sideCursor = focusSidebar, 0
	return m
}

func TestDatabaseRowsListTablesOfEverySchema(t *testing.T) {
	m := offlineDatabases(t)
	view := m.View()
	for _, want := range []string{"platform", "survey", "audit.invoices", "orders", "survey"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in view:\n%s", want, view)
		}
	}

	// Schema keys do not apply to a database.
	m.selectSchemaRow(2)
	for _, key := range []string{"n", "e", "x"} {
		press(m, key)
		if m.screen != screenMain || !m.failed || !strings.Contains(m.flash, "databases") {
			t.Fatalf("%s: screen=%d flash=%q", key, m.screen, m.flash)
		}
	}
	if strings.Contains(m.viewStatus(), "new schema") {
		t.Fatalf("status offers schema keys: %s", m.viewStatus())
	}

	// Closing the open database ends its session, so queries run on the connection's own.
	opened := m.conns[0].Opened
	press(m, "enter")
	if m.schema != "" || len(m.tables) != 0 || m.conns[0].Opened != nil || m.db != m.conns[0].DB {
		t.Fatalf("schema=%q tables=%d opened=%v", m.schema, len(m.tables), m.conns[0].Opened)
	}
	if err := opened.DB.Ping(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("the database's session stayed open: %v", err)
	}
	view = m.View()
	if strings.Contains(view, "invoices") || !strings.Contains(view, "no database open") {
		t.Fatalf("view:\n%s", view)
	}
	press(m, "f")
	if m.focus == focusSearch || !strings.Contains(m.flash, "Open a database first") {
		t.Fatalf("focus=%d flash=%q", m.focus, m.flash)
	}
}

func TestDatabaseStaysOpenInATransaction(t *testing.T) {
	m := offlineDatabases(t)
	m.db.NoteTx(sqltext.Postgres, "BEGIN")
	m.selectSchemaRow(2)
	press(m, "enter")
	if m.schema != "survey" || m.conns[0].Opened == nil || !strings.Contains(m.flash, "before changing database") {
		t.Fatalf("schema=%q flash=%q", m.schema, m.flash)
	}
	m.selectSchemaRow(0)
	press(m, "enter")
	if m.schema != "survey" || !strings.Contains(m.flash, "before changing database") {
		t.Fatalf("schema=%q flash=%q", m.schema, m.flash)
	}
}
