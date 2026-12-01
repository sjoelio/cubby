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

type queryDoneMsg struct {
	id      int
	results []db.QueryResult
}

// scriptResult is what one statement of a run left to show.
type scriptResult struct {
	grid   db.Grid
	msg    string
	failed bool
	short  string // a few words for the row that lists the results
	sql    string
	text   string     // the statement as run
	orig   [][]string // the rows as read, once one is edited: see setCell
	undo   []rowUndo
}

func (m *model) updateQuery(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	set := m.queryCompletions()
	items := set.Items
	switch msg.String() {
	case "esc":
		if len(items) > 0 {
			m.suggHidden = true
			return m, nil
		}
		m.focus = focusGrid
		m.suggSpace = false
		m.query.Blur()
		return m, nil
	case "ctrl+r", "f5":
		m.suggSpace = false
		return m, m.submitQuery()
	case "ctrl+l":
		m.toggleClearQuery()
		return m, m.fetchForCompletion()
	case "tab":
		if len(items) > 0 {
			cmd := m.acceptCompletion(set, items[m.suggIdx%len(items)])
			return m, tea.Batch(cmd, m.fetchForCompletion())
		}
		return m, nil
	case "ctrl+n", "down":
		if len(items) > 0 {
			m.suggIdx = (m.suggIdx + 1) % len(items)
			return m, nil
		}
	case "ctrl+p", "shift+tab", "up":
		if len(items) > 0 {
			m.suggIdx = (m.suggIdx + len(items) - 1) % len(items)
			return m, nil
		}
	}
	msg, absorbed := m.absorbAddedSpace(msg)
	m.suggIdx, m.suggHidden = 0, false
	if absorbed {
		return m, nil
	}
	var cmd tea.Cmd
	m.query, cmd = m.query.Update(msg)
	return m, tea.Batch(cmd, m.fetchForCompletion())
}

// toggleClearQuery empties the SQL box, however long its text. Pressed again on
// the empty box, it brings the text back, because one key removed all of it.
func (m *model) toggleClearQuery() {
	m.suggIdx, m.suggHidden, m.suggSpace = 0, false, false
	if text := m.query.Value(); text != "" {
		m.clearedQuery = text
		m.query.Reset()
		return
	}
	m.query.SetValue(m.clearedQuery)
	m.clearedQuery = ""
}

// submitQuery runs a read at once and asks for confirmation before a write.
func (m *model) submitQuery() tea.Cmd {
	m.flash, m.failed = "", false
	text := strings.TrimSpace(m.query.Value())
	stmts := m.dialect().SplitStatements(text)
	switch {
	case len(stmts) == 0:
		m.flash, m.failed = "Query is empty", true
		return nil
	case m.db == nil:
		m.flash, m.failed = "Not connected: in the sidebar, press n to add a connection, or enter on one", true
		return nil
	case m.running:
		m.flash, m.failed = "A query is already running", true
		return nil
	case m.resultPending():
		// The run replaces the results, and the edits with them.
		m.flash, m.failed = "Save or undo the edited result rows before running another query", true
		return nil
	case !slices.ContainsFunc(stmts, func(s sqltext.Statement) bool { return !m.dialect().IsReadOnly(s.Text) }):
		return m.startQuery(text)
	case m.refuseReadOnly():
		return nil
	case m.hasPending():
		// A write reloads the tables, which would discard unsaved grid edits.
		m.flash, m.failed = "Save or undo pending grid changes before running a write", true
		return nil
	}
	m.confirmSQL = text
	m.screen = screenConfirm
	return nil
}

func (m *model) startQuery(text string) tea.Cmd {
	m.focus = focusGrid
	m.query.Blur()
	m.setTab(resultsTab)
	m.querySeq++
	id := m.querySeq
	ctx, cancel := context.WithCancel(context.Background())
	m.running, m.cancelled, m.cancel = true, false, cancel
	sess, d := m.db, m.dialect()
	stmts := d.SplitStatements(text)
	return func() tea.Msg {
		return queryDoneMsg{id: id, results: db.ExecuteScript(ctx, sess, d, stmts)}
	}
}

func (m *model) finishQuery(msg queryDoneMsg) tea.Cmd {
	if msg.id != m.querySeq {
		return nil
	}
	m.cancel()
	m.running = false
	m.results = make([]scriptResult, len(msg.results))
	wrote, failedAt := false, -1
	for i, r := range msg.results {
		m.results[i] = m.describeResult(r)
		wrote = wrote || r.Wrote
		if r.Err != nil {
			failedAt = i
		}
	}
	inTx := m.db != nil && m.db.InTransaction()
	if failedAt >= 0 && len(m.results) > 1 {
		f := &m.results[failedAt]
		f.msg = fmt.Sprintf("Statement %d of %d: %s", failedAt+1, len(m.results), f.msg)
		if later := len(m.results) - failedAt - 1; later > 0 {
			f.msg += fmt.Sprintf(". %d later statement(s) did not run", later)
		}
		if inTx {
			f.msg += ". A transaction is still open: run COMMIT or ROLLBACK"
		}
		for i := failedAt + 1; i < len(m.results); i++ {
			m.results[i].msg = fmt.Sprintf("Did not run, because statement %d failed", failedAt+1)
		}
	}
	m.selectResult(m.firstResultToShow(failedAt))
	m.clamp()
	// A failed Postgres transaction refuses every read until it ends.
	if failedAt >= 0 && inTx && m.dialect() == sqltext.Postgres {
		return nil
	}
	// Reload after any write, even a failed one: a script may have partly applied.
	if wrote {
		return m.reloadSchema()
	}
	return nil
}

// describeResult turns what a statement returned into what the UI shows.
func (m *model) describeResult(r db.QueryResult) scriptResult {
	out := scriptResult{grid: db.Grid{Headers: r.Headers, Rows: r.Rows, Capped: r.Truncated, Types: r.Types}, failed: r.Err != nil, sql: r.SQL, text: r.Text}
	// Postgres allows SELECT FROM t, which has rows without columns: there is nothing to draw.
	if len(r.Headers) == 0 {
		out.grid.Rows = nil
	}
	took := r.Elapsed.Round(time.Microsecond)
	switch {
	case r.Skipped:
		out.short = "not run"
	case r.Err != nil && m.cancelled && m.dialect() == sqltext.MySQL:
		// The driver only closes the connection: MySQL finishes the statement anyway.
		out.msg, out.short = "Stopped waiting: the server may still finish this statement", "stopped"
	case r.Err != nil && m.cancelled:
		out.msg, out.short = "Query cancelled", "cancelled"
	case r.Err != nil:
		out.msg, out.short = oneLine(r.Err), "error"
	case r.Wrote && r.Headers == nil && m.dialect().IsTxControl(r.SQL):
		out.msg, out.short = fmt.Sprintf("OK in %s", took), "OK"
	case r.Wrote && r.Headers == nil:
		out.msg = fmt.Sprintf("OK: %d row(s) affected in %s", r.Affected, took)
		out.short = fmt.Sprintf("%d affected", r.Affected)
	case r.Truncated:
		out.msg = fmt.Sprintf("Showing first %d rows in %s: more rows exist", db.MaxRows, took)
		out.short = fmt.Sprintf("%d+ rows", db.MaxRows)
	default:
		out.msg = fmt.Sprintf("%d row(s) in %s", len(r.Rows), took)
		out.short = fmt.Sprintf("%d rows", len(r.Rows))
	}
	return out
}

// firstResultToShow picks the failure if any, else the first result with a grid, else
// the last: after a script of writes, that says how it ended.
func (m *model) firstResultToShow(failedAt int) int {
	if failedAt >= 0 {
		return failedAt
	}
	if i := slices.IndexFunc(m.results, func(r scriptResult) bool { return len(r.grid.Headers) > 0 }); i >= 0 {
		return i
	}
	return max(len(m.results)-1, 0)
}

func (m *model) selectResult(i int) {
	if i >= len(m.results) {
		return
	}
	r := m.results[i]
	m.resultIdx = i
	m.resultGrid, m.resultMsg, m.resultFailed = r.grid, r.msg, r.failed
}

// showsSeveralResults reports whether the selected tab is one of several results of a run.
func (m *model) showsSeveralResults() bool { return m.tab == resultsTab && len(m.results) > 1 }

func (m *model) updateConfirm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen, m.change = screenMain, nil
	case "enter":
		m.screen = screenMain
		if c := m.change; c != nil {
			m.change = nil
			return m, m.applySchemaChange(*c, m.confirmSQL)
		}
		return m, m.startQuery(m.confirmSQL)
	}
	return m, nil
}

func (m *model) queryHeight() int {
	if m.focus == focusQuery {
		return 8
	}
	return 3
}

func (m *model) viewQuery() string {
	width := m.w - sidebarWidth
	if m.focus == focusQuery {
		m.query.SetWidth(max(width-2, 10))
		return pane(m.viewQueryHeader()+"\n"+m.query.View(), width, m.queryHeight(), true)
	}
	text := strings.TrimSpace(m.query.Value())
	if text == "" {
		return pane(muted.Render("SQL  press / to type a query"), width, m.queryHeight(), false)
	}
	lines := strings.Split(text, "\n")
	first := lines[0]
	if len(lines) > 1 {
		first += " …"
	}
	return pane(muted.Render("SQL  ")+fg.Render(clip(first, max(width-8, 1))), width, m.queryHeight(), false)
}

func (m *model) viewConfirm() string {
	width := max(m.w-10, 20)
	limit := max(m.h-10, 1)
	// Text the app cannot read reliably needs confirmation too, so the title does not
	// claim the statement writes.
	title := "Run this statement?"
	if n := len(m.dialect().SplitStatements(m.confirmSQL)); n > 1 {
		title = fmt.Sprintf("Run these %d statements, in order?", n)
	}
	if m.change != nil {
		title = m.change.title
	}
	lines := []string{lipgloss.NewStyle().Foreground(cPink).Bold(true).Render(clip(title, width)), ""}
	stmt := strings.Split(m.confirmSQL, "\n")
	for i, l := range stmt {
		if i == limit {
			lines = append(lines, muted.Render(fmt.Sprintf("… and %d more lines", len(stmt)-limit)))
			break
		}
		// A schema's name comes from the server, so it could hold escape sequences.
		lines = append(lines, fg.Render(clip(sqltext.Printable(l), width)))
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" run      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cPink)
}
