package tui

import (
	"strings"
	"testing"

	"cubby/internal/db"
)

func TestRowsWithoutColumnsDoNotCrashTheGrid(t *testing.T) {
	m := offline(t, 120, 30)
	m.cancel = func() {}
	m.querySeq = 7
	m.setTab(resultsTab)
	m.finishQuery(queryDoneMsg{id: 7, results: []db.QueryResult{{Headers: []string{}, Rows: [][]string{{}, {}}}}})
	if s := m.View(); !strings.Contains(s, "2 row(s)") {
		t.Fatalf("view:\n%s", s)
	}
}

func TestServerTextCannotReachTheTerminal(t *testing.T) {
	const bad = "x\x1b[31m\ny"
	m := offline(t, 120, 30)
	m.resultGrid = db.Grid{Headers: []string{bad}, Rows: [][]string{{"1"}}}
	m.setTab(resultsTab)
	if s := m.viewGrid(); strings.Contains(s, "\x1b[31m\n") || strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("header reached the terminal: %q", s)
	}
	tb := m.table()
	tb.Columns = []string{bad, "v"}
	tb.PK = 0
	tb.Rows = []db.Row{{Cells: []string{bad, "new"}, Orig: []string{bad, "old"}}}
	m.setTab(0)
	if s := m.viewGrid(); strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("primary key reached the terminal: %q", s)
	}
	press(m, "ctrl+s")
	if m.screen != screenSave {
		t.Fatalf("save did not open: %s", m.flash)
	}
	if s := m.viewSave(); strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("preview reached the terminal: %q", s)
	}
}

func TestGridCannotBeEditedWhileAQueryRuns(t *testing.T) {
	m := offline(t, 120, 30)
	tb := m.table()
	m.setTab(0)
	m.focus = focusGrid
	rows := len(tb.Rows)
	m.running, m.cancel = true, func() {}
	for _, key := range []string{"e", "n", "x"} {
		press(m, key)
		if m.editing || len(tb.Rows) != rows || m.hasPending() {
			t.Fatalf("%s changed the grid: editing=%v rows=%d", key, m.editing, len(tb.Rows))
		}
		if !strings.Contains(m.flash, "query is running") {
			t.Fatalf("%s: flash %q", key, m.flash)
		}
	}
}
