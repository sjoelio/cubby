package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestSplitStatements(t *testing.T) {
	for _, c := range []struct {
		name string
		d    dialect
		sql  string
		want []string
	}{
		{"two reads", dPostgres, "select * from users; select * from licenses;", []string{"select * from users", "select * from licenses"}},
		{"transaction", dMySQL, "start transaction; delete from users; rollback;", []string{"start transaction", "delete from users", "rollback"}},
		{"no semicolon at the end", dMySQL, "select 1;\nselect 2", []string{"select 1", "select 2"}},
		{"only semicolons", dMySQL, " ; ;; ", nil},
		{"empty statements", dMySQL, ";select 1;;select 2;", []string{"select 1", "select 2"}},
		{"only a comment", dPostgres, "-- nothing here", nil},
		{"trailing comment", dPostgres, "select 1; -- done", []string{"select 1"}},
		{"leading comment stays", dPostgres, "-- why\nselect 1; select 2", []string{"-- why\nselect 1", "select 2"}},
		{"in a string", dPostgres, "select 'a;b'; select 2", []string{"select 'a;b'", "select 2"}},
		{"doubled quote", dPostgres, "select 'it''s;'; select 2", []string{"select 'it''s;'", "select 2"}},
		{"backslash in a Postgres string", dPostgres, `select 'a\'; select 2`, []string{`select 'a\'`, "select 2"}},
		{"backslash in a MySQL string", dMySQL, `select 'a\';b'; select 2`, []string{`select 'a\';b'`, "select 2"}},
		{"Postgres escape string", dPostgres, `select E'a\';b'; select 2`, []string{`select E'a\';b'`, "select 2"}},
		{"quoted identifier", dPostgres, `select "a;b"; select 2`, []string{`select "a;b"`, "select 2"}},
		{"MySQL identifier", dMySQL, "select `a;b`; select 2", []string{"select `a;b`", "select 2"}},
		{"line comment", dMySQL, "select 1 -- a;b\n; select 2", []string{"select 1 -- a;b", "select 2"}},
		{"MySQL hash comment", dMySQL, "select 1 # a;b\n; select 2", []string{"select 1 # a;b", "select 2"}},
		{"nested Postgres comment", dPostgres, "select 1 /* a /* ; */ ; */; select 2", []string{"select 1 /* a /* ; */ ; */", "select 2"}},
		{"dollar quotes", dPostgres, "do $x$ begin perform 1; end $x$; select 2", []string{"do $x$ begin perform 1; end $x$", "select 2"}},
		{"parentheses", dPostgres, "create rule r as on insert to t do also (select 1; select 2); select 3", []string{"create rule r as on insert to t do also (select 1; select 2)", "select 3"}},
		{"unterminated string stays together", dPostgres, "select 'a; select 2", []string{"select 'a; select 2"}},
		{"unterminated string after a statement", dPostgres, "select 1; 'a; b", []string{"select 1", "'a; b"}},
		{"unterminated identifier", dPostgres, `select 1; "a; b`, []string{"select 1", `"a; b`}},
		{"executable comment runs", dMySQL, "/*!40101 SET NAMES utf8 */; select 2", []string{"/*!40101 SET NAMES utf8 */", "select 2"}},
		{"MySQL procedure", dMySQL, "create procedure p() begin select 1; select 2; end; select 3", []string{"create procedure p() begin select 1; select 2; end", "select 3"}},
		{"MySQL definer", dMySQL, "create definer=a@b procedure p() begin select 1; end; select 3", []string{"create definer=a@b procedure p() begin select 1; end", "select 3"}},
		{"MySQL nested blocks", dMySQL,
			"create procedure p() begin if a then select 1; end if; while b do begin select 2; end; end while; case c when 1 then select 3; end case; set x = case when 1 then 2 end; end; select 4",
			[]string{"create procedure p() begin if a then select 1; end if; while b do begin select 2; end; end while; case c when 1 then select 3; end case; set x = case when 1 then 2 end; end", "select 4"}},
		{"MySQL trigger", dMySQL, "create trigger t before insert on x for each row begin set new.a = 1; set new.b = 2; end; select 1", []string{"create trigger t before insert on x for each row begin set new.a = 1; set new.b = 2; end", "select 1"}},
		{"Postgres BEGIN ATOMIC", dPostgres, "create function f() returns int language sql begin atomic select 1; select 2; end; select 3", []string{"create function f() returns int language sql begin atomic select 1; select 2; end", "select 3"}},
		{"BEGIN alone is a transaction", dPostgres, "begin; delete from t; end;", []string{"begin", "delete from t", "end"}},
		{"a table called event", dMySQL, "create table event (begin int); select 1", []string{"create table event (begin int)", "select 1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, s := range c.d.splitStatements(c.sql) {
				got = append(got, s.text)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestLabelIsOneLineWithoutLeadingComment(t *testing.T) {
	got := dPostgres.splitStatements("-- why\nselect a,\n  b\tfrom t; select 2")[0].label
	if got != "select a, b from t" {
		t.Fatalf("label = %q", got)
	}
}

// finishScript shows results as if a run of them had just ended.
func finishScript(m *model, results ...queryResult) {
	m.cancel = func() {}
	m.spawn = func(func() tea.Msg) tea.Cmd { return nil } // there is no server to reload from
	m.querySeq++
	m.setTab(resultsTab)
	m.finishQuery(queryDoneMsg{id: m.querySeq, results: results})
}

func TestResultsCanBeSwitched(t *testing.T) {
	m := offline(t, 120, 30)
	finishScript(m,
		queryResult{sql: "select * from users", headers: []string{"email"}, rows: [][]string{{"ann@x"}}},
		queryResult{sql: "select * from licenses", headers: []string{"seats"}, rows: [][]string{{"12"}, {"13"}}},
	)
	view := m.View()
	for _, want := range []string{"Constraints  #1 1 rows  #2 2 rows ", "ann@x", "select * from users"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in:\n%s", want, view)
		}
	}
	if strings.Contains(view, " Results ") {
		t.Fatalf("results listed apart from their tabs:\n%s", view)
	}
	press(m, "j", "]")
	view = m.View()
	if !strings.Contains(view, "seats") || strings.Contains(view, "ann@x") || !strings.Contains(view, "select * from licenses") {
		t.Fatalf("second result:\n%s", view)
	}
	if m.rowCursor != 0 {
		t.Fatalf("row cursor %d", m.rowCursor)
	}
	press(m, "]")
	if m.tab != 0 {
		t.Fatalf("did not wrap to the first tab: tab %d", m.tab)
	}
	press(m, "[")
	if m.tab != resultsTab || m.resultIdx != 1 {
		t.Fatalf("did not wrap back to the last result: tab %d, result %d", m.tab, m.resultIdx)
	}
	press(m, "[")
	if m.tab != resultsTab || m.resultIdx != 0 {
		t.Fatalf("did not step to the first result: tab %d, result %d", m.tab, m.resultIdx)
	}
	press(m, "[")
	if m.tab != 3 {
		t.Fatalf("did not step back to Constraints: tab %d", m.tab)
	}
	press(m, "]", "]", "1", "5")
	if m.tab != resultsTab || m.resultIdx != 1 {
		t.Fatalf("5 did not return to the selected result: tab %d, result %d", m.tab, m.resultIdx)
	}
}

func TestOneResultListsNoRow(t *testing.T) {
	m := offline(t, 120, 30)
	finishScript(m, queryResult{sql: "select 1", headers: []string{"n"}, rows: [][]string{{"1"}}})
	if s := m.View(); strings.Contains(s, "select 1") || strings.Contains(s, "#1") || !strings.Contains(s, " Results ") {
		t.Fatalf("view:\n%s", s)
	}
}

func TestFirstResultShown(t *testing.T) {
	ok := queryResult{sql: "begin", wrote: true}
	read := queryResult{sql: "select 1", headers: []string{"n"}, rows: [][]string{{"1"}}}
	bad := queryResult{sql: "nope", wrote: true, err: fmt.Errorf("syntax error")}
	for _, c := range []struct {
		name    string
		results []queryResult
		want    int
	}{
		{"the first grid", []queryResult{ok, read, read}, 1},
		{"the last when no grid", []queryResult{ok, ok, ok}, 2},
		{"the failure before any grid", []queryResult{read, bad, {sql: "commit", skipped: true}}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := offline(t, 120, 30)
			finishScript(m, c.results...)
			if m.resultIdx != c.want {
				t.Fatalf("selected %d", m.resultIdx)
			}
		})
	}
}

func TestFailureSaysWhatDidNotRun(t *testing.T) {
	m := offline(t, 120, 30)
	m.db.inTx = true
	finishScript(m,
		queryResult{sql: "begin", wrote: true},
		queryResult{sql: "nope", wrote: true, err: fmt.Errorf("syntax error")},
		queryResult{sql: "rollback", skipped: true},
	)
	for _, want := range []string{"Statement 2 of 3", "syntax error", "1 later statement(s) did not run", "transaction is still open"} {
		if !strings.Contains(m.resultMsg, want) {
			t.Fatalf("missing %q in %q", want, m.resultMsg)
		}
	}
	if !strings.Contains(m.viewTitle(), "transaction open") {
		t.Fatalf("title: %s", m.viewTitle())
	}
	press(m, "]")
	if !strings.Contains(m.View(), "Did not run, because statement 2 failed") {
		t.Fatalf("view:\n%s", m.View())
	}
}

func TestManyResultsKeepTheSelectedOneVisible(t *testing.T) {
	m := offline(t, 70, 18)
	var results []queryResult
	for i := range 40 {
		results = append(results, queryResult{sql: fmt.Sprintf("select %d", i), headers: []string{"n"}, rows: [][]string{{"1"}}})
	}
	finishScript(m, results...)
	for range len(results) {
		press(m, "]")
		if m.tab != resultsTab {
			press(m, "5")
		}
		label := fmt.Sprintf(" #%d 1 rows ", m.resultIdx+1)
		row := m.viewTabs(70 - sidebarWidth - 2)
		if !strings.Contains(row, label) {
			t.Fatalf("no %q in %q", label, row)
		}
		view := m.View()
		if lipgloss.Width(view) > 70 || lipgloss.Height(view) > 18 {
			t.Fatalf("does not fit at result %d:\n%s", m.resultIdx, view)
		}
	}
}

func TestResultRowLeavesRoomForRows(t *testing.T) {
	m := offline(t, 100, 24)
	rows := make([][]string, 100)
	for i := range rows {
		rows[i] = []string{fmt.Sprint(i)}
	}
	finishScript(m,
		queryResult{sql: "select 1", headers: []string{"n"}, rows: rows},
		queryResult{sql: "select 2", headers: []string{"n"}, rows: rows},
	)
	view := m.View()
	if h := lipgloss.Height(view); h != 24 {
		t.Fatalf("height %d:\n%s", h, view)
	}
	if !strings.Contains(view, "select 1") || !strings.Contains(view, "row(s) in") {
		t.Fatalf("the footer is cut off:\n%s", view)
	}
}

func TestConfirmSaysHowManyStatements(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "/")
	m.query.SetValue("start transaction; delete from users; rollback;")
	press(m, "ctrl+r")
	if m.screen != screenConfirm || !strings.Contains(m.View(), "Run these 3 statements") {
		t.Fatalf("screen %v:\n%s", m.screen, m.View())
	}
}

func TestOnlyACommentIsEmpty(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "/")
	m.query.SetValue("-- later")
	press(m, "ctrl+r")
	if m.screen != screenMain || m.running || m.flash != "Query is empty" {
		t.Fatalf("screen %v running %v flash %q", m.screen, m.running, m.flash)
	}
}

// startRun presses the keys up to the statements running, so a test can look before they end.
func startRun(t *testing.T, m *model, text string) (screen, tea.Cmd) {
	t.Helper()
	press(m, "/")
	m.query.SetValue(text)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	return m.screen, cmd
}

func testScripts(t *testing.T, sc serverCase, c connection, m *model) {
	begin := map[string]string{"Postgres": "BEGIN", "MySQL": "START TRANSACTION"}[sc.kind]
	names := func() string { return scalar(t, m, "SELECT COUNT(*) FROM cubby_script") }
	mustRun(t, m, "DROP TABLE IF EXISTS cubby_script", "CREATE TABLE cubby_script (id INT PRIMARY KEY, name VARCHAR(20))",
		"INSERT INTO cubby_script VALUES (1, 'ann'), (2, 'bob')")
	defer func() {
		runSQL(t, m, "ROLLBACK")
		mustRun(t, m, "DROP TABLE cubby_script")
	}()

	t.Run("reads run at once and each shows", func(t *testing.T) {
		if s, cmd := startRun(t, m, "SELECT name FROM cubby_script WHERE id = 1; SELECT id, name FROM cubby_script ORDER BY id;"); s != screenMain || cmd == nil {
			t.Fatalf("screen %v: %s", s, m.flash)
		} else {
			m.Update(cmd())
		}
		if len(m.results) != 2 || m.resultFailed {
			t.Fatalf("results %d: %s", len(m.results), m.resultMsg)
		}
		if got := m.resultGrid.rows; len(got) != 1 || got[0][0] != "ann" {
			t.Fatalf("first = %v", got)
		}
		press(m, "]")
		if got := m.resultGrid; len(got.rows) != 2 || got.headers[1] != "name" || got.rows[1][1] != "bob" {
			t.Fatalf("second = %+v", got)
		}
	})

	t.Run("a write among reads asks first", func(t *testing.T) {
		s, _ := startRun(t, m, "SELECT 1; DELETE FROM cubby_script")
		if s != screenConfirm {
			t.Fatalf("screen %v", s)
		}
		press(m, "esc")
		if names() != "2" {
			t.Fatal("deleted without confirmation")
		}
	})

	t.Run("delete then rollback in one run", func(t *testing.T) {
		tb := openNamed(t, m, "cubby_script")
		if len(tb.rows) != 2 {
			t.Fatalf("rows before: %d", len(tb.rows))
		}
		for _, script := range []string{
			begin + "; DELETE FROM cubby_script; ROLLBACK;",
			strings.ToLower(begin) + ";\ndelete from cubby_script;\nrollback",
		} {
			runSQL(t, m, script)
			if m.resultFailed || m.failed || len(m.results) != 3 {
				t.Fatalf("%d results: %s %s", len(m.results), m.resultMsg, m.flash)
			}
			if !strings.Contains(m.results[1].msg, "2 row(s) affected") {
				t.Fatalf("delete: %s", m.results[1].msg)
			}
			if !strings.HasPrefix(m.results[0].msg, "OK in") || !strings.HasPrefix(m.results[2].msg, "OK in") {
				t.Fatalf("transaction statements: %+v", m.results)
			}
			if m.db.inTransaction() {
				t.Fatal("still in a transaction")
			}
			if names() != "2" {
				t.Fatal("the delete stayed")
			}
			// The grid reloaded after the run, inside no transaction.
			if len(m.table().rows) != 2 {
				t.Fatalf("grid rows: %d", len(m.table().rows))
			}
		}
	})

	t.Run("delete then select then rollback shows the delete inside", func(t *testing.T) {
		runSQL(t, m, begin+"; DELETE FROM cubby_script WHERE id = 1; SELECT COUNT(*) FROM cubby_script; ROLLBACK")
		if m.resultFailed || m.resultIdx != 2 || m.resultGrid.rows[0][0] != "1" {
			t.Fatalf("selected %d, %+v, %s", m.resultIdx, m.resultGrid, m.resultMsg)
		}
		if names() != "2" {
			t.Fatal("the delete stayed")
		}
	})

	t.Run("delete then commit keeps it", func(t *testing.T) {
		mustRun(t, m, begin+"; DELETE FROM cubby_script WHERE id = 2; COMMIT")
		if m.db.inTransaction() || names() != "1" {
			t.Fatalf("in tx %v, %s rows", m.db.inTransaction(), names())
		}
		mustRun(t, m, "INSERT INTO cubby_script VALUES (2, 'bob')")
	})

	t.Run("a transaction stays open across runs", func(t *testing.T) {
		mustRun(t, m, begin+"; DELETE FROM cubby_script")
		if !m.db.inTransaction() || !strings.Contains(m.viewTitle(), "transaction open") {
			t.Fatalf("in tx %v, title %s", m.db.inTransaction(), m.viewTitle())
		}
		if names() != "0" {
			t.Fatal("the delete is not visible in its transaction")
		}
		mustRun(t, m, "ROLLBACK")
		if strings.Contains(m.viewTitle(), "transaction open") || names() != "2" {
			t.Fatalf("title %s, %s rows", m.viewTitle(), names())
		}
	})

	t.Run("a failure stops the run, so COMMIT does not run", func(t *testing.T) {
		runSQL(t, m, begin+"; DELETE FROM cubby_script WHERE id = 1; SELECT * FROM cubby_nope; COMMIT; DELETE FROM cubby_script")
		if len(m.results) != 5 || m.resultIdx != 2 || !m.resultFailed {
			t.Fatalf("%d results, selected %d: %s", len(m.results), m.resultIdx, m.resultMsg)
		}
		for _, want := range []string{"Statement 3 of 5", "cubby_nope", "2 later statement(s) did not run", "transaction is still open"} {
			if !strings.Contains(m.resultMsg, want) {
				t.Fatalf("missing %q in %q", want, m.resultMsg)
			}
		}
		if m.failed {
			t.Fatalf("flash %q", m.flash)
		}
		if m.results[3].short != "not run" || m.results[4].short != "not run" {
			t.Fatalf("results %+v", m.results)
		}
		if !m.db.inTransaction() || !strings.Contains(m.viewTitle(), "transaction open") {
			t.Fatal("the open transaction is not shown")
		}
		mustRun(t, m, "ROLLBACK")
		if m.db.inTransaction() || names() != "2" {
			t.Fatalf("in tx %v, %s rows", m.db.inTransaction(), names())
		}
	})

	t.Run("outside a transaction, statements before a failure stay", func(t *testing.T) {
		runSQL(t, m, "INSERT INTO cubby_script VALUES (3, 'cy'); SELECT * FROM cubby_nope; DELETE FROM cubby_script")
		if !m.resultFailed || names() != "3" {
			t.Fatalf("failed %v, %s rows", m.resultFailed, names())
		}
		mustRun(t, m, "DELETE FROM cubby_script WHERE id = 3")
	})

	t.Run("a capped result cannot let a later statement escape the transaction", func(t *testing.T) {
		runSQL(t, m, begin+"; DELETE FROM cubby_script WHERE id = 1; "+sc.longQuery+"; DELETE FROM cubby_script WHERE id = 2; COMMIT")
		// Stopping the rows may end the session. The rest must then fail, not autocommit.
		if m.db.inTransaction() {
			runSQL(t, m, "ROLLBACK")
		}
		if got := names(); got != "2" {
			t.Fatalf("%s rows left: the deletes applied outside the transaction", got)
		}
		if !m.resultFailed || !strings.Contains(m.resultMsg, "connection was lost") {
			t.Fatalf("failed %v: %s", m.resultFailed, m.resultMsg)
		}
		mustRun(t, m, "SELECT 1")
	})

	t.Run("a capped result does not stop reads after it", func(t *testing.T) {
		fresh := connected(t, c)
		defer fresh.db.Close()
		runSQL(t, fresh, sc.longQuery+"; SELECT 42")
		if fresh.resultFailed || len(fresh.results) != 2 {
			t.Fatalf("%d results: %s", len(fresh.results), fresh.resultMsg)
		}
		if len(fresh.resultGrid.rows) != maxRows {
			t.Fatalf("first has %d rows", len(fresh.resultGrid.rows))
		}
		press(fresh, "]")
		if fresh.resultGrid.rows[0][0] != "42" {
			t.Fatalf("second = %+v", fresh.resultGrid)
		}
	})

	t.Run("esc stops the run and the rest does not run", func(t *testing.T) {
		s, cmd := startRun(t, m, "SELECT 7; "+sc.slowQuery+"; DELETE FROM cubby_script")
		if s == screenConfirm {
			_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		}
		done := make(chan tea.Msg, 1)
		go func() { done <- cmd() }()
		time.Sleep(500 * time.Millisecond)
		press(m, "esc")
		select {
		case msg := <-done:
			m.Update(msg)
		case <-time.After(20 * time.Second):
			t.Fatal("did not stop")
		}
		if len(m.results) != 3 || m.results[0].grid.rows[0][0] != "7" || !m.results[1].failed || m.results[2].short != "not run" {
			t.Fatalf("results %+v", m.results)
		}
		if names() != "2" {
			t.Fatal("the statement after the cancelled one ran")
		}
		mustRun(t, m, "SELECT 1")
	})

	t.Run("a routine body stays whole", func(t *testing.T) {
		create := map[string]string{
			"MySQL":    "CREATE PROCEDURE cubby_p() BEGIN DECLARE n INT; SET n = 1; IF n = 1 THEN SELECT n; END IF; END; CALL cubby_p()",
			"Postgres": "CREATE PROCEDURE cubby_p() LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT 2; END; CALL cubby_p()",
		}[sc.kind]
		mustRun(t, m, "DROP PROCEDURE IF EXISTS cubby_p")
		defer mustRun(t, m, "DROP PROCEDURE cubby_p")
		runSQL(t, m, create)
		if m.resultFailed || len(m.results) != 2 {
			t.Fatalf("%d results: %s", len(m.results), m.resultMsg)
		}
	})

	if sc.kind == "Postgres" {
		t.Run("a failed Postgres transaction needs ROLLBACK, and COMMIT does not save", func(t *testing.T) {
			runSQL(t, m, "BEGIN; DELETE FROM cubby_script; SELECT * FROM cubby_nope")
			if m.failed {
				t.Fatalf("flash %q", m.flash)
			}
			runSQL(t, m, "SELECT 1")
			if !m.resultFailed || !strings.Contains(m.resultMsg, "aborted") {
				t.Fatalf("failed %v: %s", m.resultFailed, m.resultMsg)
			}
			mustRun(t, m, "COMMIT")
			if m.db.inTransaction() || names() != "2" {
				t.Fatalf("in tx %v, %s rows", m.db.inTransaction(), names())
			}
		})
	}
}

func TestScripts(t *testing.T) {
	for _, sc := range serverCases {
		t.Run(sc.kind, func(t *testing.T) {
			c := connectionFromEnv(t, sc)
			testScripts(t, sc, c, connected(t, c))
		})
	}
}
