package complete

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// completeAt returns the text of each completion.
func completeAt(before, after string, tables []*db.Table, d sqltext.Dialect) (prefix string, items []string) {
	set := Completions(before, after, tables, d)
	for _, it := range set.Items {
		items = append(items, it.Text)
	}
	return set.Prefix, items
}

// withColumns returns a table whose columns were read, as fetchColumns does.
func withColumns(t *db.Table, columns ...string) *db.Table {
	t.ListedColumns, t.ColumnsAsked, t.KeysAsked = columns, true, true
	return t
}

func TestCompletionsFollowDialectAndSchema(t *testing.T) {
	sales := &db.Table{Dialect: sqltext.MySQL, Schema: "sales", Base: "orders", Name: "sales.orders", Qualified: true}
	order := &db.Table{Dialect: sqltext.MySQL, Schema: "shop", Base: "order", Name: "order"}
	_, got := completeAt("SELECT * FROM ", "", []*db.Table{order, sales}, sqltext.MySQL)
	if want := []string{"`order`", "sales.orders"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("mysql = %v", got)
	}
	// A bare name finds a table in another schema.
	_, got = completeAt("SELECT * FROM ord", "", []*db.Table{sales}, sqltext.MySQL)
	if len(got) == 0 || got[0] != "sales.orders" {
		t.Fatalf("bare name = %v", got)
	}
	mixed := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "Users", Name: "Users"}
	_, got = completeAt("SELECT * FROM ", "", []*db.Table{mixed}, sqltext.Postgres)
	if want := []string{`"Users"`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("postgres = %v", got)
	}
}

func TestCompletions(t *testing.T) {
	tables := tablesNamed("invoices", "orders", "users")
	first := func(before string) string {
		_, items := completeAt(before, "", tables, sqltext.Postgres)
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
	_, got := completeAt("SELECT * FROM u", "", tables, sqltext.Postgres)
	if want := []string{"users"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("table slot = %v", got)
	}
	_, got = completeAt("SELECT u", "", tables, sqltext.Postgres)
	if got[0] == "users" || got[len(got)-1] != "users" {
		t.Fatalf("elsewhere = %v", got)
	}
}

func TestCompletionsQuoteNamesThatNeedIt(t *testing.T) {
	_, got := completeAt("SELECT * FROM ", "", tablesNamed("order", "order items", "orders"), sqltext.Postgres)
	want := []string{`"order"`, `"order items"`, "orders"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCompletionsInContext(t *testing.T) {
	users := withColumns(&db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users"}, "id", "email", "name")
	orders := withColumns(&db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "orders", Name: "orders"}, "id", "user_id", "total")
	items := withColumns(&db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "order_items", Name: "order_items"}, "sku")
	mixed := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "Users2", Name: "Users2"}
	reserved := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "user", Name: "user"}
	sales := withColumns(&db.Table{Dialect: sqltext.Postgres, Schema: "sales", Base: "invoices", Name: "sales.invoices", Qualified: true}, "number")
	tables := []*db.Table{users, orders, items, mixed, reserved, sales}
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
		_, got := completeAt(c.before, c.after, tables, sqltext.Postgres)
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
		if _, got := completeAt(before, "", nil, sqltext.Postgres); !reflect.DeepEqual(joinsIn(got), postgres) {
			t.Errorf("postgres %q = %v", before, got)
		}
		if _, got := completeAt(before, "", nil, sqltext.MySQL); !reflect.DeepEqual(joinsIn(got), mysql) {
			t.Errorf("mysql %q = %v", before, got)
		}
	}

	// A word typed in full is not offered again, but the other joins still are.
	_, got := completeAt("SELECT * FROM users JOIN", "", nil, sqltext.Postgres)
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
		_, got := completeAt(before, "", nil, sqltext.Postgres)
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
		_, got := completeAt(before, "", nil, sqltext.Postgres)
		for _, s := range got {
			if strings.HasSuffix(s, " join") {
				t.Errorf("%q = %v", before, got)
			}
		}
	}
	// MySQL has no FULL JOIN, but it can join right after UPDATE.
	if _, got := completeAt("SELECT * FROM users NATURAL ", "", nil, sqltext.MySQL); slices.Contains(got, "FULL JOIN") {
		t.Errorf("mysql natural = %v", got)
	}
	if _, got := completeAt("UPDATE users J", "", nil, sqltext.MySQL); !reflect.DeepEqual(joinsIn(got), mysql) {
		t.Errorf("mysql update = %v", got)
	}
}

func TestReservedWordsAreQuotedPerDialect(t *testing.T) {
	for _, c := range []struct {
		d          sqltext.Dialect
		name, want string
	}{
		{sqltext.Postgres, "user", `"user"`},
		{sqltext.Postgres, "window", `"window"`},
		{sqltext.Postgres, "groups", "groups"},
		{sqltext.Postgres, "date", "date"},
		{sqltext.MySQL, "groups", "`groups`"},
		{sqltext.MySQL, "rank", "`rank`"},
		{sqltext.MySQL, "row", "`row`"},
		{sqltext.MySQL, "system", "`system`"},
		{sqltext.MySQL, "user", "user"},
		{sqltext.MySQL, "date", "date"},
	} {
		if got := IdentText(c.d, c.name); got != c.want {
			t.Errorf("%d %q = %q, want %q", c.d, c.name, got, c.want)
		}
	}
}

func TestWordsFollowTheDialect(t *testing.T) {
	has := func(before string, d sqltext.Dialect, word string) bool {
		_, got := completeAt(before, "", nil, d)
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
		if got := has(c.before, sqltext.Postgres, c.word); got != c.postgres {
			t.Errorf("postgres %q offers %s: %v", c.before, c.word, got)
		}
		if got := has(c.before, sqltext.MySQL, c.word); got != c.mysql {
			t.Errorf("mysql %q offers %s: %v", c.before, c.word, got)
		}
	}
}

func TestLexerFollowsEachDialectsQuotes(t *testing.T) {
	tables := []*db.Table{{Dialect: sqltext.MySQL, Schema: "shop", Base: "users", Name: "users"}}
	for _, c := range []struct {
		d      sqltext.Dialect
		before string
		want   string
	}{
		{sqltext.MySQL, "SELECT * FROM `us", "`users`"},
		{sqltext.MySQL, `SELECT "us`, ""},               // A string on MySQL.
		{sqltext.MySQL, `SELECT 'it\'s `, ""},           // Still inside the string.
		{sqltext.MySQL, "SELECT 5--1 FROM us", "users"}, // Arithmetic, not a comment.
		{sqltext.MySQL, "# note\nSELECT * FROM us", "users"},
		{sqltext.Postgres, "SELECT `a FROM us", "users"}, // A backtick quotes nothing here.
		{sqltext.Postgres, "SELECT $$ us", ""},           // Inside a dollar quote.
		{sqltext.Postgres, "/* a /* b */ c */ SELECT * FROM us", "users"},
		{sqltext.Postgres, "/* a /* b */ us", ""},
	} {
		_, got := completeAt(c.before, "", tables, c.d)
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
	users := withColumns(&db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users"}, "count_all")
	kinds := map[string]string{}
	for _, it := range Completions("SELECT cou", " FROM users", []*db.Table{users}, sqltext.Postgres).Items {
		kinds[it.Text] = it.Kind
	}
	if kinds["count_all"] != KindColumn || kinds["count"] != KindFunction {
		t.Fatalf("kinds = %v", kinds)
	}
	kinds = map[string]string{}
	for _, it := range Completions("SELECT * FROM us", "", []*db.Table{users}, sqltext.Postgres).Items {
		kinds[it.Text] = it.Kind
	}
	if kinds["users"] != KindTable {
		t.Fatalf("kinds = %v", kinds)
	}
}

func TestJoinsFollowForeignKeys(t *testing.T) {
	const org = "organisations ON organisations.id = "
	cases := []struct{ before, after, first string }{
		{"select * from users JOIN ", "", org + "users.organisation_id"},
		{"select * from users u JOIN ", "", org + "u.organisation_id"},
		{"select * from users AS u JOIN ", "", org + "u.organisation_id"},
		{"select * from users u LEFT JOIN ", "", org + "u.organisation_id"},
		{"select * from users U JOIN ", "", org + "U.organisation_id"}, // Quoting would change its meaning.
		{`select * from users "U" JOIN `, "", org + `"U".organisation_id`},
		{"select * from USERS JOIN ", "", org + "users.organisation_id"},
		// With the cursor still on the keyword, the keyword stays as it was typed.
		{"select * from users JOIN", "", "JOIN " + org + "users.organisation_id"},
		{"select * from users u JOIN", "", "JOIN " + org + "u.organisation_id"},
		{"select * from users u join", "", "join organisations on organisations.id = u.organisation_id"},
		{"select * from users u LEFT JOIN", "", "JOIN " + org + "u.organisation_id"},
		// The keywords follow the last one, not the table name being typed.
		{"select * from users u join ", "", "organisations on organisations.id = u.organisation_id"},
		{"SELECT * FROM users u JOIN org", "", org + "u.organisation_id"},
		{"SELECT * FROM users u JOIN ord", "", "orders ON orders.user_id = u.id"},
		// The tables of the query are all a join can link to.
		{"SELECT * FROM organisations o JOIN users u ON u.organisation_id = o.id JOIN ", "", "orders ON orders.user_id = u.id"},
		{"SELECT * FROM orders JOIN ", " WHERE id = 1", "users ON users.id = orders.user_id"},
		{"SELECT * FROM (SELECT 1 FROM users u JOIN ", ") x", org + "u.organisation_id"},
		// Several columns, and a table joining itself under another name.
		{"SELECT * FROM orders o JOIN sh", "", "shipments ON shipments.order_id = o.id AND shipments.order_year = o.year"},
		{"SELECT * FROM employees JOIN ", "", "employees employees2 ON employees2.id = employees.manager_id"},
		{"SELECT * FROM employees e JOIN ", "", "employees ON employees.id = e.manager_id"},
	}
	for _, c := range cases {
		_, got := completeAt(c.before, c.after, joinTables(), sqltext.Postgres)
		if len(got) == 0 || got[0] != c.first {
			t.Errorf("%q first = %v, want %q", c.before, got, c.first)
		}
	}
}

func TestJoinsLeaveOutWhatDoesNotFit(t *testing.T) {
	cases := []struct{ before, after string }{
		{"SELECT * FROM users NATURAL JOIN ", ""}, // These two take no condition.
		{"SELECT * FROM users CROSS JOIN ", ""},
		{"SELECT * FROM users NATURAL LEFT OUTER JOIN", ""},
		{"SELECT * FROM users JOIN ", " ON a = b"}, // The rest of the join is already there.
		{"SELECT * FROM users JOIN ", " USING (id)"},
		{"SELECT * FROM users JOIN ", " o"},
		{"SELECT * FROM users JOIN public.", ""},
		{"SELECT * FROM users JOI", ""},
		{"SELECT * FROM users, ", ""},
		{"SELECT * FROM ", ""},
		{"SELECT JOIN", ""},
		{"SELECT * FROM users u JOIN organisations o ON o.id = u.organisation_id JOIN org", ""}, // Already joined.
		{"SELECT * FROM employees a JOIN employees b ON b.id = a.manager_id JOIN emp", ""},      // Joined once.
	}
	for _, c := range cases {
		for _, it := range Completions(c.before, c.after, joinTables(), sqltext.Postgres).Items {
			if it.Kind == KindJoin {
				t.Errorf("%q%q offers %q", c.before, c.after, it.Text)
			}
		}
	}
}

func TestJoinsOrderAndKeepPlainTables(t *testing.T) {
	_, got := completeAt("SELECT * FROM users JOIN ", "", joinTables(), sqltext.Postgres)
	want := []string{
		"organisations ON organisations.id = users.organisation_id",
		"orders ON orders.user_id = users.id",
		"employees", "orders", "organisations", "shipments", "users",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestJoinsQuoteAndQualifyNames(t *testing.T) {
	groups := &db.Table{Dialect: sqltext.MySQL, Schema: "shop", Base: "group", Name: "group", KeysAsked: true}
	team := &db.Table{Dialect: sqltext.MySQL, Schema: "shop", Base: "team", Name: "team", KeysAsked: true}
	key := db.ForeignKey{Schema: "shop", Table: "team", Columns: []string{"key"}, RefSchema: "shop", RefTable: "group", RefColumns: []string{"id"}}
	team.ForeignKeys = []db.ForeignKey{key}
	_, got := completeAt("SELECT * FROM team t JOIN ", "", []*db.Table{groups, team}, sqltext.MySQL)
	if want := "`group` ON `group`.id = t.`key`"; len(got) == 0 || got[0] != want {
		t.Fatalf("mysql = %v", got)
	}

	// The same name in two schemas, and a key to a table outside the list.
	here := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users", KeysAsked: true}
	there := &db.Table{Dialect: sqltext.Postgres, Schema: "sales", Base: "users", Name: "sales.users", Qualified: true, KeysAsked: true}
	here.ForeignKeys = []db.ForeignKey{
		{Schema: "public", Table: "users", Columns: []string{"sales_id"}, RefSchema: "sales", RefTable: "users", RefColumns: []string{"id"}},
		{Schema: "public", Table: "users", Columns: []string{"ext_id"}, RefSchema: "other", RefTable: "ext", RefColumns: []string{"id"}},
	}
	_, got = completeAt("SELECT * FROM users JOIN ", "", []*db.Table{here, there}, sqltext.Postgres)
	want := []string{
		"sales.users users2 ON users2.id = users.sales_id",
		"other.ext ON ext.id = users.ext_id",
		"users", "sales.users",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("schemas = %v", got)
	}
}

func TestJoinConditionFollowsTheTable(t *testing.T) {
	cases := []struct{ before, after, first string }{
		// The word after the table is its alias, as it was typed.
		{"select * from users JOIN organisations org", "", "org ON org.id = users.organisation_id"},
		{"select * from users u JOIN organisations org", "", "org ON org.id = u.organisation_id"},
		{"select * from users u join organisations org", "", "org on org.id = u.organisation_id"},
		{"select * from users u LEFT JOIN organisations ORG", "", "ORG ON ORG.id = u.organisation_id"},
		{"select * from users u JOIN organisations AS org", "", "org ON org.id = u.organisation_id"},
		{"select * from users u JOIN public.organisations org", "", "org ON org.id = u.organisation_id"},
		{"select * from users u JOIN organisations o", "", "o ON o.id = u.organisation_id"}, // Not yet ON.
		{`select * from users u JOIN organisations "Org`, "", `"Org" ON "Org".id = u.organisation_id`},
		{`select * from users u JOIN organisations "Org`, `"`, `"Org" ON "Org".id = u.organisation_id`},
		// Either side can hold the key, and a key can have several columns.
		{"SELECT * FROM organisations o JOIN users u", "", "u ON u.organisation_id = o.id"},
		{"SELECT * FROM orders o JOIN shipments s", "", "s ON s.order_id = o.id AND s.order_year = o.year"},
		{"SELECT * FROM employees e JOIN employees m", "", "m ON m.id = e.manager_id"},
		{"SELECT * FROM employees JOIN employees m", "", "m ON m.id = employees.manager_id"},
		{"SELECT * FROM users u JOIN organisations o ON o.id = u.organisation_id JOIN orders ord", "", "ord ON ord.user_id = u.id"},
		// Text can follow, as long as it is not the rest of the join.
		{"SELECT * FROM users u JOIN organisations org", " WHERE u.id = 1", "org ON org.id = u.organisation_id"},
		{"SELECT * FROM (SELECT 1 FROM users u JOIN organisations org", ") x", "org ON org.id = u.organisation_id"},
		// After a space, the condition uses the name the table goes by.
		{"select * from users u JOIN organisations ", "", "ON organisations.id = u.organisation_id"},
		{"select * from users u join organisations ", "", "on organisations.id = u.organisation_id"},
		{"select * from users u JOIN organisations org ", "", "ON org.id = u.organisation_id"},
		{"select * from users u JOIN organisations AS org ", "", "ON org.id = u.organisation_id"},
		{`select * from users u JOIN organisations "Org" `, "", `ON "Org".id = u.organisation_id`},
		{"SELECT * FROM employees e JOIN employees ", "", "ON employees.id = e.manager_id"},
		// So it does when ON is being typed, in the case being typed.
		{"select * from users u JOIN organisations on", "", "on organisations.id = u.organisation_id"},
		{"select * from users u JOIN organisations ON", "", "ON organisations.id = u.organisation_id"},
		{"select * from users u JOIN organisations org o", "", "on org.id = u.organisation_id"},
	}
	for _, c := range cases {
		_, got := completeAt(c.before, c.after, joinTables(), sqltext.Postgres)
		if len(got) == 0 || got[0] != c.first {
			t.Errorf("%q|%q first = %v, want %q", c.before, c.after, got, c.first)
		}
	}

	// A word that could be either offers the alias first, then ON.
	_, got := completeAt("SELECT * FROM users u JOIN organisations O", "", joinTables(), sqltext.Postgres)
	want := []string{"O ON O.id = u.organisation_id", "ON organisations.id = u.organisation_id"}
	if len(got) < 2 || !reflect.DeepEqual(got[:2], want) {
		t.Errorf("alias or ON = %v", got)
	}

	groups := &db.Table{Dialect: sqltext.MySQL, Schema: "shop", Base: "group", Name: "group", KeysAsked: true}
	team := &db.Table{Dialect: sqltext.MySQL, Schema: "shop", Base: "team", Name: "team", KeysAsked: true}
	team.ForeignKeys = []db.ForeignKey{{Schema: "shop", Table: "team", Columns: []string{"key"}, RefSchema: "shop", RefTable: "group", RefColumns: []string{"id"}}}
	_, got = completeAt("SELECT * FROM team t JOIN `group` g", "", []*db.Table{groups, team}, sqltext.MySQL)
	if want := "g ON g.id = t.`key`"; len(got) == 0 || got[0] != want {
		t.Errorf("mysql = %v", got)
	}
}

func TestJoinConditionLeavesOutWhatDoesNotFit(t *testing.T) {
	cases := []struct{ before, after string }{
		{"SELECT * FROM users NATURAL JOIN organisations org", ""}, // These two take no condition.
		{"SELECT * FROM users CROSS JOIN organisations ", ""},
		{"SELECT * FROM users NATURAL LEFT OUTER JOIN organisations org ", ""},
		{"SELECT * FROM users JOIN organisations org", " ON a = b"}, // The rest of the join is already there.
		{"SELECT * FROM users JOIN organisations ", " org"},
		{"SELECT * FROM users JOIN organisations ", " ON a = b"},
		{"SELECT * FROM users JOIN organisations AS ", ""}, // Only an alias goes here.
		{"SELECT * FROM users JOIN organisations where", ""},
		{"SELECT * FROM users JOIN organisations org", "x"}, // The cursor is inside the word.
		{"SELECT * FROM users JOIN organisations org w", ""},
		{"SELECT * FROM users u JOIN organisations u", ""}, // The name is already in use.
		{"SELECT * FROM users JOIN organisations users", ""},
		{"SELECT * FROM employees JOIN employees ", ""},
		{"SELECT * FROM users JOIN shipments s", ""},   // No key links them.
		{"SELECT * FROM users JOIN (SELECT 1) x ", ""}, // Not a table.
		{"SELECT * FROM users JOIN nowhere n", ""},
		{"SELECT * FROM users org", ""}, // Not a join.
		{"SELECT * FROM users, organisations org", ""},
	}
	for _, c := range cases {
		for _, it := range Completions(c.before, c.after, joinTables(), sqltext.Postgres).Items {
			if it.Kind == KindJoin {
				t.Errorf("%q|%q offers %q", c.before, c.after, it.Text)
			}
		}
	}
}

func TestDroppedTablesNeedNoColumns(t *testing.T) {
	users := &db.Table{Dialect: sqltext.Postgres, Schema: "public", Base: "users", Name: "users"}
	for _, before := range []string{"DROP TABLE users ", "TRUNCATE users ", "CREATE TABLE users ("} {
		if set := Completions(before, "", []*db.Table{users}, sqltext.Postgres); len(set.Need) != 0 {
			t.Errorf("%q needs %v", before, set.Need)
		}
	}
}

func TestJoinHistoryKeepsTheNewest(t *testing.T) {
	h := JoinHistory{}
	for i := range JoinsKept + 3 {
		h.Add(JoinLink{"public.a", string(rune('a' + i))})
	}
	h.Add(JoinLink{"public.a", "e"})
	got := h["public.a"]
	if len(got) != JoinsKept || got[0] != "e" || got[1] != "m" || slices.Index(got[1:], "e") >= 0 {
		t.Fatalf("got %v", got)
	}
}

func tablesNamed(names ...string) []*db.Table {
	var out []*db.Table
	for _, n := range names {
		out = append(out, &db.Table{Dialect: sqltext.Postgres, Name: n, Base: n})
	}
	return out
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
