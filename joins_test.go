package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// namedTables is a schema linked only by column names: answers.respondent_id holds an
// id of respondents, and respondents.survey_id one of surveys. categories has a key.
func namedTables() []*dbTable {
	table := func(name string, columns ...string) *dbTable {
		return withColumns(&dbTable{d: dPostgres, schema: "public", base: name, name: name}, columns...)
	}
	respondents := table("respondents", "id", "survey_id", "category_id", "nothing_id")
	respondents.guessedKeys = guessedKeysFrom("public", "respondents", [][]string{
		{"answers", "respondent_id"}, {"respondents", "respondent_id"}, {"a_view", "respondent_id"},
	})
	respondents.foreignKeys = []foreignKey{{
		schema: "public", table: "respondents", columns: []string{"category_id"},
		refSchema: "public", refTable: "categories", refColumns: []string{"code"},
	}}
	return []*dbTable{
		table("answers", "id", "respondent_id"), table("categories", "code", "id"),
		respondents, table("surveys", "id"),
	}
}

func TestJoinsFollowColumnNames(t *testing.T) {
	_, got := complete("SELECT * FROM respondents JOIN ", "", namedTables(), dPostgres)
	want := []string{
		// The declared key first, and no guess for its column.
		"categories ON categories.code = respondents.category_id",
		"surveys ON surveys.id = respondents.survey_id",
		// A view or the table itself is not offered, and nothing_id names no table.
		"answers ON answers.respondent_id = respondents.id",
		"answers", "categories", "respondents", "surveys",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	_, got = complete("SELECT * FROM respondents r JOIN answers ", "", namedTables(), dPostgres)
	if len(got) == 0 || got[0] != "ON answers.respondent_id = r.id" {
		t.Fatalf("condition = %v", got)
	}
	_, got = complete("SELECT * FROM answers a JOIN ", "", namedTables(), dPostgres)
	if len(got) == 0 || got[0] != "respondents ON respondents.id = a.respondent_id" {
		t.Fatalf("from answers = %v", got)
	}

	// A table without an id column takes no guess.
	tables := namedTables()
	tables[2].listedColumns = []string{"uuid"}
	_, got = complete("SELECT * FROM respondents JOIN ", "", tables, dPostgres)
	if slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "answers ON") }) {
		t.Fatalf("no id = %v", got)
	}
}

func TestNamesForGuessedLinks(t *testing.T) {
	for name, want := range map[string][]string{
		"respondents": {"respondents", "respondent"},
		"categories":  {"categories", "category", "categorie"},
		"statuses":    {"statuses", "statuse", "status"},
		"address":     {"address"},
		"person":      {"person"},
	} {
		if got := singulars(name); !reflect.DeepEqual(got, want) {
			t.Errorf("singulars(%q) = %v", name, got)
		}
	}
	if got := plurals("category"); !reflect.DeepEqual(got, []string{"categorys", "categoryes", "categories", "category"}) {
		t.Errorf("plurals = %v", got)
	}
	query, args := (&dbTable{d: dPostgres, schema: "public", base: "users"}).guessedKeysQuery()
	if !strings.Contains(query, "COLUMN_NAME IN ($2, $3)") || !reflect.DeepEqual(args, []any{"public", "users_id", "user_id"}) {
		t.Errorf("postgres: %s %v", query, args)
	}
	query, _ = (&dbTable{d: dMySQL, schema: "shop", base: "users"}).guessedKeysQuery()
	if !strings.Contains(query, "TABLE_SCHEMA = ? AND COLUMN_NAME IN (?, ?)") {
		t.Errorf("mysql: %s", query)
	}
}

func TestRecentJoinsComeFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.json")
	if err := saveConnections(path, []connection{{name: "one"}, {name: "two"}}); err != nil {
		t.Fatal(err)
	}
	m := typing(t, "")
	m.restoreConns(path)
	m.conns[0].connected = true
	m.tables, m.activeConn = joinTables(), 0
	pick := func(typed, want string) {
		t.Helper()
		m.query.SetValue("")
		press(m, typed)
		i := slices.Index(offered(m), want)
		if i < 0 {
			t.Fatalf("%q does not offer %q: %v", typed, want, offered(m))
		}
		m.suggIdx = i
		m.Update(tea.KeyMsg{Type: tea.KeyTab})
		if got := m.query.Value(); got != typed+want {
			t.Fatalf("accepted %q", got)
		}
	}
	first := func(typed string) string {
		t.Helper()
		m.query.SetValue("")
		press(m, typed)
		if items := offered(m); len(items) > 0 {
			return items[0]
		}
		return ""
	}

	const orders = "orders ON orders.user_id = users.id"
	if got := first("SELECT * FROM users JOIN "); got == orders {
		t.Fatal("orders comes first before it is picked")
	}
	pick("SELECT * FROM users JOIN ", orders)
	if got := first("SELECT * FROM users JOIN "); got != orders {
		t.Fatalf("after picking orders, first = %q", got)
	}
	// The history is the table's, whatever the alias, and a name typed still ranks first.
	if got := first("select * from users u join "); got != "orders on orders.user_id = u.id" {
		t.Fatalf("with an alias, first = %q", got)
	}
	if got := first("SELECT * FROM users JOIN org"); !strings.HasPrefix(got, "organisations") {
		t.Fatalf("typing org, first = %q", got)
	}
	// Another connection has its own history.
	m.activeConn, m.conns[1].connected = 1, true
	if got := first("SELECT * FROM users JOIN "); got == "" || got == orders {
		t.Fatal("history leaked to another connection")
	}

	// It survives a restart, newest first.
	m.activeConn = 0
	pick("SELECT * FROM users JOIN ", "organisations ON organisations.id = users.organisation_id")
	again := sized(t, 120, 30)
	again.restoreConns(path)
	want := joinHistory{"public.users": {
		"public.organisations(id)=(organisation_id)",
		"public.orders(user_id)=(id)",
	}}
	if !reflect.DeepEqual(again.joins["one"], want) {
		t.Fatalf("saved %v", again.joins)
	}
	if info, err := os.Stat(filepath.Join(dir, "joins.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("joins.json: %v %v", info, err)
	}
}

func TestJoinHistoryKeepsTheNewest(t *testing.T) {
	h := joinHistory{}
	for i := range joinsKept + 3 {
		h.add(joinLink{"public.a", string(rune('a' + i))})
	}
	h.add(joinLink{"public.a", "e"})
	got := h["public.a"]
	if len(got) != joinsKept || got[0] != "e" || got[1] != "m" || slices.Index(got[1:], "e") >= 0 {
		t.Fatalf("got %v", got)
	}
}
