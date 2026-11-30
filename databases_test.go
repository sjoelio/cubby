package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// cannedConnector answers each query whose text it knows with fixed rows, and any
// other with no rows. It records what it was asked, for tests of what the catalog reads.
type cannedConnector struct {
	answers map[string][][]string
	asked   *[]string
}

func (c cannedConnector) Connect(context.Context) (driver.Conn, error) { return cannedConn{c}, nil }
func (c cannedConnector) Driver() driver.Driver                        { return nil }

type cannedConn struct{ c cannedConnector }

func (cn cannedConn) Prepare(string) (driver.Stmt, error) { return nil, fmt.Errorf("not supported") }
func (cn cannedConn) Close() error                        { return nil }
func (cn cannedConn) Begin() (driver.Tx, error)           { return nil, fmt.Errorf("not supported") }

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
func cannedSession(t *testing.T, answers map[string][][]string) (*session, *[]string) {
	t.Helper()
	asked := &[]string{}
	s := newSession(sql.OpenDB(cannedConnector{answers: answers, asked: asked}))
	t.Cleanup(func() { s.Close() })
	return s, asked
}

func TestListDatabasesSQL(t *testing.T) {
	for _, want := range []string{"FROM pg_database", "datallowconn", "NOT datistemplate", "ORDER BY 1"} {
		if !strings.Contains(listDatabasesSQL, want) {
			t.Errorf("listDatabasesSQL lacks %q: %s", want, listDatabasesSQL)
		}
	}
}

func TestOnlyPostgresWithoutADatabaseBrowsesDatabases(t *testing.T) {
	cases := []struct {
		c    connection
		want bool
	}{
		{connection{kind: "Postgres"}, true},
		{connection{kind: "Postgres", database: "shop"}, false},
		{connection{kind: "MySQL"}, false},
		{connection{kind: "MySQL", database: "shop"}, false},
	}
	for _, tc := range cases {
		if got := browsesDatabases(tc.c); got != tc.want {
			t.Errorf("%s %q: got %v", tc.c.kind, tc.c.database, got)
		}
		s, err := openConnection(tc.c)
		if err != nil {
			t.Fatal(err)
		}
		if s.databases != tc.want || s.database != "" {
			t.Errorf("%s %q: session databases=%v database=%q", tc.c.kind, tc.c.database, s.databases, s.database)
		}
		s.Close()
	}
}

// A database's session keeps everything of the connection but the database.
func TestOpenDatabaseChangesOnlyTheDatabase(t *testing.T) {
	c := connection{kind: "Postgres", host: "db", port: "5433", user: "me", password: "pw", options: "sslmode=disable", ssh: "jump", readOnly: true}
	s, err := openDatabase(c, "my db?")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.databases || s.database != "my db?" {
		t.Fatalf("databases=%v database=%q", s.databases, s.database)
	}
	if s.tunnel == nil || s.tunnel.dest != "jump" {
		t.Fatalf("tunnel = %+v", s.tunnel)
	}
	if s.guard != dPostgres.readOnlySQL() {
		t.Fatalf("guard = %q", s.guard)
	}
	named := c
	named.database = "my db?"
	_, dsn, err := connectionDSN(named)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/my%20db%3F", "db:5433", "me:pw@", "sslmode=disable"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("dsn %q lacks %q", dsn, want)
		}
	}
	// Without a database, connect to postgres, not the one named after the user.
	if _, dsn, err = connectionDSN(c); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "db:5433/postgres?") {
		t.Errorf("dsn %q does not name postgres", dsn)
	}
}

func TestCatalogWithoutAPostgresDatabaseListsDatabases(t *testing.T) {
	answers := map[string][][]string{
		listDatabasesSQL: {{"platform"}, {"postgres"}, {"survey"}},
		dPostgres.listTablesSQL(): {
			{"public", "answers", "1"},
			{"public", "questions", "1"},
			{"audit", "log", "0"},
		},
	}

	// Without a database open, only the databases are listed.
	base, asked := cannedSession(t, answers)
	base.databases = true
	cat, err := loadCatalog(context.Background(), base, dPostgres, "survey", "")
	if err != nil {
		t.Fatal(err)
	}
	if !cat.browsing || !cat.databases || cat.schema != "" || len(cat.tables) != 0 {
		t.Fatalf("catalog = %+v", cat)
	}
	if got := fmt.Sprint(cat.schemas); got != "[platform postgres survey]" {
		t.Fatalf("databases = %s", got)
	}
	if got := fmt.Sprint(*asked); got != fmt.Sprint([]string{listDatabasesSQL}) {
		t.Fatalf("asked %v", *asked)
	}

	// On a database's session, its tables are listed under its row, other schemas
	// qualified, and the first is read.
	db, _ := cannedSession(t, answers)
	db.databases, db.database = true, "survey"
	cat, err = loadCatalog(context.Background(), db, dPostgres, "survey", "")
	if err != nil {
		t.Fatal(err)
	}
	if cat.schema != "survey" || !cat.databases {
		t.Fatalf("catalog = %+v", cat)
	}
	var names []string
	for _, tb := range cat.tables {
		names = append(names, tb.name)
	}
	if got := fmt.Sprint(names); got != "[answers questions audit.log]" {
		t.Fatalf("tables = %s", got)
	}
	if !cat.tables[0].loaded {
		t.Fatal("the first table was not read")
	}

	// A database other than the session's lists no tables.
	cat, err = loadCatalog(context.Background(), db, dPostgres, "platform", "")
	if err != nil || cat.schema != "" || len(cat.tables) != 0 {
		t.Fatalf("catalog = %+v, %v", cat, err)
	}
}

// A Postgres connection that names its database lists that database's tables, as before.
func TestCatalogWithANamedPostgresDatabaseIsUnchanged(t *testing.T) {
	s, err := openConnection(connection{kind: "Postgres", database: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s.databases {
		t.Fatal("a named database browses databases")
	}
	db, asked := cannedSession(t, map[string][][]string{
		dPostgres.defaultSchemaSQL(): {{"public"}},
		dPostgres.listTablesSQL():    {{"public", "orders", "1"}},
	})
	cat, err := loadCatalog(context.Background(), db, dPostgres, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if cat.browsing || cat.databases || len(cat.tables) != 1 || cat.tables[0].name != "orders" {
		t.Fatalf("catalog = %+v", cat)
	}
	if slices.Contains(*asked, listDatabasesSQL) {
		t.Fatalf("asked for databases: %v", *asked)
	}
}

// offlineDatabases returns a model on a Postgres connection without a database, with
// the database survey open. Opening another needs a server: see TestServers.
func offlineDatabases(t *testing.T) *model {
	t.Helper()
	m := offline(t, 120, 30)
	m.conns[0].database = ""
	m.browsing, m.databases, m.schemas, m.schema = true, true, []string{"platform", "postgres", "survey"}, "survey"
	m.tables[0].schema, m.tables[0].name, m.tables[0].qualified = "audit", "audit.invoices", true
	base, _ := cannedSession(t, nil)
	opened, _ := cannedSession(t, nil)
	base.databases, opened.databases, opened.database = true, true, "survey"
	m.conns[0].db, m.conns[0].opened, m.db = base, opened, opened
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
	opened := m.conns[0].opened
	press(m, "enter")
	if m.schema != "" || len(m.tables) != 0 || m.conns[0].opened != nil || m.db != m.conns[0].db {
		t.Fatalf("schema=%q tables=%d opened=%v", m.schema, len(m.tables), m.conns[0].opened)
	}
	if err := opened.db.Ping(); err == nil || !strings.Contains(err.Error(), "closed") {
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
	m.db.inTx = true
	m.selectSchemaRow(2)
	press(m, "enter")
	if m.schema != "survey" || m.conns[0].opened == nil || !strings.Contains(m.flash, "before changing database") {
		t.Fatalf("schema=%q flash=%q", m.schema, m.flash)
	}
	m.selectSchemaRow(0)
	press(m, "enter")
	if m.schema != "survey" || !strings.Contains(m.flash, "before changing database") {
		t.Fatalf("schema=%q flash=%q", m.schema, m.flash)
	}
}
