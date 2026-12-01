package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

// copyFormat is a way of writing rows to the clipboard.
type copyFormat int

const (
	copyText copyFormat = iota
	copyTable
	copySQL
	copyCell
)

// copyChoices describes each format in the copy modal, in the order it lists them.
var copyChoices = []struct {
	format      copyFormat
	key, name   string
	description string
}{
	{copyText, "r", "Raw text", "values only, tab-separated"},
	{copyTable, "t", "Table", "aligned, with headers"},
	{copySQL, "s", "SQL insert", "multi-row INSERT, split at the server's limit"},
	{copyCell, "c", "Cell value", "the value under the cursor, as is"},
}

// placeholderTable stands in for the target of an INSERT made from a query's result,
// which need not come from one table.
const placeholderTable = "table_name"

// copyJob holds what the copy modal offers. It is a snapshot, because a query that ends
// while the modal is open can replace the grid.
type copyJob struct {
	headers []string
	rows    [][]string
	title   string
	note    string
	formats []copyFormat

	d         sqltext.Dialect
	db        *db.Session  // the server that says how long a statement can be
	table     string       // the target of an INSERT, ready for use in SQL
	types     []string     // each column's type, or nil when unknown
	generated map[int]bool // columns an INSERT leaves out

	column, cell string // the cursor's column and value, offered when no row is marked
}

// copiedMsg says how writing to the clipboard ended.
type copiedMsg struct {
	done string
	err  error
}

func rowCount(n int) string {
	if n == 1 {
		return "1 row"
	}
	return fmt.Sprintf("%d rows", n)
}

// shownGrid is the grid on a tab other than Data, whose rows hold their own marks.
func (m *model) shownGrid() *db.Grid {
	if m.tab == resultsTab {
		return &m.resultGrid
	}
	return &m.table().Meta[m.tab-1]
}

func (m *model) isMarked(i int) bool {
	if m.tab == 0 {
		return m.table().Rows[i].Marked
	}
	return m.shownGrid().Marks[i]
}

func (m *model) setMarked(i int, on bool) {
	if m.tab == 0 {
		m.table().Rows[i].Marked = on
		return
	}
	g := m.shownGrid()
	if g.Marks == nil {
		g.Marks = map[int]bool{}
	}
	g.Marks[i] = on
}

// markedCount counts the marks among the n rows on screen.
func (m *model) markedCount(n int) int {
	count := 0
	for i := range n {
		if m.isMarked(i) {
			count++
		}
	}
	return count
}

// toggleAllMarks marks all n rows on screen, or clears them when all are marked.
func (m *model) toggleAllMarks(n int) {
	if n == 0 {
		return
	}
	if m.markedCount(n) == n {
		m.clearMarks(n)
		return
	}
	for i := range n {
		m.setMarked(i, true)
	}
	m.flash = "Marked " + rowCount(n)
}

func (m *model) clearMarks(n int) {
	if m.markedCount(n) == 0 {
		return
	}
	for i := range n {
		m.setMarked(i, false)
	}
	m.flash = "Cleared marks"
}

// startCopy opens the copy modal on the marked rows, or else on the cursor's row.
func (m *model) startCopy() {
	g := m.gridData()
	if len(g.Rows) == 0 {
		m.flash = "No rows to copy"
		return
	}
	var rows [][]string
	for i, r := range g.Rows {
		if m.isMarked(i) {
			rows = append(rows, slices.Clone(r))
		}
	}
	t := m.table()
	job := &copyJob{
		headers: g.Headers,
		formats: []copyFormat{copyText, copyTable},
		d:       m.dialect(),
		db:      m.db,
	}
	cursorRow := len(rows) == 0
	if cursorRow {
		rows = [][]string{slices.Clone(g.Rows[m.rowCursor])}
		job.column, job.cell = g.Headers[m.colCursor], g.Rows[m.rowCursor][m.colCursor]
	}
	job.rows = rows
	source := t.Name + " " + tabs[m.tab]
	switch m.tab {
	case 0:
		source = t.Name
		job.formats = append(job.formats, copySQL)
		job.types, job.generated = t.Types, t.Generated
		job.table = t.Dialect.Quote(t.Base)
		if t.Qualified {
			job.table = t.Ident()
		}
	case resultsTab:
		source = tabs[m.tab]
		job.formats = append(job.formats, copySQL)
		job.table, job.types = placeholderTable, g.Types
	}
	job.title = "Copy " + rowCount(len(rows)) + " from " + source
	if g.Capped && len(rows) == len(g.Rows) {
		job.note = fmt.Sprintf("Only the %s loaded here: more exist on the server", rowCount(len(rows)))
	}
	if cursorRow {
		job.formats = append(job.formats, copyCell)
	}
	m.copying = job
	m.copyPos = max(slices.Index(job.formats, m.copyFormat), 0)
	m.screen = screenCopy
}

func (m *model) updateCopy(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	job := m.copying
	key := msg.String()
	switch key {
	case "esc":
		m.screen, m.copying = screenMain, nil
	case "up", "k":
		m.copyPos = (m.copyPos + len(job.formats) - 1) % len(job.formats)
	case "down", "j":
		m.copyPos = (m.copyPos + 1) % len(job.formats)
	case "enter", "y":
		return m, m.copyAs(job.formats[m.copyPos])
	default:
		for _, c := range copyChoices {
			if c.key == key && slices.Contains(job.formats, c.format) {
				return m, m.copyAs(c.format)
			}
		}
	}
	return m, nil
}

// copyAs closes the modal and writes the rows to the clipboard. That starts another
// program and may ask the server for its limit, so it runs off the UI thread, which is
// why the job holds its own copy of the rows.
func (m *model) copyAs(f copyFormat) tea.Cmd {
	job, write, parent := m.copying, m.clipboard, m.asideCtx
	if f == copyCell {
		m.screen, m.copying, m.copyFormat = screenMain, nil, f
		return m.copyValue(job.column, job.cell)
	}
	done := "Copied " + rowCount(len(job.rows)) + " as " + strings.ToLower(copyChoices[f].name)
	m.screen, m.copying, m.copyFormat = screenMain, nil, f
	return m.spawn(func() tea.Msg {
		if f != copySQL {
			return copiedMsg{done, write(job.render(f))}
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		text, statements := job.renderInserts(db.MaxStatementBytes(ctx, job.db, job.d))
		if statements > 1 {
			done += fmt.Sprintf(" in %d statements", statements)
		}
		return copiedMsg{done, write(text)}
	})
}

func (j *copyJob) render(f copyFormat) string {
	if f == copyTable {
		return j.renderTable()
	}
	lines := make([]string, len(j.rows))
	for i, r := range j.rows {
		lines[i] = strings.Join(r, "\t")
	}
	return strings.Join(lines, "\n")
}

// renderTable writes a table that also works as Markdown. A value keeps to one line and
// its pipes are escaped, so that the columns stay in line.
func (j *copyJob) renderTable() string {
	clean := func(s string) string { return strings.ReplaceAll(sqltext.Printable(s), "|", `\|`) }
	widths := make([]int, len(j.headers))
	for c, h := range j.headers {
		widths[c] = max(lipgloss.Width(clean(h)), 3)
		for _, r := range j.rows {
			widths[c] = max(widths[c], lipgloss.Width(clean(r[c])))
		}
	}
	line := func(cell func(c int) string) string {
		parts := make([]string, len(widths))
		for c := range widths {
			parts[c] = cell(c)
		}
		return "| " + strings.Join(parts, " | ") + " |"
	}
	pad := func(s string, c int) string {
		return s + strings.Repeat(" ", widths[c]-lipgloss.Width(s))
	}
	lines := []string{
		line(func(c int) string { return pad(clean(j.headers[c]), c) }),
		line(func(c int) string { return strings.Repeat("-", widths[c]) }),
	}
	for _, r := range j.rows {
		lines = append(lines, line(func(c int) string { return pad(clean(r[c]), c) }))
	}
	return strings.Join(lines, "\n")
}

// renderInserts puts as many rows in one INSERT as fit in limit bytes, and starts another
// when the next would not fit. A row too long for the limit gets a statement of its own,
// for the server to refuse. It returns the text and how many statements it holds.
func (j *copyJob) renderInserts(limit int) (string, int) {
	var columns []string
	for c, h := range j.headers {
		if !j.generated[c] {
			columns = append(columns, j.d.Quote(h))
		}
	}
	head := fmt.Sprintf("INSERT INTO %s (%s) VALUES\n", j.table, strings.Join(columns, ", "))
	const between = len(",\n") // also the room for the closing semicolon and line break
	var out strings.Builder
	statements, size := 0, 0
	for _, r := range j.rows {
		values := make([]string, 0, len(columns))
		for c, v := range r {
			if j.generated[c] {
				continue
			}
			typ := ""
			if c < len(j.types) {
				typ = j.types[c]
			}
			values = append(values, j.d.Literal(v, typ))
		}
		tuple := "(" + strings.Join(values, ", ") + ")"
		switch {
		case statements == 0:
		case size+between+len(tuple)+1 <= limit:
			out.WriteString(",\n")
			out.WriteString(tuple)
			size += between + len(tuple)
			continue
		default:
			out.WriteString(";\n")
		}
		out.WriteString(head)
		out.WriteString(tuple)
		statements++
		size = len(head) + len(tuple)
	}
	out.WriteString(";")
	return out.String(), statements
}

func (m *model) viewCopy() string {
	job := m.copying
	width := max(m.w-10, 20)
	accent := lipgloss.NewStyle().Foreground(cCyan).Bold(true)
	lines := []string{bold.Render(clip(job.title, width)), ""}
	for i, f := range job.formats {
		c := copyChoices[f]
		text := fit(c.key, 3) + fit(c.name, 12) + c.description
		if i == m.copyPos {
			lines = append(lines, lipgloss.NewStyle().Foreground(cInk).Background(cViolet).Bold(true).Render(" "+text+" "))
			continue
		}
		lines = append(lines, " "+accent.Render(fit(c.key, 3))+fg.Render(fit(c.name, 12))+muted.Render(c.description))
	}
	notes := []string{job.note}
	if job.table == placeholderTable && job.formats[m.copyPos] == copySQL {
		notes = append(notes, "Replace "+placeholderTable+" with the target table")
	}
	lines = append(lines, "")
	for _, n := range notes {
		if n != "" {
			lines = append(lines, lipgloss.NewStyle().Foreground(cAmber).Render(clip(n, width)))
		}
	}
	if lines[len(lines)-1] != "" {
		lines = append(lines, "")
	}
	lines = append(lines,
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" copy      ")+
			accent.Render("↑ ↓")+muted.Render(" pick      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cCyan)
}
