package tui

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"cubby/internal/complete"
	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// typing opens an empty SQL box and types text into it.
func typing(t *testing.T, text string) *model {
	t.Helper()
	m := offline(t, 120, 30)
	press(m, "/")
	m.query.SetValue("")
	press(m, text)
	return m
}

// offered returns the text of each completion in the SQL box.
func offered(m *model) []string {
	var items []string
	for _, it := range m.queryCompletions().Items {
		items = append(items, it.Text)
	}
	return items
}

func tablesNamed(names ...string) []*db.Table {
	var out []*db.Table
	for _, n := range names {
		out = append(out, &db.Table{Dialect: sqltext.Postgres, Name: n, Base: n})
	}
	return out
}

func TestTabCompletesKeywordAndTable(t *testing.T) {
	m := typing(t, "sel")
	press(m, "tab", " * fr", "tab", " us", "tab", ";")
	if got := m.query.Value(); got != "select * from users;" {
		t.Fatalf("query = %q", got)
	}
}

// The textarea reads key text such as "end" or "left" as a key press, not as text.
func TestAcceptingWordsThatNameKeys(t *testing.T) {
	for typed, want := range map[string]string{"en": "end ", "lef": "left ", "del": "delete "} {
		m := typing(t, typed)
		press(m, "tab")
		if got := m.query.Value(); got != want {
			t.Errorf("%q completed to %q, want %q", typed, got, want)
		}
	}
}

func TestCompletionKeepsCursorInMultilineQuery(t *testing.T) {
	m := typing(t, "SELECT *")
	press(m, "enter", "FROM o", "tab", " WHERE x = 1")
	if got := m.query.Value(); got != "SELECT *\nFROM orders WHERE x = 1" {
		t.Fatalf("query = %q", got)
	}
}

func TestPickCycles(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	press(m, "ctrl+n", "ctrl+n")
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT * FROM users" {
		t.Fatalf("query = %q", got)
	}
	m = typing(t, "SELECT * FROM ")
	press(m, "ctrl+p", "tab")
	if got := m.query.Value(); got != "SELECT * FROM users" {
		t.Fatalf("wrapped query = %q", got)
	}
}

func TestNavigationKeysStillMoveWithoutCompletions(t *testing.T) {
	m := typing(t, "SELECT 1;")
	press(m, "enter", "SELECT 2;", "ctrl+p")
	if m.query.Line() != 0 {
		t.Fatalf("row = %d", m.query.Line())
	}
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT 1;\nSELECT 2;" {
		t.Fatalf("tab changed text: %q", got)
	}
}

func TestEscHidesCompletionsThenLeaves(t *testing.T) {
	m := typing(t, "sel")
	press(m, "esc")
	if m.focus != focusQuery {
		t.Fatal("first esc should only hide completions")
	}
	if items := offered(m); len(items) != 0 {
		t.Fatalf("items after esc = %v", items)
	}
	press(m, "esc")
	if m.focus != focusGrid {
		t.Fatal("second esc should leave the box")
	}
}

func TestHiddenCompletionsReturnOnNextKey(t *testing.T) {
	m := typing(t, "sel")
	press(m, "esc", "e")
	if items := offered(m); len(items) != 1 || items[0] != "select" {
		t.Fatalf("items = %v", items)
	}
}

func TestEnterStillInsertsNewlineWithCompletionsShown(t *testing.T) {
	m := typing(t, "sel")
	press(m, "enter")
	if got := m.query.Value(); got != "sel\n" {
		t.Fatalf("query = %q", got)
	}
}

func TestNoCompletionsInsideWord(t *testing.T) {
	m := typing(t, "SELECT")
	press(m, "left", "left")
	if items := offered(m); len(items) != 0 {
		t.Fatalf("items = %v", items)
	}
}

func TestSuggestionsAreRendered(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	view := m.View()
	for _, want := range []string{"invoices", "orders", "users", "complete"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in view:\n%s", want, view)
		}
	}
}

func TestAcceptingAJoinKeepsTyping(t *testing.T) {
	m := typing(t, "select * from users jo")
	press(m, "ctrl+n", "tab")
	if got := m.query.Value(); got != "select * from users left join " {
		t.Fatalf("query = %q", got)
	}
	if items := offered(m); len(items) != 3 {
		t.Fatalf("tables after the join = %v", items)
	}
	m = typing(t, "SELECT * FROM users lef WHERE 1 = 1")
	for range len(" WHERE 1 = 1") {
		press(m, "left")
	}
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT * FROM users left join WHERE 1 = 1" {
		t.Fatalf("query = %q", got)
	}
}

// 4: accepting inside a word replaces all of it.
func TestAcceptingInsideWordReplacesIt(t *testing.T) {
	m := typing(t, "SELECT * FROM usXX WHERE 1 = 1")
	for range len("XX WHERE 1 = 1") {
		press(m, "left")
	}
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT * FROM users WHERE 1 = 1" {
		t.Fatalf("query = %q", got)
	}
}

func TestAcceptingInsideQuotesReplacesThem(t *testing.T) {
	m := typing(t, `SELECT * FROM "us"`)
	press(m, "left", "tab")
	if got := m.query.Value(); got != `SELECT * FROM "users"` {
		t.Fatalf("query = %q", got)
	}
}

func TestNothingOfferedBeforeOrInsideACompleteWord(t *testing.T) {
	m := typing(t, "SELECT * FROM users")
	press(m, "left", "left")
	if items := offered(m); len(items) != 0 {
		t.Fatalf("inside = %v", items)
	}
	for range len("use") {
		press(m, "left")
	}
	if items := offered(m); len(items) != 0 {
		t.Fatalf("before = %v", items)
	}
}

// 12: a keyword brings its space and what follows it, without doubling a typed space.
func TestKeywordBringsItsSpace(t *testing.T) {
	m := typing(t, "SELECT * FR")
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT * FROM " {
		t.Fatalf("query = %q", got)
	}
	if items := offered(m); len(items) != 3 {
		t.Fatalf("tables after FROM = %v", items)
	}
	press(m, " ", "us", "tab")
	if got := m.query.Value(); got != "SELECT * FROM users" {
		t.Fatalf("name brought a space, or a typed one doubled: %q", got)
	}

	m = typing(t, "COMM")
	press(m, "tab", ";")
	if got := m.query.Value(); got != "COMMIT;" {
		t.Fatalf("query = %q", got)
	}

	// A word in the middle of a line has its space already.
	m = typing(t, "SEL * FROM users")
	for range len(" * FROM users") {
		press(m, "left")
	}
	press(m, "tab")
	if got := m.query.Value(); got != "SELECT * FROM users" {
		t.Fatalf("query = %q", got)
	}
}

// 13: shift+tab picks backward.
func TestShiftTabPicksBackward(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	press(m, "shift+tab", "tab")
	if got := m.query.Value(); got != "SELECT * FROM users" {
		t.Fatalf("query = %q", got)
	}
}

// The arrow keys pick from the list, and wrap at both ends.
func TestArrowsPickCompletions(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	items := m.queryCompletions().Items
	if len(items) < 2 {
		t.Fatalf("items = %v", items)
	}
	press(m, "down")
	if m.suggIdx != 1 {
		t.Fatalf("after down, suggIdx = %d", m.suggIdx)
	}
	press(m, "up", "up")
	if m.suggIdx != len(items)-1 {
		t.Fatalf("after wrapping up, suggIdx = %d, want %d", m.suggIdx, len(items)-1)
	}
	press(m, "down")
	if m.suggIdx != 0 {
		t.Fatalf("after wrapping down, suggIdx = %d", m.suggIdx)
	}
	press(m, "down", "tab")
	if got, want := m.query.Value(), "SELECT * FROM "+items[1].Text; got != want {
		t.Fatalf("query = %q, want %q", got, want)
	}
}

// Without a list on screen, the arrow keys still move the cursor between lines.
func TestArrowsMoveCursorWithoutCompletions(t *testing.T) {
	m := typing(t, "SELECT 1;")
	press(m, "enter", "SELECT 2;", "up")
	if m.query.Line() != 0 {
		t.Fatalf("after up, row = %d", m.query.Line())
	}
	press(m, "down")
	if m.query.Line() != 1 {
		t.Fatalf("after down, row = %d", m.query.Line())
	}

	m = typing(t, "SELECT 1;")
	press(m, "enter", "SELECT * FROM ", "esc", "up")
	if m.query.Line() != 0 {
		t.Fatalf("after hiding the list and pressing up, row = %d", m.query.Line())
	}
}

// 11: the list shows kinds and the place in the list, and lines up with the word.
func TestCompletionListIsDrawnAboveTheBox(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	lines := strings.Split(ansi.Strip(m.View()), "\n")
	boxTop := 1 + m.gridHeight()
	if !strings.Contains(lines[boxTop], "╭") {
		t.Fatalf("box is not at row %d: %q", boxTop, lines[boxTop])
	}
	for i, name := range []string{"invoices", "orders", "users"} {
		row := lines[boxTop-3+i]
		if !strings.Contains(row, name) || !strings.Contains(row, "table") {
			t.Fatalf("row %d = %q", i, row)
		}
	}
	if !strings.Contains(lines[boxTop+1], "1/3") {
		t.Fatalf("header = %q", lines[boxTop+1])
	}
	press(m, "ctrl+n")
	if !strings.Contains(ansi.Strip(m.View()), "2/3") {
		t.Fatal("place in the list did not move")
	}

	// A longer list scrolls to the selection.
	m = typing(t, "")
	var names []string
	for i := range 20 {
		names = append(names, fmt.Sprintf("t%02d", i))
	}
	m.tables = tablesNamed(names...)
	press(m, "SELECT * FROM t")
	for range 10 {
		press(m, "ctrl+n")
	}
	lines = strings.Split(ansi.Strip(m.View()), "\n")
	boxTop = 1 + m.gridHeight()
	if !strings.Contains(lines[boxTop-1], "t10 table") || !strings.Contains(lines[boxTop-6], "t05 table") || !strings.Contains(lines[boxTop+1], "11/20") {
		t.Fatalf("view:\n%s", strings.Join(lines, "\n"))
	}
}

func TestCompletionListKeepsEverythingElseInPlace(t *testing.T) {
	m := typing(t, "SELECT * FROM ")
	withList := strings.Split(ansi.Strip(m.View()), "\n")
	press(m, "esc")
	without := strings.Split(ansi.Strip(m.View()), "\n")
	if len(withList) != len(without) {
		t.Fatalf("rows %d, %d", len(withList), len(without))
	}
	for i := range without {
		if a, b := lipgloss.Width(withList[i]), lipgloss.Width(without[i]); a != b {
			t.Errorf("row %d: width %d, %d\n%s\n%s", i, a, b, withList[i], without[i])
		}
	}
}

func TestServerNamesAreCleanedInTheList(t *testing.T) {
	m := typing(t, "")
	raw := "evil\x1b[31mname"
	m.tables = []*db.Table{{Dialect: sqltext.Postgres, Schema: "public", Base: raw, Name: sqltext.Printable(raw)}}
	press(m, "SELECT * FROM ")
	if strings.Contains(m.View(), "\x1b[31mname") {
		t.Fatal("escape sequence reached the view")
	}
}

// Columns are asked for once per table, and arrive after typing went on.
func TestColumnsAreAskedForOnce(t *testing.T) {
	users := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users"}
	set := complete.Completions("SELECT * FROM users u WHERE u.", "", []*db.Table{users}, sqltext.Postgres)
	if len(set.Need) != 1 || set.Need[0] != users {
		t.Fatalf("need = %v", set.Need)
	}
	users.ColumnsAsked, users.KeysAsked = true, true
	if set = complete.Completions("SELECT * FROM users WHERE ", "", []*db.Table{users}, sqltext.Postgres); len(set.Need) != 0 {
		t.Fatalf("asked twice: %v", set.Need)
	}
	m := typing(t, "")
	m.tables = []*db.Table{users}
	press(m, "SELECT * FROM users WHERE ")
	if items := offered(m); len(items) != 0 {
		t.Fatalf("before columns arrive: %v", items)
	}
	m.Update(columnsMsg{map[*db.Table][]string{users: {"id", "email"}}})
	if items := offered(m); !reflect.DeepEqual(items, []string{"id", "email"}) {
		t.Fatalf("after columns arrive: %v", items)
	}
}

// joinTables is a schema with foreign keys: users point to organisations, orders to
// users, employees to themselves, and shipments to orders by two columns.
func joinTables() []*db.Table {
	table := func(d sqltext.Dialect, name string) *db.Table {
		return &db.Table{Dialect: d, Schema: "public", Base: name, Name: name, ColumnsAsked: true, KeysAsked: true}
	}
	key := func(from, column, to, refColumn string) db.ForeignKey {
		return db.ForeignKey{Schema: "public", Table: from, Columns: []string{column}, RefSchema: "public", RefTable: to, RefColumns: []string{refColumn}}
	}
	orgs, users, orders := table(sqltext.Postgres, "organisations"), table(sqltext.Postgres, "users"), table(sqltext.Postgres, "orders")
	employees, shipments := table(sqltext.Postgres, "employees"), table(sqltext.Postgres, "shipments")
	userOrg := key("users", "organisation_id", "organisations", "id")
	orderUser := key("orders", "user_id", "users", "id")
	manager := key("employees", "manager_id", "employees", "id")
	shipped := db.ForeignKey{
		Schema: "public", Table: "shipments", Columns: []string{"order_id", "order_year"},
		RefSchema: "public", RefTable: "orders", RefColumns: []string{"id", "year"},
	}
	orgs.ForeignKeys = []db.ForeignKey{userOrg}
	users.ForeignKeys = []db.ForeignKey{userOrg, orderUser}
	orders.ForeignKeys = []db.ForeignKey{orderUser, shipped}
	employees.ForeignKeys = []db.ForeignKey{manager}
	shipments.ForeignKeys = []db.ForeignKey{shipped}
	return []*db.Table{employees, orders, orgs, shipments, users}
}

func TestTabWritesTheWholeJoin(t *testing.T) {
	cases := map[string]string{
		"select * from users JOIN":                      "select * from users JOIN organisations ON organisations.id = users.organisation_id",
		"select * from users u JOIN":                    "select * from users u JOIN organisations ON organisations.id = u.organisation_id",
		"select * from users u JOIN ":                   "select * from users u JOIN organisations ON organisations.id = u.organisation_id",
		"select * from users u join o":                  "select * from users u join organisations on organisations.id = u.organisation_id",
		"select * from users u JOIN organisations org":  "select * from users u JOIN organisations org ON org.id = u.organisation_id",
		"select * from users u join organisations ":     "select * from users u join organisations on organisations.id = u.organisation_id",
		"select * from users u JOIN organisations org ": "select * from users u JOIN organisations org ON org.id = u.organisation_id",
	}
	for typed, want := range cases {
		m := typing(t, "")
		m.tables = joinTables()
		press(m, typed)
		press(m, "tab")
		if got := m.query.Value(); got != want {
			t.Errorf("%q gave %q", typed, got)
		}
		if items := offered(m); len(items) != 0 {
			t.Errorf("%q still offers %v", typed, items)
		}
	}
}

// Keys are asked for once per table, and arrive after typing went on.
func TestForeignKeysAreAskedForOnce(t *testing.T) {
	users := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users", ColumnsAsked: true}
	orgs := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "organisations", Name: "organisations", ColumnsAsked: true}
	tables := []*db.Table{orgs, users}
	set := complete.Completions("SELECT * FROM users JOIN ", "", tables, sqltext.Postgres)
	if len(set.NeedKeys) != 1 || set.NeedKeys[0] != users {
		t.Fatalf("needKeys = %v", set.NeedKeys)
	}
	users.KeysAsked = true
	if set = complete.Completions("SELECT * FROM users JOIN ", "", tables, sqltext.Postgres); len(set.NeedKeys) != 0 {
		t.Fatalf("asked twice: %v", set.NeedKeys)
	}
	if set = complete.Completions("DROP TABLE users ", "", tables, sqltext.Postgres); len(set.NeedKeys) != 0 {
		t.Fatalf("a dropped table: %v", set.NeedKeys)
	}
	m := typing(t, "")
	m.tables = tables
	press(m, "SELECT * FROM users JOIN ")
	if items := offered(m); !reflect.DeepEqual(items, []string{"organisations", "users"}) {
		t.Fatalf("before keys arrive: %v", items)
	}
	rows := [][]string{
		{"fk", "public", "users", "organisation_id", "public", "organisations", "id"},
	}
	m.Update(foreignKeysMsg{map[*db.Table][]db.ForeignKey{users: db.ForeignKeysFrom(rows)}})
	if items := offered(m); len(items) == 0 || items[0] != "organisations ON organisations.id = users.organisation_id" {
		t.Fatalf("after keys arrive: %v", items)
	}
}
