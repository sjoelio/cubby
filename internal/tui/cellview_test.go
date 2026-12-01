package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"cubby/internal/db"
)

// longCell puts value in the name column of the first row of a small table, with the
// cursor on it.
func longCell(m *model, value string) {
	smallTable(m)
	m.table().Rows[0].Cells[1] = value
	m.table().Rows[0].Orig[1] = value
	press(m, "l")
}

func TestCellViewerShowsTheWholeValue(t *testing.T) {
	m := offline(t, 120, 30)
	value := strings.Repeat("abcdefghij", 30) + "END"
	longCell(m, value)
	if strings.Contains(m.View(), "END") {
		t.Fatal("the grid already showed the end of the value")
	}
	press(m, "v")
	view := m.View()
	if m.screen != screenCell || !strings.Contains(view, "END") || !strings.Contains(view, "303 characters") {
		t.Fatalf("screen=%d view:\n%s", m.screen, view)
	}
	press(m, "esc")
	if m.screen != screenMain || m.viewing != nil {
		t.Fatalf("esc left screen=%d", m.screen)
	}
}

func TestCellViewerCopiesTheValueAsIs(t *testing.T) {
	m := offline(t, 120, 30)
	value := "line one\nline\ttwo \x1b[31mred"
	longCell(m, value)
	got := captureClipboard(m)
	press(m, "v")
	view := m.View()
	if strings.Contains(view, "\x1b[31mred") || !strings.Contains(view, "line one") || !strings.Contains(view, "line    two") {
		t.Fatalf("view:\n%q", view)
	}
	press(m, "y")
	if m.screen != screenMain || *got != value || m.flash != "Copied the value of name" {
		t.Fatalf("screen=%d clipboard=%q flash=%q", m.screen, *got, m.flash)
	}
}

func TestCellViewerIndentsJSON(t *testing.T) {
	m := offline(t, 120, 30)
	longCell(m, `{"a":1,"b":[true,null]}`)
	press(m, "v")
	view := m.View()
	if !strings.Contains(view, "JSON, indented") || !strings.Contains(view, `  "b": [`) {
		t.Fatalf("view:\n%s", view)
	}

	// Text that only looks like JSON stays as it is.
	m = offline(t, 120, 30)
	longCell(m, "[not json")
	press(m, "v")
	if view := m.View(); strings.Contains(view, "JSON") || !strings.Contains(view, "[not json") {
		t.Fatalf("view:\n%s", view)
	}
}

func TestCellViewerScrolls(t *testing.T) {
	m := offline(t, 120, 30)
	var lines []string
	for i := range 100 {
		lines = append(lines, fmt.Sprintf("row %03d", i+1))
	}
	longCell(m, strings.Join(lines, "\n"))
	press(m, "v")
	_, height := m.cellViewSize()
	if view := m.View(); !strings.Contains(view, "row 001") || strings.Contains(view, "row 100") ||
		!strings.Contains(view, fmt.Sprintf("lines 1-%d of 100", height)) {
		t.Fatalf("view:\n%s", view)
	}
	press(m, "G")
	if view := m.View(); strings.Contains(view, "row 001") || !strings.Contains(view, "row 100") {
		t.Fatalf("view:\n%s", view)
	}
	// Scrolling stops at either end.
	press(m, "j", "g", "k")
	if m.viewing.top != 0 {
		t.Fatalf("top=%d", m.viewing.top)
	}
}

func TestCellViewerOnReadOnlyTabs(t *testing.T) {
	m := offline(t, 120, 30)
	m.resultGrid = db.Grid{Headers: []string{"n", "doc"}, Rows: [][]string{{"1", "hello"}}, Types: []string{"int4", "text"}}
	press(m, "5", "l", "v")
	if view := m.View(); m.screen != screenCell || !strings.Contains(view, "doc") || !strings.Contains(view, "row 1  ·  text  ·  5 characters") {
		t.Fatalf("screen=%d view:\n%s", m.screen, view)
	}
	press(m, "esc")

	m.resultGrid = db.Grid{}
	m.clamp()
	press(m, "v")
	if m.screen != screenMain || m.flash != "No value to view" {
		t.Fatalf("screen=%d flash=%q", m.screen, m.flash)
	}
}

func TestCopyCellValue(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	press(m, "j", "l", "y")
	if !strings.Contains(m.View(), "Cell value") {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "c")
	if m.screen != screenMain || *got != "Bo|b" || m.flash != "Copied the value of name" {
		t.Fatalf("screen=%d clipboard=%q flash=%q", m.screen, *got, m.flash)
	}

	// With rows marked, the copy is about them, not the cursor.
	press(m, " ", "y")
	if strings.Contains(m.View(), "Cell value") {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "c")
	if m.screen != screenCopy {
		t.Fatal("c copied a cell while rows were marked")
	}
	// The format used last is not offered, so the first is selected.
	if m.copyPos != 0 {
		t.Fatalf("copyPos=%d", m.copyPos)
	}
}

func TestCursorCellIsHighlightedOnEveryTab(t *testing.T) {
	before := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(before) })
	highlight := lipgloss.NewStyle().Foreground(cInk).Background(cCellBg).Bold(true)

	m := offline(t, 120, 30)
	m.resultGrid = db.Grid{Headers: []string{"n", "doc"}, Rows: [][]string{{"1", "hello"}, {"2", "world"}}}
	for _, tab := range []string{"1", "2", "5"} {
		press(m, tab, "j", "l")
		g := m.gridData()
		// The cell is padded to its column's width, so look for its start.
		want := strings.TrimSuffix(highlight.Render(g.Rows[m.rowCursor][m.colCursor]), "\x1b[0m")
		if view := m.View(); !strings.Contains(view, want) {
			t.Errorf("tab %s: the cell at row %d, column %d is not highlighted", tab, m.rowCursor, m.colCursor)
		}
	}
}
