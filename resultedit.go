package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func (m *model) updateSave(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen, m.saving = screenMain, nil
	case "enter":
		m.screen = screenMain
		return m, m.commitSave()
	}
	return m, nil
}

func (m *model) viewSave() string {
	var stmts []string
	for _, c := range m.saving.changes {
		stmts = append(stmts, c.preview)
	}
	limit := max(m.h-10, 1)
	width := max(m.w-10, 20)
	lines := []string{bold.Render(fmt.Sprintf("Save %d change(s) to %s?", len(stmts), m.saving.table.name)), ""}
	for i, s := range stmts {
		if i == limit {
			lines = append(lines, muted.Render(fmt.Sprintf("… and %d more", len(stmts)-limit)))
			break
		}
		lines = append(lines, highlightSQL(clip(cleanCell(s), width)))
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" commit      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cViolet)
}

// Editing on the Results tab. A result can change only when its statement reads one
// listed table, with no join, grouping or set operation, so that each row of the
// result is one row of the table. Its columns are matched to the table's by reading
// the select list, not by their names in the result: an alias or an expression that
// happens to carry a column's name must not be taken for that column.

// selectItem is one entry of a select list.
type selectItem struct {
	star   bool    // * or a qualified *
	quals  []token // what comes before the column or the *, such as a table or alias
	column *token  // a column shown as it is stored, or nil for anything the query computes
}

// tableSelect is a SELECT that reads one table.
type tableSelect struct {
	schema, table *token // schema is nil when the statement does not name one
	alias         *token
	items         []selectItem
}

// selectTailWords may follow the table of a tableSelect.
var selectTailWords = []string{"WHERE", "ORDER", "LIMIT", "OFFSET", "FETCH"}

// selectRefusedWords make the rows of a SELECT something other than rows of its table.
var selectRefusedWords = []string{"JOIN", "GROUP", "HAVING", "UNION", "INTERSECT", "EXCEPT", "WINDOW", "INTO", "FOR", "LOCK"}

// tableSelect reads text as a tableSelect, if it is one.
func (d dialect) tableSelect(text string) (tableSelect, bool) {
	var sel tableSelect
	toks, end, _ := d.lex(text)
	if end != endPlain {
		return sel, false
	}
	// Only the outermost tokens matter: what sits in parentheses stays inside its item
	// or condition.
	top := newScan(toks, len(toks), d).inScope(0, false)
	if len(top) == 0 || top[0].keyword() != "SELECT" {
		return sel, false
	}
	from := slices.IndexFunc(top, func(t token) bool { return t.keyword() == "FROM" })
	if from < 0 {
		return sel, false
	}
	list := top[1:from]
	if len(list) > 0 && list[0].keyword() == "ALL" {
		list = list[1:]
	}
	if len(list) == 0 || slices.Contains([]string{"DISTINCT", "DISTINCTROW"}, list[0].keyword()) {
		return sel, false
	}
	for part := range splitTokens(list, ",") {
		sel.items = append(sel.items, d.selectItem(part))
	}

	i := from + 1
	if i < len(top) && top[i].keyword() == "ONLY" && d == dPostgres {
		i++
	}
	var names []*token
	for i < len(top) && top[i].isName(d) {
		names = append(names, &top[i])
		i++
		if i+1 < len(top) && top[i].isPunct(".") && top[i+1].isName(d) {
			i++
			continue
		}
		break
	}
	switch len(names) {
	case 1:
		sel.table = names[0]
	case 2:
		sel.schema, sel.table = names[0], names[1]
	default:
		return sel, false
	}
	if i < len(top) && top[i].keyword() == "AS" {
		i++
		if i == len(top) || !top[i].isName(d) {
			return sel, false
		}
	}
	if i < len(top) && top[i].isName(d) {
		sel.alias = &top[i]
		i++
	}
	if i < len(top) && !slices.Contains(selectTailWords, top[i].keyword()) {
		return sel, false
	}
	for _, t := range top[i:] {
		if slices.Contains(selectRefusedWords, t.keyword()) {
			return sel, false
		}
	}
	return sel, true
}

// splitTokens yields the runs of toks between the punctuation sep.
func splitTokens(toks []token, sep string) func(func([]token) bool) {
	return func(yield func([]token) bool) {
		start := 0
		for i, t := range toks {
			if t.isPunct(sep) {
				if !yield(toks[start:i]) {
					return
				}
				start = i + 1
			}
		}
		yield(toks[start:])
	}
}

// isColumnWord reports a token that can name a column or an alias in a select list.
// A reserved word there means something else, such as CURRENT_DATE.
func (d dialect) isColumnWord(t token) bool {
	return t.kind == tokIdent || (t.kind == tokWord && !d.reserved()[t.keyword()])
}

// selectItem reads one entry of a select list: [qualifier.]* or
// [qualifier.]column [[AS] alias]. Anything else is computed by the query.
func (d dialect) selectItem(part []token) selectItem {
	var it selectItem
	i := 0
	for i+1 < len(part) && d.isColumnWord(part[i]) && part[i+1].isPunct(".") {
		it.quals = append(it.quals, part[i])
		i += 2
	}
	if i == len(part)-1 && part[i].isPunct("*") {
		it.star = true
		return it
	}
	if i == len(part) || !d.isColumnWord(part[i]) {
		return selectItem{}
	}
	col := part[i]
	i++
	if i < len(part) && part[i].keyword() == "AS" {
		i++
	}
	if i < len(part) && d.isColumnWord(part[i]) {
		i++
	}
	if i != len(part) {
		return selectItem{}
	}
	it.column = &col
	return it
}

// sameName reports whether a name as written in SQL means the stored name. Postgres
// folds an unquoted name to lower case, and MySQL ignores case in column names.
func (d dialect) sameName(written token, stored string) bool {
	switch {
	case written.kind == tokIdent:
		return written.text == stored
	case d == dPostgres:
		return strings.ToLower(written.text) == stored
	}
	return strings.EqualFold(written.text, stored)
}

// storedName is the name that a name as written stands for, as sameName compares it.
func (d dialect) storedName(written token) string {
	if written.kind == tokWord && d == dPostgres {
		return strings.ToLower(written.text)
	}
	return written.text
}

// sourceTable finds the listed table that sel reads. Without a schema, it is the
// session's default schema's: another schema's table of that name would be a guess.
func (m *model) sourceTable(sel tableSelect) int {
	d := m.dialect()
	return slices.IndexFunc(m.tables, func(t *dbTable) bool {
		if !d.sameName(*sel.table, t.base) {
			return false
		}
		if sel.schema == nil {
			return !t.qualified
		}
		return d.sameName(*sel.schema, t.schema)
	})
}

// resultSource is where the rows of a result come from.
type resultSource struct {
	table *dbTable
	cols  []int // for each result column, the table column it shows, or -1
	pk    int   // the result column that shows the table's primary key, or -1
}

// source matches sel's items to the columns of t, its table, and to the headers of
// the result it returned. It fails when they disagree, as after the table changed.
func (sel tableSelect) source(t *dbTable, d dialect, headers []string) (*resultSource, bool) {
	ours := func(quals []token) bool {
		if len(quals) == 0 {
			return true
		}
		last := quals[len(quals)-1]
		if sel.alias != nil {
			if !d.sameName(last, d.storedName(*sel.alias)) {
				return false
			}
		} else if !d.sameName(last, t.base) {
			return false
		}
		return len(quals) == 1 || (len(quals) == 2 && d.sameName(quals[0], t.schema))
	}
	src := &resultSource{table: t, pk: -1}
	for _, it := range sel.items {
		switch {
		case it.star:
			if !ours(it.quals) {
				return nil, false
			}
			for c := range t.columns {
				src.cols = append(src.cols, c)
			}
		case it.column != nil && ours(it.quals):
			src.cols = append(src.cols, slices.IndexFunc(t.columns, func(c string) bool { return d.sameName(*it.column, c) }))
		default:
			src.cols = append(src.cols, -1)
		}
	}
	if len(src.cols) != len(headers) {
		return nil, false
	}
	// A * shows the columns under their own names: anything else means the table changed.
	for i, c := range src.cols {
		if c >= 0 && sel.itemAt(i, len(t.columns)).star && !strings.EqualFold(headers[i], t.columns[c]) {
			return nil, false
		}
		if c >= 0 && c == t.pk && src.pk < 0 {
			src.pk = i
		}
	}
	return src, true
}

// itemAt returns the item behind result column i, when each * stands for n columns.
func (sel tableSelect) itemAt(i, n int) selectItem {
	for _, it := range sel.items {
		width := 1
		if it.star {
			width = n
		}
		if i < width {
			return it
		}
		i -= width
	}
	return selectItem{}
}

// rowUndo is a result row as it was before a change.
type rowUndo struct {
	row   int
	cells []string
}

// editedRows counts the rows of r that differ from what the server returned.
func (r *scriptResult) editedRows() int {
	n := 0
	for i := range r.orig {
		if !slices.Equal(r.grid.rows[i], r.orig[i]) {
			n++
		}
	}
	return n
}

// setCell writes v into column c of row ri, and into each other column of the row
// that shows the same table column. The rows are shared with model.resultGrid, so
// they change in place.
func (r *scriptResult) setCell(src *resultSource, ri, c int, v string) {
	rows := r.grid.rows
	if r.orig == nil {
		r.orig = make([][]string, len(rows))
		for i, cells := range rows {
			r.orig[i] = slices.Clone(cells)
		}
	}
	r.undo = append(r.undo, rowUndo{ri, slices.Clone(rows[ri])})
	for j := range rows[ri] {
		if j == c || (src.cols[c] >= 0 && src.cols[j] == src.cols[c]) {
			rows[ri][j] = v
		}
	}
}

func (r *scriptResult) undoLast() bool {
	if len(r.undo) == 0 {
		return false
	}
	u := r.undo[len(r.undo)-1]
	r.undo = r.undo[:len(r.undo)-1]
	copy(r.grid.rows[u.row], u.cells)
	return true
}

// pending returns an UPDATE per edited row, and the rows they are for.
func (r *scriptResult) pending(src *resultSource) ([]change, []int) {
	var out []change
	var rowsOut []int
	for i := range r.orig {
		cells, orig := r.grid.rows[i], r.orig[i]
		var cols []int
		var values []string
		for c, v := range cells {
			if tc := src.cols[c]; v != orig[c] && tc >= 0 && !slices.Contains(cols, tc) {
				cols, values = append(cols, tc), append(values, v)
			}
		}
		if len(cols) > 0 {
			out = append(out, src.table.updateRow(cols, values, orig[src.pk]))
			rowsOut = append(rowsOut, i)
		}
	}
	return out, rowsOut
}

// shownResult is the result on screen, or nil.
func (m *model) shownResult() *scriptResult {
	if m.tab != resultsTab || m.resultIdx >= len(m.results) {
		return nil
	}
	return &m.results[m.resultIdx]
}

// knownSource is where the shown result's rows come from, if its table is read.
func (m *model) knownSource() *resultSource {
	r := m.shownResult()
	if r == nil {
		return nil
	}
	sel, ok := m.dialect().tableSelect(r.text)
	if !ok {
		return nil
	}
	i := m.sourceTable(sel)
	if i < 0 || !m.tables[i].loaded {
		return nil
	}
	src, _ := sel.source(m.tables[i], m.dialect(), r.grid.headers)
	return src
}

// withSource calls then with where the shown result's rows come from, reading that
// table first if it is not yet.
func (m *model) withSource(then func(*model, *resultSource) tea.Cmd) tea.Cmd {
	r := m.shownResult()
	if r == nil || len(r.grid.rows) == 0 {
		return nil
	}
	sel, ok := m.dialect().tableSelect(r.text)
	if !ok {
		m.flash = "These rows are not one table's: only a SELECT from one table, without joins or grouping, leads back to it"
		return nil
	}
	i := m.sourceTable(sel)
	if i < 0 {
		name := cleanCell(sel.table.text)
		if sel.schema != nil {
			name = cleanCell(sel.schema.text) + "." + name
		}
		m.flash, m.failed = name+" is not listed: open its schema, or name the schema in the query", true
		return nil
	}
	run, idx := m.querySeq, m.resultIdx
	return m.loadThen(i, func(m *model) tea.Cmd {
		// The table may have been read while other results came to the screen.
		if m.querySeq != run || m.resultIdx != idx || m.tab != resultsTab {
			return nil
		}
		src, ok := sel.source(m.tables[i], m.dialect(), m.results[idx].grid.headers)
		if !ok {
			m.flash, m.failed = "The result's columns no longer match "+m.tables[i].name+": run the query again", true
			return nil
		}
		return then(m, src)
	})
}

// editResultCell opens the edit box on the cursor's cell of the shown result.
func (m *model) editResultCell(src *resultSource) tea.Cmd {
	t := src.table
	pk := ""
	if t.pk >= 0 {
		pk = cleanCell(t.columns[t.pk])
	}
	switch {
	case t.pk < 0:
		m.flash = t.name + " is read-only: it has no single-column primary key"
	case src.pk < 0:
		m.flash = "Add " + pk + " to the query's columns to edit these rows: it says which row to change"
	case src.cols[m.colCursor] < 0:
		m.flash = cleanCell(m.resultGrid.headers[m.colCursor]) + " is computed by the query: only columns read as they are from " + t.name + " can change"
	default:
		m.editing = true
		m.cell.SetValue(m.resultGrid.rows[m.rowCursor][m.colCursor])
		m.cellStart = m.cell.Value()
		m.cell.CursorEnd()
		return m.cell.Focus()
	}
	return nil
}

// askSaveResult shows what saving the shown result's edits would run.
func (m *model) askSaveResult(src *resultSource) tea.Cmd {
	r := m.shownResult()
	changes, rows := r.pending(src)
	switch {
	case len(changes) == 0:
		m.flash = "Nothing to save"
	case len(src.table.pending()) > 0:
		m.flash, m.failed = "Save or undo the pending changes to "+src.table.name+" on the Data tab first", true
	default:
		m.saving = &saveJob{table: src.table, changes: changes, result: m.resultIdx, run: m.querySeq, src: src, rows: rows}
		m.screen = screenSave
	}
	return nil
}

// saveJob is what the save modal commits.
type saveJob struct {
	table   *dbTable
	changes []change
	result  int // the result whose edits these are, or -1 for the Data tab
	run     int // the querySeq of that result
	src     *resultSource
	rows    []int // the result rows changed
}

// rereadRows reads each saved row of a result again by its primary key, as the server
// stored it, in the columns the result shows. A row not found is left out.
func rereadRows(ctx context.Context, db *session, job *saveJob, cells [][]string) map[int][]string {
	t, src := job.table, job.src
	out := map[int][]string{}
	for _, ri := range job.rows {
		found, err := readMatching(ctx, db, t, []int{t.pk}, []string{cells[ri][src.pk]})
		if err != nil || found == nil {
			continue
		}
		fresh := slices.Clone(cells[ri])
		for c, tc := range src.cols {
			if tc >= 0 {
				fresh[c] = found[tc]
			}
		}
		out[ri] = fresh
	}
	return out
}

// saved shows a result's rows as they were stored, with nothing left pending.
func (m *model) saved(job *saveJob, fresh map[int][]string) {
	if m.querySeq != job.run || job.result >= len(m.results) {
		return
	}
	r := &m.results[job.result]
	for ri, cells := range fresh {
		copy(r.grid.rows[ri], cells)
	}
	r.orig, r.undo = nil, nil
}

// resultPending reports whether any result of the last run has unsaved edits.
func (m *model) resultPending() bool {
	return slices.ContainsFunc(m.results, func(r scriptResult) bool { return r.editedRows() > 0 })
}

// startSave opens the save modal for the shown tab's pending changes.
func (m *model) startSave() tea.Cmd {
	if m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return nil
	}
	// Saving commits, which would also commit what the user left open.
	if m.db != nil && m.db.inTransaction() {
		m.flash, m.failed = "A transaction is open: run COMMIT or ROLLBACK before saving grid changes", true
		return nil
	}
	if m.tab == resultsTab {
		if r := m.shownResult(); r == nil || r.editedRows() == 0 {
			m.flash = "Nothing to save"
			return nil
		}
		if m.refuseReadOnly() {
			return nil
		}
		return m.withSource((*model).askSaveResult)
	}
	t := m.table()
	changes := t.pending()
	if len(changes) == 0 {
		m.flash = "Nothing to save"
		return nil
	}
	m.saving = &saveJob{table: t, changes: changes, result: -1}
	m.screen = screenSave
	return nil
}

// commitSave runs the save modal's changes, then reads the table again.
func (m *model) commitSave() tea.Cmd {
	job, db := m.saving, m.db
	m.saving = nil
	t := job.table
	var cells [][]string
	if job.result >= 0 {
		cells = m.results[job.result].grid.rows
	}
	return m.begin("Saving", 60*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		if err := applyChanges(ctx, db, job.changes); err != nil {
			return func(m *model) tea.Cmd {
				m.flash, m.failed = "Nothing saved: "+oneLine(err), true
				return nil
			}
		}
		var fresh map[int][]string
		if job.result >= 0 {
			fresh = rereadRows(ctx, db, job, cells)
		}
		reloaded, err := loadTable(ctx, db, t)
		return func(m *model) tea.Cmd {
			if job.result >= 0 {
				m.saved(job, fresh)
			}
			if err != nil {
				// The stored rows no longer match what is pending, so drop the edits.
				t.loaded, t.rows, t.undo = false, nil, nil
				m.clamp()
				m.flash, m.failed = "Saved, but could not reload: "+oneLine(err), true
				return nil
			}
			*t = *reloaded
			m.clamp()
			m.flash = fmt.Sprintf("Saved %d change(s)", len(job.changes))
			return nil
		}
	})
}
