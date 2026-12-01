package tui

import (
	"strings"
	"testing"
)

func TestFormatFloat(t *testing.T) {
	for v, want := range map[any]string{
		float64(1000000):     "1000000",
		float64(0):           "0",
		float64(1.5):         "1.5",
		float64(-0.25):       "-0.25",
		float32(0.1):         "0.1",
		float64(1e300):       "1e+300",
		float64(1.5e-9):      "1.5e-09",
		float64(123456789.5): "123456789.5",
	} {
		if got := formatValue(v); got != want {
			t.Errorf("%v: got %q, want %q", v, got, want)
		}
	}
}

func TestRowsWithoutColumnsDoNotCrashTheGrid(t *testing.T) {
	m := offline(t, 120, 30)
	m.cancel = func() {}
	m.querySeq = 7
	m.setTab(resultsTab)
	m.finishQuery(queryDoneMsg{id: 7, results: []queryResult{{headers: []string{}, rows: [][]string{{}, {}}}}})
	if s := m.View(); !strings.Contains(s, "2 row(s)") {
		t.Fatalf("view:\n%s", s)
	}
}

func TestServerTextCannotReachTheTerminal(t *testing.T) {
	const bad = "x\x1b[31m\ny"
	m := offline(t, 120, 30)
	m.resultGrid = grid{headers: []string{bad}, rows: [][]string{{"1"}}}
	m.setTab(resultsTab)
	if s := m.viewGrid(); strings.Contains(s, "\x1b[31m\n") || strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("header reached the terminal: %q", s)
	}
	tb := m.table()
	tb.columns = []string{bad, "v"}
	tb.pk = 0
	tb.rows = []row{{cells: []string{bad, "new"}, orig: []string{bad, "old"}}}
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
	rows := len(tb.rows)
	m.running, m.cancel = true, func() {}
	for _, key := range []string{"e", "n", "x"} {
		press(m, key)
		if m.editing || len(tb.rows) != rows || m.hasPending() {
			t.Fatalf("%s changed the grid: editing=%v rows=%d", key, m.editing, len(tb.rows))
		}
		if !strings.Contains(m.flash, "query is running") {
			t.Fatalf("%s: flash %q", key, m.flash)
		}
	}
}
