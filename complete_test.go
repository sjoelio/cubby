package main

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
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

// complete returns the text of each completion.
func complete(before, after string, tables []*dbTable, d dialect) (prefix string, items []string) {
	set := completions(before, after, tables, d)
	for _, it := range set.items {
		items = append(items, it.text)
	}
	return set.prefix, items
}

// offered returns the text of each completion in the SQL box.
func offered(m *model) []string {
	var items []string
	for _, it := range m.queryCompletions().items {
		items = append(items, it.text)
	}
	return items
}

// withColumns returns a table whose columns were read, as fetchColumns does.
func withColumns(t *dbTable, columns ...string) *dbTable {
	t.listedColumns, t.columnsAsked = columns, true
	return t
}

func tablesNamed(names ...string) []*dbTable {
	var out []*dbTable
	for _, n := range names {
		out = append(out, &dbTable{d: dPostgres, name: n, base: n})
	}
	return out
}

func TestCompletionsFollowDialectAndSchema(t *testing.T) {
	sales := &dbTable{d: dMySQL, schema: "sales", base: "orders", name: "sales.orders", qualified: true}
	order := &dbTable{d: dMySQL, schema: "shop", base: "order", name: "order"}
	_, got := complete("SELECT * FROM ", "", []*dbTable{order, sales}, dMySQL)
	if want := []string{"`order`", "sales.orders"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("mysql = %v", got)
	}
	// A bare name finds a table in another schema.
	_, got = complete("SELECT * FROM ord", "", []*dbTable{sales}, dMySQL)
	if len(got) == 0 || got[0] != "sales.orders" {
		t.Fatalf("bare name = %v", got)
	}
	mixed := &dbTable{d: dPostgres, schema: "public", base: "Users", name: "Users"}
	_, got = complete("SELECT * FROM ", "", []*dbTable{mixed}, dPostgres)
	if want := []string{`"Users"`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("postgres = %v", got)
	}
}

func TestCompletions(t *testing.T) {
	tables := tablesNamed("invoices", "orders", "users")
	first := func(before string) string {
		_, items := complete(before, "", tables, dPostgres)
		if len(items) == 0 {
			return ""
		}
		return items[0]
	}
	cases := map[string]string{
		"SEL":                       "SELECT",
		"sel":                       "select",
		"Sel":                       "SELECT",
		"SELECT * FROM us":          "users",
		"select * from u":           "users",
		"SELECT * FROM ":            "invoices",
		"SELECT * FROM users, ":     "invoices",
		"SELECT * FROM users, o":    "orders",
		"SELECT * FROM users JOIN ": "invoices",
		"DROP TABLE o":              "orders",
		"SELECT us":                 "using",
		"SELECT U":                  "UPPER",
		"SELECT 'it''s' FR":         "FROM",
		"-- note\nSEL":              "SELECT",
		"/* note */ SEL":            "SELECT",

		// No completion.
		"":                    "",
		"SELECT ":             "",
		"SELECT":              "",
		"SELECT * FROM users": "",
		"SELECT users.em":     "",
		"SELECT * FROM main.": "",
		"SELECT 'SEL":         "",
		"SELECT * FROM 'a ":   "",
		"-- SEL":              "",
		"/* SEL":              "",
	}
	for before, want := range cases {
		if got := first(before); got != want {
			t.Errorf("completions(%q) first = %q, want %q", before, got, want)
		}
	}
}

func TestCompletionsRankTablesFirstOnlyWhereTablesGo(t *testing.T) {
	tables := tablesNamed("users")
	_, got := complete("SELECT * FROM u", "", tables, dPostgres)
	if want := []string{"users"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("table slot = %v", got)
	}
	_, got = complete("SELECT u", "", tables, dPostgres)
	if got[0] == "users" || got[len(got)-1] != "users" {
		t.Fatalf("elsewhere = %v", got)
	}
}

func TestCompletionsQuoteNamesThatNeedIt(t *testing.T) {
	_, got := complete("SELECT * FROM ", "", tablesNamed("order", "order items", "orders"), dPostgres)
	want := []string{`"order"`, `"order items"`, "orders"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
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

func TestCompletionsInContext(t *testing.T) {
	users := withColumns(&dbTable{d: dPostgres, schema: "public", base: "users", name: "users"}, "id", "email", "name")
	orders := withColumns(&dbTable{d: dPostgres, schema: "public", base: "orders", name: "orders"}, "id", "user_id", "total")
	items := withColumns(&dbTable{d: dPostgres, schema: "public", base: "order_items", name: "order_items"}, "sku")
	mixed := &dbTable{d: dPostgres, schema: "public", base: "Users2", name: "Users2"}
	reserved := &dbTable{d: dPostgres, schema: "public", base: "user", name: "user"}
	sales := withColumns(&dbTable{d: dPostgres, schema: "sales", base: "invoices", name: "sales.invoices", qualified: true}, "number")
	tables := []*dbTable{users, orders, items, mixed, reserved, sales}
	for _, c := range []struct {
		before, after string
		first         string // "" means nothing is offered
	}{
		// 1: columns, through aliases, from text on either side of the cursor.
		{"SELECT * FROM users WHERE em", "", "email"},
		{"SELECT * FROM users WHERE ", "", "id"},
		{"SELECT users.em", "", "email"},
		{"SELECT u.em FROM users u WHERE u.na", "", "name"},
		{"SELECT u.", " FROM users u", "id"},
		{"SELECT em", "\nFROM users", "email"},
		{"SELECT ", " FROM users", "id"},
		{"SELECT * FROM users u JOIN orders o ON o.", "", "id"},
		{"SELECT (SELECT sk", " FROM order_items) FROM users", "sku"},
		{"SELECT * FROM users WHERE id IN (SELECT user_id FROM orders WHERE em", "", "email"},
		{"SELECT * FROM users; SELECT em", "", ""},
		{"INSERT INTO users (", "", "id"},
		{"INSERT INTO users (id, em", "", "email"},
		{"UPDATE users SET em", "", "email"},
		{"SELECT COUNT(em", ") FROM users", "email"},
		{"ALTER TABLE users DROP COLUMN em", "", "email"},
		// 2: schema-qualified names.
		{"SELECT * FROM sales.", "", "invoices"},
		{"SELECT * FROM sales.in", "", "invoices"},
		{"SELECT * FROM public.us", "", "users"},
		{"SELECT sales.invoices.nu", "", "number"},
		// 3: matches inside a name, ranked below prefix matches.
		{"SELECT * FROM item", "", "order_items"},
		{"SELECT * FROM ord", "", "orders"},
		{"SELECT * FROM rder", "", "orders"},
		// 5: quoted names.
		{"SELECT * FROM \"us", "", "\"users\""},
		{"SELECT \"em", " FROM users", "\"email\""},
		// 7: an exact name that still needs quotes is offered.
		{"SELECT * FROM Users2", "", "\"Users2\""},
		{"SELECT * FROM user", "", "\"user\""},
		{"SELECT * FROM orders", "", ""},
		{"SELECT * FROM ORDERS", "", ""},
		// 8: where a table name goes.
		{"SELECT * FROM users u, ", "", "users"},
		{"SELECT * FROM users u, o", "", "orders"},
		{"SELECT * FROM public.users, ", "", "users"},
		{"SELECT * FROM \"users\", ", "", "users"},
		{"DROP TABLE IF EXISTS ", "", "users"},
		{"DROP TABLE IF EXISTS o", "", "orders"},
		{"DROP TABLE IF ", "", "EXISTS"},
		{"ALTER TABLE ONLY ", "", "users"},
		{"TRUNCATE ", "", "users"},
		{"TRUNCATE o", "", "orders"},
		{"CREATE INDEX i ON ", "", "users"},
		{"ALTER TABLE t ADD FOREIGN KEY (a) REFERENCES o", "", "orders"},
		{"SELECT * FROM (SELECT * FROM o", "", "orders"},
		// Not where a table name goes.
		{"SELECT EXTRACT(year FROM ", ") FROM orders", "id"},
		{"SELECT a IS DISTINCT FROM ", " FROM orders", "id"},
		{"SELECT * FROM users FOR UPDATE ", "", ""},
		{"CREATE TABLE ", "", ""},
		{"SELECT * FROM users AS ", "", ""},
		// 9: what fits the clause.
		{"SELECT * FROM users i", "", "inner join"},
		{"SELECT * FROM users I", "", "INNER JOIN"},
		{"SELECT * FROM users ", "", "WHERE"},
		{"select * from users ", "", "where"},
		{"SELECT * FROM users JOIN orders ", "", "ON"},
		{"SELECT * FROM users GROUP ", "", "BY"},
		{"SELECT * FROM users ORDER BY ", "", "id"},
		{"SELECT * FROM users ORDER BY id ", "", "ASC"},
		{"SELECT * ", "", "FROM"},
		{"SELECT id ", "", "FROM"},
		{"SELECT * FROM users WHERE id = 1 ", "", "AND"},
		{"SELECT * FROM users WHERE id = ", "", "id"},
		{"SELECT * FROM users LEFT ", "", "JOIN"},
		{"INSERT ", "", "INTO"},
		{"INSERT INTO users ", "", "VALUES"},
		{"UPDATE users ", "", "SET"},
		{"SELECT CASE WHEN id = 1 ", " FROM users", "THEN"},
		{"SELECT * FROM (", "", "SELECT"},
		{"SELECT * FROM users LIMIT 1 ", "", "OFFSET"},
	} {
		_, got := complete(c.before, c.after, tables, dPostgres)
		first := ""
		if len(got) > 0 {
			first = got[0]
		}
		if first != c.first {
			t.Errorf("%q|%q: first = %q, want %q (%v)", c.before, c.after, first, c.first, got)
		}
	}
}

func TestJoinsFollowTheContext(t *testing.T) {
	postgres := []string{
		"JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "FULL JOIN", "CROSS JOIN", "NATURAL JOIN",
		"LEFT OUTER JOIN", "RIGHT OUTER JOIN", "FULL OUTER JOIN",
		"NATURAL LEFT JOIN", "NATURAL RIGHT JOIN", "NATURAL FULL JOIN", "NATURAL INNER JOIN",
		"NATURAL LEFT OUTER JOIN", "NATURAL RIGHT OUTER JOIN", "NATURAL FULL OUTER JOIN",
	}
	mysql := []string{
		"JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "CROSS JOIN", "NATURAL JOIN", "STRAIGHT_JOIN",
		"LEFT OUTER JOIN", "RIGHT OUTER JOIN",
		"NATURAL LEFT JOIN", "NATURAL RIGHT JOIN", "NATURAL INNER JOIN",
		"NATURAL LEFT OUTER JOIN", "NATURAL RIGHT OUTER JOIN",
	}
	joinsIn := func(items []string) []string {
		return slices.DeleteFunc(items, func(s string) bool { return !strings.HasSuffix(s, "JOIN") })
	}
	for _, before := range []string{
		"SELECT * FROM users J",
		"SELECT * FROM users JO",
		"SELECT * FROM users u J",
		"SELECT * FROM users AS u J",
		"SELECT * FROM users, orders J",
		"SELECT * FROM (SELECT 1) x J",
		"SELECT * FROM users JOIN orders J",
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id J",
		"SELECT * FROM users JOIN orders USING (id) J",
		"DELETE FROM users USING orders J",
		"DELETE FROM users WHERE id IN (SELECT id FROM orders J",
	} {
		if _, got := complete(before, "", nil, dPostgres); !reflect.DeepEqual(joinsIn(got), postgres) {
			t.Errorf("postgres %q = %v", before, got)
		}
		if _, got := complete(before, "", nil, dMySQL); !reflect.DeepEqual(joinsIn(got), mysql) {
			t.Errorf("mysql %q = %v", before, got)
		}
	}

	// A word typed in full is not offered again, but the other joins still are.
	_, got := complete("SELECT * FROM users JOIN", "", nil, dPostgres)
	if !reflect.DeepEqual(joinsIn(got), postgres[1:]) {
		t.Errorf("typed in full = %v", got)
	}
	// Part of a join narrows the list, in the case being typed.
	for before, want := range map[string][]string{
		"SELECT * FROM users le":             {"left join", "left outer join"},
		"SELECT * FROM users F":              {"FULL JOIN", "FULL OUTER JOIN"},
		"SELECT * FROM users NATURAL l":      {"left join", "left outer join"},
		"SELECT * FROM users LEFT ":          {"JOIN", "OUTER JOIN"},
		"SELECT * FROM users LEFT o":         {"outer join"},
		"SELECT * FROM users LEFT OUTER ":    {"JOIN"},
		"SELECT * FROM users NATURAL LEFT ":  {"JOIN", "OUTER JOIN"},
		"select * from users cross ":         {"join"},
		"SELECT * FROM users JOIN orders CR": {"CROSS JOIN"},
	} {
		_, got := complete(before, "", nil, dPostgres)
		var joins []string
		for _, s := range got {
			if strings.HasSuffix(strings.ToLower(s), "join") {
				joins = append(joins, s)
			}
		}
		if !reflect.DeepEqual(joins, want) {
			t.Errorf("%q = %v, want %v", before, got, want)
		}
	}
	// Where no join can go, none but the bare keyword is offered.
	for _, before := range []string{"SELECT j", "SELECT * FROM users WHERE id = 1 j", "DELETE FROM users j", "UPDATE users j"} {
		_, got := complete(before, "", nil, dPostgres)
		for _, s := range got {
			if strings.HasSuffix(s, " join") {
				t.Errorf("%q = %v", before, got)
			}
		}
	}
	// MySQL has no FULL JOIN, but it can join right after UPDATE.
	if _, got := complete("SELECT * FROM users NATURAL ", "", nil, dMySQL); slices.Contains(got, "FULL JOIN") {
		t.Errorf("mysql natural = %v", got)
	}
	if _, got := complete("UPDATE users J", "", nil, dMySQL); !reflect.DeepEqual(joinsIn(got), mysql) {
		t.Errorf("mysql update = %v", got)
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

func TestReservedWordsAreQuotedPerDialect(t *testing.T) {
	for _, c := range []struct {
		d          dialect
		name, want string
	}{
		{dPostgres, "user", `"user"`},
		{dPostgres, "window", `"window"`},
		{dPostgres, "groups", "groups"},
		{dPostgres, "date", "date"},
		{dMySQL, "groups", "`groups`"},
		{dMySQL, "rank", "`rank`"},
		{dMySQL, "row", "`row`"},
		{dMySQL, "system", "`system`"},
		{dMySQL, "user", "user"},
		{dMySQL, "date", "date"},
	} {
		if got := c.d.identText(c.name); got != c.want {
			t.Errorf("%d %q = %q, want %q", c.d, c.name, got, c.want)
		}
	}
}

func TestWordsFollowTheDialect(t *testing.T) {
	has := func(before string, d dialect, word string) bool {
		_, got := complete(before, "", nil, d)
		return slices.Contains(got, word)
	}
	for _, c := range []struct {
		before, word    string
		postgres, mysql bool
	}{
		{"SELECT IFN", "IFNULL", false, true},
		{"SELECT GROUP_", "GROUP_CONCAT", false, true},
		{"SELECT STRING", "STRING_AGG", true, false},
		{"SELECT a IL", "ILIKE", true, false},
		{"SELECT NO", "NOW", true, true},
		{"SHO", "SHOW", true, true},
		{"DESCR", "DESCRIBE", false, true},
		{"TRUNC", "TRUNCATE", true, true},
	} {
		if got := has(c.before, dPostgres, c.word); got != c.postgres {
			t.Errorf("postgres %q offers %s: %v", c.before, c.word, got)
		}
		if got := has(c.before, dMySQL, c.word); got != c.mysql {
			t.Errorf("mysql %q offers %s: %v", c.before, c.word, got)
		}
	}
}

func TestLexerFollowsEachDialectsQuotes(t *testing.T) {
	tables := []*dbTable{{d: dMySQL, schema: "shop", base: "users", name: "users"}}
	for _, c := range []struct {
		d      dialect
		before string
		want   string
	}{
		{dMySQL, "SELECT * FROM `us", "`users`"},
		{dMySQL, `SELECT "us`, ""},               // A string on MySQL.
		{dMySQL, `SELECT 'it\'s `, ""},           // Still inside the string.
		{dMySQL, "SELECT 5--1 FROM us", "users"}, // Arithmetic, not a comment.
		{dMySQL, "# note\nSELECT * FROM us", "users"},
		{dPostgres, "SELECT `a FROM us", "users"}, // A backtick quotes nothing here.
		{dPostgres, "SELECT $$ us", ""},           // Inside a dollar quote.
		{dPostgres, "/* a /* b */ c */ SELECT * FROM us", "users"},
		{dPostgres, "/* a /* b */ us", ""},
	} {
		_, got := complete(c.before, "", tables, c.d)
		first := ""
		if len(got) > 0 {
			first = got[0]
		}
		if first != c.want {
			t.Errorf("%d %q: first = %q, want %q (%v)", c.d, c.before, first, c.want, got)
		}
	}
}

func TestCompletionKinds(t *testing.T) {
	users := withColumns(&dbTable{d: dPostgres, schema: "public", base: "users", name: "users"}, "count_all")
	kinds := map[string]string{}
	for _, it := range completions("SELECT cou", " FROM users", []*dbTable{users}, dPostgres).items {
		kinds[it.text] = it.kind
	}
	if kinds["count_all"] != kindColumn || kinds["count"] != kindFunction {
		t.Fatalf("kinds = %v", kinds)
	}
	kinds = map[string]string{}
	for _, it := range completions("SELECT * FROM us", "", []*dbTable{users}, dPostgres).items {
		kinds[it.text] = it.kind
	}
	if kinds["users"] != kindTable {
		t.Fatalf("kinds = %v", kinds)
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
	m.tables = []*dbTable{{d: dPostgres, schema: "public", base: raw, name: cleanCell(raw)}}
	press(m, "SELECT * FROM ")
	if strings.Contains(m.View(), "\x1b[31mname") {
		t.Fatal("escape sequence reached the view")
	}
}

// Columns are asked for once per table, and arrive after typing went on.
func TestColumnsAreAskedForOnce(t *testing.T) {
	users := &dbTable{d: dPostgres, schema: "public", base: "users", name: "users"}
	set := completions("SELECT * FROM users u WHERE u.", "", []*dbTable{users}, dPostgres)
	if len(set.need) != 1 || set.need[0] != users {
		t.Fatalf("need = %v", set.need)
	}
	users.columnsAsked = true
	if set = completions("SELECT * FROM users WHERE ", "", []*dbTable{users}, dPostgres); len(set.need) != 0 {
		t.Fatalf("asked twice: %v", set.need)
	}
	m := typing(t, "")
	m.tables = []*dbTable{users}
	press(m, "SELECT * FROM users WHERE ")
	if items := offered(m); len(items) != 0 {
		t.Fatalf("before columns arrive: %v", items)
	}
	m.Update(columnsMsg{map[*dbTable][]string{users: {"id", "email"}}})
	if items := offered(m); !reflect.DeepEqual(items, []string{"id", "email"}) {
		t.Fatalf("after columns arrive: %v", items)
	}
}

func TestDroppedTablesNeedNoColumns(t *testing.T) {
	users := &dbTable{d: dPostgres, schema: "public", base: "users", name: "users"}
	for _, before := range []string{"DROP TABLE users ", "TRUNCATE users ", "CREATE TABLE users ("} {
		if set := completions(before, "", []*dbTable{users}, dPostgres); len(set.need) != 0 {
			t.Errorf("%q needs %v", before, set.need)
		}
	}
}
