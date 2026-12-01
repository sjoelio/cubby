package tui

import (
	"slices"
	"strings"
	"testing"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// showResult puts a finished run of text on the Results tab, as if the server
// returned headers and rows.
func showResult(m *model, text string, headers []string, rows [][]string) {
	m.querySeq++
	m.cancel = func() {}
	m.setTab(resultsTab)
	m.finishQuery(queryDoneMsg{id: m.querySeq, results: []db.QueryResult{{Headers: headers, Rows: rows, Text: text, SQL: text}}})
	m.focus = focusGrid
}

func userRows(n int) [][]string {
	var rows [][]string
	for i := range n {
		rows = append(rows, []string{string(rune('1' + i)), "user@example.com", "Ann"})
	}
	return rows
}

func TestTableSelectReadsOnlyOneTablesRows(t *testing.T) {
	for _, tc := range []struct {
		text string
		ok   bool
	}{
		{"SELECT * FROM users", true},
		{"select id, name from public.users u where name like 'A%' order by id limit 5", true},
		{"SELECT u.* FROM users AS u WHERE id IN (SELECT user_id FROM orders)", true},
		{"SELECT EXTRACT(year FROM created_at), id FROM users", true},
		{"SELECT * FROM users JOIN orders ON orders.user_id = users.id", false},
		{"SELECT * FROM users, orders", false},
		{"SELECT name, count(*) FROM users GROUP BY name", false},
		{"SELECT DISTINCT name FROM users", false},
		{"SELECT id FROM users UNION SELECT id FROM orders", false},
		{"SELECT * FROM users WHERE id = 1 FOR UPDATE", false},
		{"SELECT * FROM (SELECT * FROM users) x", false},
		{"WITH x AS (SELECT 1) SELECT * FROM users", false},
		{"SELECT 1", false},
		{"UPDATE users SET name = 'x'", false},
	} {
		if _, ok := parseTableSelect(sqltext.Postgres, tc.text); ok != tc.ok {
			t.Errorf("%s: ok = %v", tc.text, ok)
		}
	}
}

func TestResultColumnsMatchTheTableByTheSelectList(t *testing.T) {
	users := fixtureTable("users", []string{"id", "email", "name"}, 0, nil)
	for _, tc := range []struct {
		text    string
		headers []string
		cols    []int
		pk      int
	}{
		{"SELECT * FROM users", []string{"id", "email", "name"}, []int{0, 1, 2}, 0},
		{"SELECT name, ID FROM users", []string{"name", "id"}, []int{2, 0}, 1},
		// An alias names the header, not the column.
		{"SELECT name AS id, id AS key FROM users u", []string{"id", "key"}, []int{2, 0}, 1},
		{"SELECT upper(name) AS name, u.email FROM users u", []string{"name", "email"}, []int{-1, 1}, -1},
		{"SELECT id + 1 AS id, *, \"Name\" FROM users", []string{"id", "id", "email", "name", "Name"}, []int{-1, 0, 1, 2, -1}, 1},
		// A qualifier that is not the table's is not its column.
		{"SELECT other.id, users.name FROM users", []string{"id", "name"}, []int{-1, 2}, -1},
	} {
		sel, ok := parseTableSelect(sqltext.Postgres, tc.text)
		if !ok {
			t.Fatalf("%s: not read", tc.text)
		}
		src, ok := sel.source(users, sqltext.Postgres, tc.headers)
		if !ok || !slices.Equal(src.cols, tc.cols) || src.pk != tc.pk {
			t.Errorf("%s: ok %v %+v", tc.text, ok, src)
		}
	}
	// The table gained a column since the query ran.
	sel, _ := parseTableSelect(sqltext.Postgres, "SELECT * FROM users")
	if _, ok := sel.source(users, sqltext.Postgres, []string{"id", "email"}); ok {
		t.Error("a * that no longer matches was accepted")
	}
}

func TestEditingAResultSavesAnUpdateOfItsTable(t *testing.T) {
	m := offline(t, 160, 30)
	showResult(m, "SELECT id, name, upper(name) AS shout FROM users WHERE id < 4",
		[]string{"id", "name", "shout"}, [][]string{{"1", "Ann", "ANN"}, {"2", "Bob", "BOB"}, {"3", "Cy", "CY"}})
	m.rowCursor, m.colCursor = 1, 1
	press(m, "e")
	if !m.editing {
		t.Fatalf("no edit box: %s", m.flash)
	}
	m.cell.SetValue("Bobby")
	press(m, "enter")
	if got := m.resultGrid.Rows[1][1]; got != "Bobby" {
		t.Fatalf("cell %q", got)
	}
	if s := m.viewStatus(); !strings.Contains(s, "1 pending") {
		t.Fatalf("status %q", s)
	}
	if !strings.Contains(m.viewGrid(), "~ ") {
		t.Fatal("edited row is not marked")
	}
	press(m, "ctrl+s")
	if m.screen != screenSave {
		t.Fatalf("save did not open: %s", m.flash)
	}
	want := "UPDATE users SET name = 'Bobby' WHERE id = 2;"
	if s := m.viewSave(); !strings.Contains(s, "Save 1 change(s) to users") || len(m.saving.changes) != 1 || m.saving.changes[0].Preview != want {
		t.Fatalf("save %q, %+v", s, m.saving.changes)
	}
	press(m, "esc")
	press(m, "u")
	if got := m.resultGrid.Rows[1][1]; got != "Bob" || m.hasPending() {
		t.Fatalf("after undo: %q pending %v", got, m.hasPending())
	}
}

func TestResultEditsAreRefusedWhereTheRowIsNotKnown(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		headers    []string
		col        int
		flash      string
	}{
		{"computed column", "SELECT id, upper(name) AS name FROM users", []string{"id", "name"}, 1, "name is computed by the query"},
		{"no primary key", "SELECT name FROM users", []string{"name"}, 0, "Add id to the query's columns"},
		{"join", "SELECT users.id, orders.id FROM users JOIN orders ON orders.user_id = users.id", []string{"id", "id"}, 0, "not one table's"},
		{"unlisted table", "SELECT id FROM accounts", []string{"id"}, 0, "accounts is not listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := offline(t, 160, 30)
			rows := [][]string{make([]string, len(tc.headers))}
			showResult(m, tc.text, tc.headers, rows)
			m.colCursor = tc.col
			press(m, "e")
			if m.editing || !strings.Contains(m.flash, tc.flash) {
				t.Fatalf("editing %v, flash %q", m.editing, m.flash)
			}
		})
	}
}

func TestAColumnShownTwiceChangesTogether(t *testing.T) {
	m := offline(t, 200, 30)
	showResult(m, "SELECT *, name FROM users", []string{"id", "email", "name", "active", "created_at", "name"},
		[][]string{{"1", "a@x", "Ann", "1", "2026-01-01", "Ann"}})
	m.colCursor = 5
	press(m, "e")
	m.cell.SetValue("Anna")
	press(m, "enter")
	if got := m.resultGrid.Rows[0]; got[2] != "Anna" || got[5] != "Anna" {
		t.Fatalf("row %v", got)
	}
	press(m, "ctrl+s")
	if len(m.saving.changes) != 1 || m.saving.changes[0].Preview != "UPDATE users SET name = 'Anna' WHERE id = 1;" {
		t.Fatalf("%+v", m.saving.changes)
	}
}

func TestResultRowsAreNotAddedOrDeleted(t *testing.T) {
	m := offline(t, 160, 30)
	showResult(m, "SELECT id, email, name FROM users", []string{"id", "email", "name"}, userRows(2))
	for _, k := range []string{"n", "d", "x"} {
		press(m, k)
		if !strings.Contains(m.flash, "not added or deleted") || len(m.resultGrid.Rows) != 2 {
			t.Fatalf("%s: %q", k, m.flash)
		}
	}
}

func TestEditedResultsHoldOffTheNextRun(t *testing.T) {
	m := offline(t, 160, 30)
	showResult(m, "SELECT id, email, name FROM users", []string{"id", "email", "name"}, userRows(2))
	m.colCursor = 2
	press(m, "e")
	m.cell.SetValue("Zed")
	press(m, "enter")
	press(m, "/")
	m.query.SetValue("SELECT 1")
	press(m, "ctrl+r")
	if !strings.Contains(m.flash, "Save or undo the edited result rows") || m.resultGrid.Rows[0][2] != "Zed" {
		t.Fatalf("flash %q", m.flash)
	}
}

func TestSavingAResultWaitsForTheTablesOwnEdits(t *testing.T) {
	m := offline(t, 160, 30)
	m.tables[2].Rows[5].Cells[2] = "Changed"
	showResult(m, "SELECT id, email, name FROM users", []string{"id", "email", "name"}, userRows(2))
	m.colCursor = 2
	press(m, "e")
	m.cell.SetValue("Zed")
	press(m, "enter")
	press(m, "ctrl+s")
	if m.screen == screenSave || !strings.Contains(m.flash, "pending changes to users on the Data tab") {
		t.Fatalf("flash %q", m.flash)
	}
}

func TestFollowingAKeyFromAResultAndBack(t *testing.T) {
	m := withOrderKey(t, 0)
	showResult(m, "SELECT o.id, o.user_id, o.total * 2 AS doubled FROM orders o WHERE total > 0",
		[]string{"id", "user_id", "doubled"}, [][]string{{"12", "2", "40.00"}, {"3", "3", "40.00"}})
	m.rowCursor, m.colCursor = 0, 1
	if s := m.viewStatus(); !strings.Contains(s, "go to users") {
		t.Fatalf("status %q", s)
	}
	press(m, "o")
	if m.failed || m.tab != 0 || m.table().Name != "users" {
		t.Fatalf("tab %d on %s: %s", m.tab, m.table().Name, m.flash)
	}
	if got := m.table().Rows[m.rowCursor].Cells[0]; got != "2" {
		t.Fatalf("row %s", got)
	}
	press(m, "O")
	if m.tab != resultsTab || m.rowCursor != 0 || m.colCursor != 1 {
		t.Fatalf("back on tab %d row %d col %d: %s", m.tab, m.rowCursor, m.colCursor, m.flash)
	}
	m.colCursor = 2
	press(m, "o")
	if !strings.Contains(m.flash, "Not a foreign key") {
		t.Fatalf("flash %q", m.flash)
	}
}

func TestFollowingAKeyNeedsEveryKeyColumnInTheResult(t *testing.T) {
	m := withOrderKey(t, 0)
	key := db.ForeignKey{Schema: "public", Table: "orders", Columns: []string{"id", "user_id"}, RefSchema: "public", RefTable: "users", RefColumns: []string{"id", "name"}}
	m.tables[1].ForeignKeys = []db.ForeignKey{key}
	showResult(m, "SELECT user_id FROM orders", []string{"user_id"}, [][]string{{"2"}})
	press(m, "o")
	if !strings.Contains(m.flash, "Add id to the query's columns") || m.tab != resultsTab {
		t.Fatalf("flash %q", m.flash)
	}
}

func TestGoingBackToReplacedResults(t *testing.T) {
	m := withOrderKey(t, 0)
	showResult(m, "SELECT id, user_id FROM orders", []string{"id", "user_id"}, [][]string{{"1", "1"}})
	m.colCursor = 1
	press(m, "o")
	showResult(m, "SELECT 1", []string{"?column?"}, [][]string{{"1"}})
	m.setTab(0)
	press(m, "O")
	if !strings.Contains(m.flash, "results are gone") {
		t.Fatalf("flash %q", m.flash)
	}
}
