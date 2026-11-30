// cubby is a terminal database client for MySQL and Postgres.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/atotto/clipboard"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Theme.
var (
	cFg     = lipgloss.Color("#C0CAF5")
	cMuted  = lipgloss.Color("#565F89")
	cBorder = lipgloss.Color("#3B4261")
	cViolet = lipgloss.Color("#BB9AF7")
	cCyan   = lipgloss.Color("#7DCFFF")
	cBlue   = lipgloss.Color("#7AA2F7")
	cGreen  = lipgloss.Color("#9ECE6A")
	cAmber  = lipgloss.Color("#E0AF68")
	cPink   = lipgloss.Color("#F7768E")
	cRowBg  = lipgloss.Color("#292E42")
	cCellBg = lipgloss.Color("#7AA2F7")
	cMarkBg = lipgloss.Color("#283457")
	cInk    = lipgloss.Color("#16161E")

	fg    = lipgloss.NewStyle().Foreground(cFg)
	muted = lipgloss.NewStyle().Foreground(cMuted)
	bold  = lipgloss.NewStyle().Foreground(cViolet).Bold(true)
)

var (
	numberRe = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
)

type focusArea int

const (
	focusSidebar focusArea = iota
	focusGrid
	focusQuery
	focusSearch
)

type screen int

const (
	screenMain screen = iota
	screenSave
	screenConn
	screenConfirm
	screenSchemaName
	screenCopy
	screenCell
)

var tabs = []string{"Data", "Structure", "Indexes", "Constraints", "Results"}

const resultsTab = 4

type row struct {
	cells   []string
	orig    []string // nil for a row that is not saved yet
	deleted bool
	marked  bool // chosen for copying
}

func (r row) isNew() bool { return r.orig == nil }

func (r row) isEdited() bool {
	if r.isNew() || r.deleted {
		return false
	}
	for i := range r.cells {
		if r.cells[i] != r.orig[i] {
			return true
		}
	}
	return false
}

type grid struct {
	headers []string
	rows    [][]string
	capped  bool         // more rows exist than were loaded
	types   []string     // each column's type on the Results tab, or nil when unknown
	marks   map[int]bool // rows chosen for copying, except on the Data tab: see row.marked
}

// scriptResult is what one statement of a run left to show.
type scriptResult struct {
	grid   grid
	msg    string
	failed bool
	short  string // a few words for the row that lists the results
	sql    string
	text   string     // the statement as run
	orig   [][]string // the rows as read, once one is edited: see setCell
	undo   []rowUndo
}

type dbTable struct {
	d         dialect
	schema    string
	base      string // the table's name in its schema
	name      string // what the UI shows: base, or schema.base outside the default schema
	qualified bool   // outside the session's default schema
	loaded    bool   // columns, rows and meta have been read
	loadErr   string
	columns   []string
	pk        int // -1 unless the table has a single-column primary key
	rows      []row
	capped    bool // more rows exist than were loaded
	undo      [][]row
	meta      [3]grid      // Structure, Indexes, Constraints
	notCopied map[int]bool // columns a duplicated row leaves empty: see loadMeta
	types     []string     // each column's type, as columnsSQL names it
	generated map[int]bool // columns the server computes and refuses a value for

	listedColumns []string // read for completion, before the table is opened
	columnsAsked  bool     // listedColumns was requested, whether or not that worked

	foreignKeys []foreignKey // from or to this table, read for completion
	keysAsked   bool         // foreignKeys was requested, whether or not that worked
}

// ident is the table's quoted name for use in SQL.
func (t *dbTable) ident() string {
	return t.d.quote(t.schema) + "." + t.d.quote(t.base)
}

// snapshot records the current rows so the next change can be undone.
func (t *dbTable) snapshot() {
	cp := make([]row, len(t.rows))
	for i, r := range t.rows {
		cp[i] = r
		cp[i].cells = append([]string(nil), r.cells...)
	}
	t.undo = append(t.undo, cp)
}

// duplicateRow puts an unsaved copy below row i and returns the columns it left empty.
// A NULL cell is left out of the insert, so the server fills in the primary key.
func (t *dbTable) duplicateRow(i int) []string {
	cells := slices.Clone(t.rows[i].cells)
	var empty []string
	for c := range cells {
		if c == t.pk || t.notCopied[c] {
			cells[c] = "NULL"
			empty = append(empty, cleanCell(t.columns[c]))
		}
	}
	t.rows = slices.Insert(t.rows, i+1, row{cells: cells})
	return empty
}

func (t *dbTable) undoLast() bool {
	if len(t.undo) == 0 {
		return false
	}
	t.rows = t.undo[len(t.undo)-1]
	t.undo = t.undo[:len(t.undo)-1]
	return true
}

func (t *dbTable) counts() (edits, inserts, deletes int) {
	for _, r := range t.rows {
		switch {
		case r.isNew():
			inserts++
		case r.deleted:
			deletes++
		case r.isEdited():
			edits++
		}
	}
	return
}

func sqlValue(s string) string {
	if s == "NULL" || s == "true" || s == "false" || numberRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// change is one pending edit: parameterized SQL to execute and text to preview.
type change struct {
	sql     string
	args    []any
	preview string
}

func sqlArg(v string) any {
	if v == "NULL" {
		return nil
	}
	return v
}

func (t *dbTable) pending() []change {
	var out []change
	table := t.ident()
	for _, r := range t.rows {
		switch {
		case r.isNew():
			var cols, quoted, marks, vals []string
			var args []any
			for i, c := range r.cells {
				if c != "NULL" {
					cols = append(cols, t.columns[i])
					quoted = append(quoted, t.d.quote(t.columns[i]))
					marks = append(marks, t.d.placeholder(len(args)+1))
					vals = append(vals, sqlValue(c))
					args = append(args, c)
				}
			}
			if len(cols) == 0 {
				out = append(out, change{
					sql:     t.d.insertDefaults(table),
					preview: fmt.Sprintf("INSERT INTO %s DEFAULT VALUES;", t.name),
				})
				continue
			}
			out = append(out, change{
				sql: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table,
					strings.Join(quoted, ", "), strings.Join(marks, ", ")),
				args: args,
				preview: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);",
					t.name, strings.Join(cols, ", "), strings.Join(vals, ", ")),
			})
		case r.deleted:
			pk := r.orig[t.pk]
			out = append(out, change{
				sql:     fmt.Sprintf("DELETE FROM %s WHERE %s = %s", table, t.d.quote(t.columns[t.pk]), t.d.placeholder(1)),
				args:    []any{pk},
				preview: fmt.Sprintf("DELETE FROM %s WHERE %s = %s;", t.name, t.columns[t.pk], sqlValue(pk)),
			})
		case r.isEdited():
			var cols []int
			var values []string
			for i, c := range r.cells {
				if c != r.orig[i] {
					cols, values = append(cols, i), append(values, c)
				}
			}
			out = append(out, t.updateRow(cols, values, r.orig[t.pk]))
		}
	}
	return out
}

// updateRow is the change that sets columns cols to values in the row whose primary
// key is pk.
func (t *dbTable) updateRow(cols []int, values []string, pk string) change {
	var sets, previews []string
	var args []any
	for i, c := range cols {
		sets = append(sets, t.d.quote(t.columns[c])+" = "+t.d.placeholder(len(args)+1))
		previews = append(previews, t.columns[c]+" = "+sqlValue(values[i]))
		args = append(args, sqlArg(values[i]))
	}
	return change{
		sql: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s", t.ident(),
			strings.Join(sets, ", "), t.d.quote(t.columns[t.pk]), t.d.placeholder(len(args)+1)),
		args: append(args, pk),
		preview: fmt.Sprintf("UPDATE %s SET %s WHERE %s = %s;", t.name,
			strings.Join(previews, ", "), t.columns[t.pk], sqlValue(pk)),
	}
}

func (t *dbTable) pendingSQL() []string {
	var out []string
	for _, c := range t.pending() {
		out = append(out, c.preview)
	}
	return out
}

// schemaChange is a change to a schema, on its way through the name box and the
// confirmation.
type schemaChange struct {
	from, to                 string // from is empty for a new schema, to for a dropped one
	title, doing, done, fail string // what the UI says at each step
}

type connection struct {
	name, kind, host, port, user, database string
	password, options                      string // the password is saved in the keychain: see store.go
	ssh                                    string // ssh destination to tunnel through, if any
	readOnly                               bool   // the server and the UI refuse writes
	connected                              bool
	db                                     *session // open once connected
	opened                                 *session // on the database opened in the sidebar, if any
}

// session is what the connection's statements run on: the database opened in the
// sidebar, if any, or else the one it connected to.
func (c connection) session() *session {
	if c.opened != nil {
		return c.opened
	}
	return c.db
}

// close ends the connection's sessions.
func (c connection) close() {
	if c.opened != nil {
		c.opened.Close()
	}
	if c.db != nil {
		c.db.Close()
	}
}

// sideItem is one sidebar row: a connection when schema and table are both -1.
type sideItem struct {
	conn   int
	schema int // index into model.schemas for a schema row, else -1
	table  int // index into model.tables for a table row, else -1
}

func (it sideItem) isConn() bool { return it.schema < 0 && it.table < 0 }

var (
	connTypes  = []string{"MySQL", "Postgres"}
	connPorts  = []string{"3306", "5432"}
	formLabels = []string{"Name", "Host", "Port", "User", "Password", "Database", "Options", "SSH"}
)

const (
	inName = iota
	inHost
	inPort
	inUser
	inPass
	inDB
	inOpts
	inSSH
)

const (
	formTypePos     = 1
	formReadOnlyPos = 9
)

type model struct {
	w, h   int
	screen screen
	focus  focusArea

	conns      []connection
	connsPath  string                 // the file that keeps conns; empty means they are not saved
	secrets    map[string]string      // the passwords that the keychain holds, by secretKey
	joins      map[string]joinHistory // the joins last accepted, by connection name
	joinsPath  string                 // the file that keeps joins; empty means they are not saved
	activeConn int                    // -1 until a connection opens
	browsing   bool                   // the session has no default schema, so schemas are listed
	databases  bool                   // what browsing lists are the server's databases, not schemas
	schemas    []string               // only while browsing
	schema     string                 // the schema whose tables are listed while browsing, if any
	tables     []*dbTable
	search     textinput.Model // filters the tables in the sidebar
	sideCursor int
	// sideFolded hides the rows under the active connection, without closing it.
	sideFolded bool
	tableIdx   int
	tab        int
	rowCursor  int
	colCursor  int

	editing bool
	cell    textinput.Model
	query   textarea.Model
	flash   string
	failed  bool

	cellStart string // the edit box's text before any typing

	suggIdx    int  // selected completion in the SQL box
	suggHidden bool // completions dismissed until the next key
	suggSpace  bool // the last accepted keyword brought a space, not yet typed over

	clearedQuery string // what ctrl+l last removed from the SQL box, until restored

	asideCtx    context.Context // ends the reads beside the session when the app quits
	asideCancel context.CancelFunc

	db           *session
	running      bool
	cancelled    bool
	cancel       context.CancelFunc
	querySeq     int
	confirmSQL   string
	change       *schemaChange // what confirmSQL does, when it comes from a schema row
	schemaName   textinput.Model
	resultGrid   grid // the selected result, in these three fields
	resultMsg    string
	resultFailed bool
	results      []scriptResult // one per statement of the last run
	resultIdx    int

	copying    *copyJob   // what the copy modal is about, while it is open
	copyPos    int        // the selected line of the copy modal
	copyFormat copyFormat // the last format used, which the modal selects first
	clipboard  func(string) error
	viewing    *cellView // what the cell viewer shows, while it is open

	saving *saveJob // what the save modal commits, while it is open

	jumps []jumpPos // where each followed foreign key was, the last one last

	busy       string // the background operation in progress, if any
	busyCancel context.CancelFunc
	spawn      func(func() tea.Msg) tea.Cmd // how background work is started

	form     []textinput.Model
	formPos  int
	formType int
	formMsg  string
	formOK   bool

	formReadOnly bool
	formEdit     int // the connection being edited, or -1 for a new one
}

func newInput(prompt string) textinput.Model {
	ti := textinput.New()
	ti.Prompt = prompt
	ti.Cursor.Style = lipgloss.NewStyle().Foreground(cPink)
	ti.TextStyle = fg
	return ti
}

func newSearchInput() textinput.Model {
	ti := newInput(searchPrompt)
	ti.PromptStyle = muted
	ti.Width = sidebarWidth - 2 - len(searchPrompt) - 1 // borders, then the cursor
	return ti
}

func newModel() *model {
	q := textarea.New()
	q.Prompt = ""
	q.Placeholder = "Type SQL here"
	q.CharLimit = 0
	q.SetHeight(5)
	q.FocusedStyle.Text = fg
	q.FocusedStyle.CursorLine = lipgloss.NewStyle()
	q.FocusedStyle.LineNumber = muted
	q.FocusedStyle.CursorLineNumber = lipgloss.NewStyle().Foreground(cCyan)

	asideCtx, asideCancel := context.WithCancel(context.Background())
	return &model{
		focus:       focusSidebar,
		activeConn:  -1,
		cell:        newInput(""),
		search:      newSearchInput(),
		query:       q,
		flash:       "No connections yet: press n to add one",
		resultMsg:   "No query yet. Press / to type one, then ctrl+enter to run it.",
		spawn:       func(work func() tea.Msg) tea.Cmd { return work },
		clipboard:   clipboard.WriteAll,
		asideCtx:    asideCtx,
		asideCancel: asideCancel,
	}
}

// readOnly reports whether the active connection refuses writes.
func (m *model) readOnly() bool {
	return m.activeConn >= 0 && m.conns[m.activeConn].readOnly
}

// refuseReadOnly explains that the active connection refuses writes, if so.
func (m *model) refuseReadOnly() bool {
	if !m.readOnly() {
		return false
	}
	m.flash, m.failed = m.conns[m.activeConn].name+" is read-only", true
	return true
}

func (m *model) dialect() dialect {
	if m.activeConn < 0 {
		return dMySQL
	}
	return dialectFor(m.conns[m.activeConn].kind)
}

// opDoneMsg carries a finished background operation's effect on the model.
type opDoneMsg struct{ apply func(*model) tea.Cmd }

// begin runs work off the UI thread, because a server can take seconds to answer.
// One operation runs at a time: other keys wait, and esc cancels it. work must not
// touch the model; the function it returns does that once it is done.
func (m *model) begin(label string, timeout time.Duration, work func(context.Context) func(*model) tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	m.busy, m.busyCancel = label, cancel
	return m.spawn(func() tea.Msg {
		defer cancel()
		return opDoneMsg{work(ctx)}
	})
}

func oneLine(err error) string { return cleanCell(err.Error()) }

// connect opens connection i and makes it the active one.
func (m *model) connect(i int) tea.Cmd {
	c := m.conns[i]
	d := dialectFor(c.kind)
	current, schema := "", ""
	if i == m.activeConn {
		current, schema = m.table().name, m.schema
	} else if c.opened != nil {
		schema = c.opened.database
	} else if c.db != nil {
		schema = c.db.selectedSchema()
	}
	return m.begin("Connecting to "+c.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		base, opened := c.db, false
		fail := func(err error) func(*model) tea.Cmd {
			if opened {
				base.Close()
			}
			return func(m *model) tea.Cmd {
				m.conns[i].connected = false
				m.flash, m.failed = "Could not connect to "+c.name+": "+oneLine(err), true
				return nil
			}
		}
		if base == nil {
			var err error
			if base, err = openConnection(c); err != nil {
				return fail(err)
			}
			opened = true
		}
		// Statements run on the database opened in the sidebar, which lists the others
		// too. If it cannot be reached, perhaps because it was dropped, it is closed, so
		// that the connection stays usable.
		db := base
		var lost error
		if c.opened != nil {
			if lost = c.opened.PingContext(ctx); lost == nil {
				db = c.opened
			} else {
				schema, current = "", ""
			}
		}
		if db == base {
			if err := base.PingContext(ctx); err != nil {
				return fail(err)
			}
		}
		cat, err := loadCatalog(ctx, db, d, schema, current)
		if err != nil {
			return fail(err)
		}
		return func(m *model) tea.Cmd {
			m.conns[i].db, m.conns[i].connected = base, true
			if lost != nil {
				c.opened.Close()
				m.conns[i].opened, m.jumps = nil, nil
			}
			if i != m.activeConn {
				m.activeConn = i
				m.clearResults()
				m.jumps = nil
			}
			m.db = db
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.sideFolded = false
			m.selectConnRow(i)
			m.flash, m.failed = fmt.Sprintf("Connected to %s: %d table(s)", c.name, len(cat.tables)), false
			if cat.browsing && cat.schema == "" {
				m.flash = fmt.Sprintf("Connected to %s: %d %s(s)", c.name, len(cat.schemas), m.listed())
			}
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			if lost != nil {
				m.flash, m.failed = fmt.Sprintf("Connected to %s, but closed %s: %s", c.name, cleanCell(c.opened.database), oneLine(lost)), true
			}
			return nil
		}
	})
}

func (m *model) clearResults() {
	m.resultGrid, m.results, m.resultIdx = grid{}, nil, 0
	m.resultMsg, m.resultFailed = "No query yet. Press / to type one, then ctrl+enter to run it.", false
}

// leaveConnection returns the model to no active connection, as the app starts.
func (m *model) leaveConnection() {
	m.activeConn, m.db, m.jumps, m.sideFolded = -1, nil, nil, false
	m.setCatalog(catalog{})
	m.clearResults()
	m.setTab(0)
	m.search.SetValue("")
}

func (m *model) setCatalog(c catalog) {
	m.browsing, m.databases, m.schemas, m.schema = c.browsing, c.databases, c.schemas, c.schema
	m.tables, m.tableIdx = c.tables, c.idx
}

func (m *model) selectConnRow(conn int) {
	for i, it := range m.sideItems() {
		if it.conn == conn && it.isConn() {
			m.sideCursor = i
		}
	}
}

func (m *model) selectSchemaRow(schema int) {
	for i, it := range m.sideItems() {
		if it.schema == schema {
			m.sideCursor = i
		}
	}
}

// openSchema makes a schema the default for queries and lists its tables under its
// row, closing any other schema.
func (m *model) openSchema(schema string) tea.Cmd {
	db, d := m.db, m.dialect()
	return m.begin("Loading "+cleanCell(schema), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		if err := db.selectSchema(ctx, d, schema); err != nil {
			return func(m *model) tea.Cmd {
				m.flash, m.failed = "Could not use "+cleanCell(schema)+": "+oneLine(err), true
				return nil
			}
		}
		cat, err := loadCatalog(ctx, db, d, schema, "")
		return func(m *model) tea.Cmd {
			if err != nil {
				// The schema is in use now, so the old one's tables must not stay listed.
				m.schema, m.tables, m.tableIdx = "", nil, 0
				m.search.SetValue("")
				m.setTab(0)
				m.selectSchemaRow(slices.Index(m.schemas, schema))
				m.flash, m.failed = "Could not read "+cleanCell(schema)+": "+oneLine(err), true
				return nil
			}
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.schemas, cat.schema))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", cleanCell(schema), len(cat.tables)), false
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			return nil
		}
	})
}

// openDatabase opens a session on a database listed in the sidebar, for queries too,
// and lists its tables under its row. It closes the database open before, with its
// tables. If the new one fails, the old one stays open.
func (m *model) openDatabase(name string) tea.Cmd {
	i, c, d := m.activeConn, m.conns[m.activeConn], m.dialect()
	return m.begin("Opening "+cleanCell(name), 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		db, err := openDatabase(c, name)
		var cat catalog
		if err == nil {
			if err = db.PingContext(ctx); err == nil {
				cat, err = loadCatalog(ctx, db, d, name, "")
			}
			if err == nil && cat.schema == "" {
				err = errors.New("the server no longer lists it")
			}
			if err != nil {
				db.Close()
			}
		}
		return func(m *model) tea.Cmd {
			if err != nil {
				m.flash, m.failed = "Could not open "+cleanCell(name)+": "+oneLine(err), true
				return nil
			}
			if old := m.conns[i].opened; old != nil {
				old.Close()
			}
			m.conns[i].opened, m.db = db, db
			// Jumps name tables of the database left behind.
			m.jumps = nil
			m.setCatalog(cat)
			m.setTab(0)
			m.search.SetValue("")
			m.selectSchemaRow(slices.Index(cat.schemas, name))
			m.flash, m.failed = fmt.Sprintf("%s: %d table(s)", cleanCell(name), len(cat.tables)), false
			if t := m.table(); t.loadErr != "" {
				m.flash, m.failed = "Could not read "+t.name+": "+cleanCell(t.loadErr), true
			}
			return nil
		}
	})
}

// closeDatabase ends the session of the database opened in the sidebar, so that
// statements run where the connection itself is again.
func (m *model) closeDatabase() {
	c := &m.conns[m.activeConn]
	if c.opened != nil {
		c.opened.Close()
		c.opened = nil
	}
	m.db, m.jumps = c.db, nil
}

// reloadSchema rereads the table list and the selected table after a write.
func (m *model) reloadSchema() tea.Cmd {
	db, d, current, schema := m.db, m.dialect(), m.table().name, m.schema
	return m.begin("Reloading tables", 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		cat, err := loadCatalog(ctx, db, d, schema, current)
		return func(m *model) tea.Cmd {
			if err != nil {
				m.flash, m.failed = "Could not reload tables: "+oneLine(err), true
				return nil
			}
			m.setCatalog(cat)
			m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
			m.clamp()
			return nil
		}
	})
}

// openTable reads the selected table, leaving the other tables as they are.
func (m *model) openTable() tea.Cmd {
	t, db := m.table(), m.db
	return m.begin("Loading "+t.name, 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
		fresh, err := loadTable(ctx, db, t)
		return func(m *model) tea.Cmd {
			if err != nil {
				t.loadErr = oneLine(err)
				m.flash, m.failed = "Could not read "+t.name+": "+t.loadErr, true
				return nil
			}
			*t = *fresh
			m.clamp()
			return nil
		}
	})
}

// closeAll stops running work and closes every open connection.
func (m *model) closeAll() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.busyCancel != nil {
		m.busyCancel()
	}
	m.asideCancel()
	for _, c := range m.conns {
		c.close()
	}
}

func (m *model) hasPending() bool {
	for _, t := range m.tables {
		if len(t.pending()) > 0 {
			return true
		}
	}
	return m.resultPending()
}

var (
	noTables   = &dbTable{name: "(no tables)", columns: []string{"-"}, pk: -1, loaded: true}
	noSchema   = &dbTable{name: "(no schema open)", columns: []string{"-"}, pk: -1, loaded: true}
	noDatabase = &dbTable{name: "(no database open)", columns: []string{"-"}, pk: -1, loaded: true}
)

// listed names what the sidebar lists under the connection while browsing.
func (m *model) listed() string {
	if m.databases {
		return "database"
	}
	return "schema"
}

// nothingOpen reports that the sidebar lists schemas or databases and none is open.
func (m *model) nothingOpen() bool { return m.browsing && m.schema == "" }

func (m *model) table() *dbTable {
	if m.nothingOpen() {
		if m.databases {
			return noDatabase
		}
		return noSchema
	}
	if m.tableIdx >= len(m.tables) {
		return noTables
	}
	return m.tables[m.tableIdx]
}

func (m *model) sideItems() []sideItem {
	var items []sideItem
	for c := range m.conns {
		items = append(items, sideItem{c, -1, -1})
		if c != m.activeConn || m.sideFolded {
			continue
		}
		if !m.browsing {
			items = append(items, m.tableItems(c)...)
			continue
		}
		for s, name := range m.schemas {
			items = append(items, sideItem{c, s, -1})
			if name == m.schema {
				items = append(items, m.tableItems(c)...)
			}
		}
	}
	return items
}

// tableItems returns a row for each table that matches the search.
func (m *model) tableItems(conn int) []sideItem {
	var items []sideItem
	needle := strings.ToLower(strings.TrimSpace(m.search.Value()))
	for t, table := range m.tables {
		if strings.Contains(strings.ToLower(m.sideName(table)), needle) {
			items = append(items, sideItem{conn, -1, t})
		}
	}
	return items
}

// sideName is a table's name in the sidebar. While browsing schemas, the schema row
// above it already says which schema it is in. A database row does not.
func (m *model) sideName(t *dbTable) string {
	if m.browsing && !m.databases {
		return cleanCell(t.base)
	}
	return t.name
}

func (m *model) Init() tea.Cmd { return nil }

// cmdEnterCSI is how Bubble Tea prints the sequence ESC [ 13 ; 9 u, which is
// Cmd+Enter in CSI u encoding. Bubble Tea v1 has no key for it and delivers it as
// an unexported message type, so the printed form is the only way to recognize it.
// The terminal must be set to send the sequence: Ghostty keeps Cmd+Enter for
// fullscreen unless the config says keybind = super+enter=csi:13;9u.
const cmdEnterCSI = "?CSI[49 51 59 57 117]?"

// Ctrl+Enter has no Bubble Tea key either. Terminals send it as ESC [ 13 ; 5 u or
// as ESC [ 27 ; 5 ; 13 ~, depending on the terminal and its settings. A terminal
// that sends a plain carriage return makes it look like Enter, so it cannot be
// recognized there: Ghostty can be told otherwise with
// keybind = ctrl+enter=csi:13;5u.
const (
	ctrlEnterCSIu  = "?CSI[49 51 59 53 117]?"
	ctrlEnterXterm = "?CSI[50 55 59 53 59 49 51 126]?"
)

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if s, ok := msg.(fmt.Stringer); ok {
		switch s.String() {
		case cmdEnterCSI, ctrlEnterCSIu, ctrlEnterXterm:
			msg = tea.KeyMsg{Type: tea.KeyF5}
		}
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		return m, nil
	case queryDoneMsg:
		return m, m.finishQuery(msg)
	case opDoneMsg:
		m.busy, m.busyCancel = "", nil
		return m, msg.apply(m)
	case foreignKeysMsg:
		m.applyForeignKeys(msg)
		return m, nil
	case columnsMsg:
		m.applyColumns(msg)
		return m, nil
	case copiedMsg:
		m.flash, m.failed = msg.done, false
		if msg.err != nil {
			m.flash, m.failed = "Could not copy: "+oneLine(msg.err), true
		}
		return m, nil
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		if m.busy != "" {
			if msg.String() == "esc" {
				m.busyCancel()
			}
			return m, nil
		}
		if m.running && msg.String() == "esc" && m.screen == screenMain && !m.editing {
			m.cancelled = true
			m.cancel()
			return m, nil
		}
		switch m.screen {
		case screenSave:
			return m.updateSave(msg)
		case screenConfirm:
			return m.updateConfirm(msg)
		case screenConn:
			return m.updateForm(msg)
		case screenSchemaName:
			return m.updateSchemaName(msg)
		case screenCopy:
			return m.updateCopy(msg)
		case screenCell:
			return m.updateCellView(msg)
		}
		switch {
		case m.editing:
			return m.updateCell(msg)
		case m.focus == focusQuery:
			return m.updateQuery(msg)
		case m.focus == focusSearch:
			return m.updateSearch(msg)
		}
		return m.updateMain(msg)
	}
	// Forward cursor blink messages to whichever input is active.
	var cmd tea.Cmd
	switch {
	case m.screen == screenConn:
		idx := m.formInput()
		if idx >= 0 {
			m.form[idx], cmd = m.form[idx].Update(msg)
		}
	case m.screen == screenSchemaName:
		m.schemaName, cmd = m.schemaName.Update(msg)
	case m.editing:
		m.cell, cmd = m.cell.Update(msg)
	case m.focus == focusQuery:
		m.query, cmd = m.query.Update(msg)
	case m.focus == focusSearch:
		m.search, cmd = m.search.Update(msg)
	}
	return m, cmd
}

func (m *model) updateMain(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.flash, m.failed = "", false
	key := msg.String()
	switch key {
	case "q":
		return m, tea.Quit
	case "tab":
		if m.focus == focusSidebar {
			m.focus = focusGrid
		} else {
			m.focus = focusSidebar
		}
		return m, nil
	case "/":
		m.focus = focusQuery
		m.suggIdx, m.suggHidden = 0, false
		return m, m.query.Focus()
	case "f":
		return m, m.startSearch()
	case "[":
		m.goToTab((m.tabPos() + m.tabCount() - 1) % m.tabCount())
		return m, nil
	case "]":
		m.goToTab((m.tabPos() + 1) % m.tabCount())
		return m, nil
	case "1", "2", "3", "4", "5":
		m.setTab(int(key[0] - '1'))
		return m, nil
	case "ctrl+s":
		return m, m.startSave()
	case "u":
		undone := false
		if r := m.shownResult(); r != nil {
			undone = r.undoLast()
		} else if m.tab != resultsTab {
			undone = m.table().undoLast()
		}
		if undone {
			m.clamp()
			m.flash = "Undid last change"
		} else {
			m.flash = "Nothing to undo"
		}
		return m, nil
	}
	if m.focus == focusSidebar {
		return m.updateSidebar(key)
	}
	return m.updateGrid(key)
}

func (m *model) updateSidebar(key string) (tea.Model, tea.Cmd) {
	if m.databases && m.onSchemaRow() && (key == "n" || key == "e" || key == "x") {
		m.flash, m.failed = "These are databases: create, rename or drop one with SQL", true
		return m, nil
	}
	if key == "n" {
		if m.onSchemaRow() {
			return m, m.newSchema()
		}
		return m, m.openForm()
	}
	items := m.sideItems()
	if len(items) == 0 {
		return m, nil
	}
	switch key {
	case "up", "k":
		if m.sideCursor > 0 {
			m.sideCursor--
		}
	case "down", "j":
		if m.sideCursor < len(items)-1 {
			m.sideCursor++
		}
	case "left", "h":
		// Go up a level: from a table or a closed schema to the row it sits under, and
		// close an open schema or the list under the active connection.
		it := items[m.sideCursor]
		switch {
		case it.schema >= 0 && m.schemas[it.schema] == m.schema:
			return m.updateSidebar("enter")
		case !it.isConn():
			for i := m.sideCursor - 1; i >= 0; i-- {
				if items[i].isConn() || it.table >= 0 && items[i].schema >= 0 {
					m.sideCursor = i
					break
				}
			}
		case it.conn == m.activeConn:
			m.sideFolded = true
		}
	case "right", "l":
		if it := items[m.sideCursor]; it.isConn() && it.conn == m.activeConn {
			m.sideFolded = false
		}
	case "enter":
		it := items[m.sideCursor]
		if it.isConn() {
			if m.refuseSwitch("reconnecting") {
				return m, nil
			}
			return m, m.connect(it.conn)
		}
		if it.schema >= 0 {
			action := "changing " + m.listed()
			if m.refuseSwitch(action) {
				return m, nil
			}
			name := m.schemas[it.schema]
			// On Postgres, a rollback would undo the change of schema, and closing the
			// session of a database would roll it back.
			if (name != m.schema || m.databases) && m.db != nil && m.db.inTransaction() {
				m.flash, m.failed = "A transaction is open: run COMMIT or ROLLBACK before "+action, true
				return m, nil
			}
			if name != m.schema {
				if m.databases {
					return m, m.openDatabase(name)
				}
				return m, m.openSchema(name)
			}
			if m.databases {
				m.closeDatabase()
			}
			m.schema, m.tables, m.tableIdx = "", nil, 0
			m.search.SetValue("")
			m.selectSchemaRow(it.schema)
			m.clamp()
			return m, nil
		}
		if !m.tables[it.table].loaded && m.running {
			m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
			return m, nil
		}
		m.tableIdx = it.table
		m.setTab(0)
		m.focus = focusGrid
		if !m.table().loaded {
			return m, m.openTable()
		}
	case "e":
		it := items[m.sideCursor]
		if it.schema >= 0 {
			return m, m.renameSchema(m.schemas[it.schema])
		}
		if it.isConn() {
			return m, m.editConnection(it.conn)
		}
	case "d":
		it := items[m.sideCursor]
		if !it.isConn() {
			m.flash = "Only connections and rows can be duplicated"
			return m, nil
		}
		m.duplicateConnection(it.conn)
	case "x":
		it := items[m.sideCursor]
		if it.schema >= 0 {
			m.dropSchema(m.schemas[it.schema])
			return m, nil
		}
		if !it.isConn() {
			return m, nil
		}
		c := m.conns[it.conn]
		if it.conn == m.activeConn {
			m.flash, m.failed = "Only an inactive connection can be removed", true
			return m, nil
		}
		c.close()
		m.conns = append(m.conns[:it.conn], m.conns[it.conn+1:]...)
		if it.conn < m.activeConn {
			m.activeConn--
		}
		m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
		note := m.persistConns()
		m.flash, m.failed = "Removed connection "+c.name+note, note != ""
	case "esc":
		m.clearSearch()
	}
	return m, nil
}

// duplicateConnection adds a copy of connection i's settings, without its session, at
// the end of the list: running work refers to connections by index.
func (m *model) duplicateConnection(i int) {
	c := m.conns[i]
	base := c.name + " copy"
	c.name, c.db, c.opened, c.connected = base, nil, nil, false
	for n := 2; slices.ContainsFunc(m.conns, func(o connection) bool { return o.name == c.name }); n++ {
		c.name = fmt.Sprintf("%s %d", base, n)
	}
	m.conns = append(m.conns, c)
	m.selectConnRow(len(m.conns) - 1)
	note := m.persistConns()
	m.flash, m.failed = "Added "+c.name+": press enter to connect"+note, note != ""
}

// refuseSwitch explains why the listed tables cannot be replaced yet, if so.
func (m *model) refuseSwitch(action string) bool {
	switch {
	case m.running:
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
	case m.hasPending():
		m.flash, m.failed = "Save or undo pending changes before "+action, true
	default:
		return false
	}
	return true
}

// onSchemaRow reports whether the sidebar's keys act on a schema.
func (m *model) onSchemaRow() bool {
	if m.focus != focusSidebar {
		return false
	}
	items := m.sideItems()
	return m.sideCursor < len(items) && items[m.sideCursor].schema >= 0
}

// refuseSchemaChange explains why no schema can change yet, if so.
func (m *model) refuseSchemaChange() bool {
	const action = "changing a schema"
	if m.refuseReadOnly() {
		return true
	}
	if m.refuseSwitch(action) {
		return true
	}
	// On MySQL the statement would commit the transaction, and on Postgres a rollback
	// would undo the statement.
	if m.db != nil && m.db.inTransaction() {
		m.flash, m.failed = "A transaction is open: run COMMIT or ROLLBACK before "+action, true
		return true
	}
	return false
}

func (m *model) newSchema() tea.Cmd {
	if m.refuseSchemaChange() {
		return nil
	}
	m.change = &schemaChange{}
	return m.askSchemaName("")
}

func (m *model) renameSchema(name string) tea.Cmd {
	if !m.dialect().canRenameSchema() {
		m.flash, m.failed = "MySQL has no statement to rename a schema", true
		return nil
	}
	if m.refuseSchemaChange() {
		return nil
	}
	m.change = &schemaChange{from: name}
	return m.askSchemaName(name)
}

// dropSchema asks first. The title says what happens to the tables, which differs by
// server: MySQL drops them with the schema, and Postgres refuses unless it is empty.
func (m *model) dropSchema(name string) {
	if m.refuseSchemaChange() {
		return
	}
	shown := cleanCell(name)
	title := "Drop schema " + shown + " and every table in it? This cannot be undone."
	if m.dialect() == dPostgres {
		title = "Drop schema " + shown + "? The server refuses if anything is still in it."
	}
	m.change = &schemaChange{
		from:  name,
		title: title,
		doing: "Dropping " + shown,
		done:  "Dropped schema " + shown,
		fail:  "Could not drop " + shown,
	}
	m.confirmSQL = m.dialect().dropSchemaSQL(name)
	m.screen = screenConfirm
}

func (m *model) askSchemaName(start string) tea.Cmd {
	m.schemaName = newInput("")
	m.schemaName.Width = 40
	m.schemaName.SetValue(start)
	m.schemaName.CursorEnd()
	m.formMsg = ""
	m.screen = screenSchemaName
	return m.schemaName.Focus()
}

func (m *model) updateSchemaName(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen, m.change = screenMain, nil
		return m, nil
	case "enter":
		name := strings.TrimSpace(m.schemaName.Value())
		c := m.change
		switch name {
		case "":
			m.formMsg = "Name is required"
			return m, nil
		case c.from:
			m.screen, m.change = screenMain, nil
			m.flash = "Name unchanged"
			return m, nil
		}
		c.to = name
		shown := cleanCell(name)
		if c.from == "" {
			c.title = "Create this schema?"
			c.doing = "Creating " + shown
			c.done = "Created schema " + shown
			c.fail = "Could not create " + shown
			m.confirmSQL = m.dialect().createSchemaSQL(name)
		} else {
			old := cleanCell(c.from)
			c.title = "Rename this schema?"
			c.doing = "Renaming " + old
			c.done = "Renamed schema " + old + " to " + shown
			c.fail = "Could not rename " + old
			m.confirmSQL = m.dialect().renameSchemaSQL(c.from, name)
		}
		m.schemaName.Blur()
		m.screen = screenConfirm
		return m, nil
	}
	m.formMsg = ""
	var cmd tea.Cmd
	m.schemaName, cmd = m.schemaName.Update(msg)
	return m, cmd
}

// applySchemaChange runs a confirmed change and rereads what the sidebar lists.
func (m *model) applySchemaChange(c schemaChange, stmt string) tea.Cmd {
	db, d, open, current := m.db, m.dialect(), m.schema, m.table().name
	changedOpen := c.from != "" && c.from == open
	next := open
	if changedOpen {
		next = c.to
	}
	// Dropping a schema takes as long as dropping everything in it.
	return m.begin(c.doing, 5*time.Minute, func(ctx context.Context) func(*model) tea.Cmd {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			text := c.fail + ": " + oneLine(err)
			if ctx.Err() != nil {
				text = "Stopped waiting: the server may still finish this statement"
			}
			return func(m *model) tea.Cmd {
				m.flash, m.failed = text, true
				return nil
			}
		}
		// The session still names the old schema, which no longer exists.
		var reselect error
		if c.from != "" && c.to != "" && db.selectedSchema() == c.from {
			reselect = db.selectSchema(ctx, d, c.to)
		}
		cat, err := loadCatalog(ctx, db, d, next, current)
		return func(m *model) tea.Cmd {
			m.flash, m.failed = c.done, false
			if err != nil {
				m.flash, m.failed = c.done+", but could not reload: "+oneLine(err), true
				// The old name no longer holds these tables.
				if changedOpen {
					m.schema, m.tables, m.tableIdx = "", nil, 0
				}
			} else {
				m.setCatalog(cat)
			}
			if reselect != nil {
				m.flash, m.failed = c.done+", but could not use it: "+oneLine(reselect), true
			}
			if changedOpen && m.schema == "" {
				m.search.SetValue("")
				m.setTab(0)
			}
			m.sideCursor = max(min(m.sideCursor, len(m.sideItems())-1), 0)
			// The server may store another name, such as a shortened one.
			if i := slices.Index(m.schemas, c.to); i >= 0 {
				m.selectSchemaRow(i)
			}
			m.clamp()
			return nil
		}
	})
}

func (m *model) startSearch() tea.Cmd {
	if len(m.tables) == 0 {
		m.flash = "No tables to search"
		if m.nothingOpen() {
			m.flash = "Open a " + m.listed() + " first: the search covers its tables"
		}
		return nil
	}
	m.focus = focusSearch
	m.sideFolded = false
	if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
		m.selectFirstTable()
	}
	return m.search.Focus()
}

func (m *model) updateSearch(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.flash, m.failed = "", false
	switch msg.String() {
	case "esc":
		m.clearSearch()
		m.focus = focusSidebar
		m.search.Blur()
		return m, nil
	case "up", "ctrl+p":
		m.moveToTable(-1)
		return m, nil
	case "down", "ctrl+n":
		m.moveToTable(1)
		return m, nil
	case "enter":
		if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
			m.flash = "No table matches"
			return m, nil
		}
		m.focus = focusSidebar
		m.search.Blur()
		return m.updateSidebar("enter")
	}
	before := m.search.Value()
	var cmd tea.Cmd
	m.search, cmd = m.search.Update(msg)
	if m.search.Value() != before {
		m.selectFirstTable()
		if items := m.sideItems(); m.sideCursor >= len(items) || items[m.sideCursor].table < 0 {
			m.flash = "No table matches"
		}
	}
	return m, cmd
}

// selectFirstTable moves the cursor to the first table the search shows, if any.
func (m *model) selectFirstTable() {
	items := m.sideItems()
	i := slices.IndexFunc(items, func(it sideItem) bool { return it.table >= 0 })
	if i < 0 {
		i = min(m.sideCursor, len(items)-1)
	}
	m.sideCursor = max(i, 0)
}

// moveToTable moves the cursor to the next or previous table the search shows.
func (m *model) moveToTable(delta int) {
	items := m.sideItems()
	for i := m.sideCursor + delta; i >= 0 && i < len(items); i += delta {
		if items[i].table >= 0 {
			m.sideCursor = i
			return
		}
	}
}

// clearSearch shows every table again, with the cursor still on the same row.
func (m *model) clearSearch() {
	items := m.sideItems()
	var at sideItem
	if m.sideCursor < len(items) {
		at = items[m.sideCursor]
	}
	m.search.SetValue("")
	m.sideCursor = max(slices.Index(m.sideItems(), at), 0)
}

func (m *model) updateGrid(key string) (tea.Model, tea.Cmd) {
	g := m.gridData()
	t := m.table()
	switch key {
	case "up", "k":
		m.rowCursor--
	case "down", "j":
		m.rowCursor++
	case "left", "h":
		m.colCursor--
	case "right", "l":
		m.colCursor++
	case "pgup":
		m.rowCursor -= m.visibleRows()
	case "pgdown":
		m.rowCursor += m.visibleRows()
	case "g":
		m.rowCursor = 0
	case "G":
		m.rowCursor = len(g.rows) - 1
	case "e", "enter":
		if m.tab == resultsTab {
			if m.running {
				m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
				return m, nil
			}
			if len(g.rows) == 0 || m.refuseReadOnly() {
				return m, nil
			}
			return m, m.withSource((*model).editResultCell)
		}
		if !m.canEdit() {
			return m, nil
		}
		if len(t.rows) == 0 {
			return m, nil
		}
		if t.rows[m.rowCursor].deleted {
			m.flash, m.failed = "Row is marked for deletion: press u to undo", true
			return m, nil
		}
		m.editing = true
		m.cell.SetValue(t.rows[m.rowCursor].cells[m.colCursor])
		m.cellStart = m.cell.Value()
		m.cell.CursorEnd()
		return m, m.cell.Focus()
	case "n", "d", "x":
		if m.tab == resultsTab && len(g.headers) > 0 {
			m.flash = "Rows of a result can be edited, not added or deleted: do that on the Data tab"
			return m, nil
		}
	}
	switch key {
	case "n":
		if !m.canEdit() {
			return m, nil
		}
		t.snapshot()
		cells := make([]string, len(t.columns))
		for i := range cells {
			cells[i] = "NULL"
		}
		t.rows = append(t.rows, row{cells: cells})
		m.rowCursor = len(t.rows) - 1
	case "d":
		if !m.canEdit() || len(t.rows) == 0 {
			return m, nil
		}
		if t.rows[m.rowCursor].deleted {
			m.flash, m.failed = "Row is marked for deletion: press u to undo", true
			return m, nil
		}
		t.snapshot()
		m.flash = "Duplicated row"
		if empty := t.duplicateRow(m.rowCursor); len(empty) > 0 {
			m.flash += " without " + strings.Join(empty, ", ")
		}
		m.rowCursor++
	case "x":
		if !m.canEdit() {
			return m, nil
		}
		if len(t.rows) == 0 || t.rows[m.rowCursor].deleted {
			return m, nil
		}
		t.snapshot()
		if t.rows[m.rowCursor].isNew() {
			t.rows = append(t.rows[:m.rowCursor], t.rows[m.rowCursor+1:]...)
		} else {
			t.rows[m.rowCursor].deleted = true
		}
	case " ":
		if len(g.rows) > 0 {
			m.setMarked(m.rowCursor, !m.isMarked(m.rowCursor))
			m.rowCursor++
		}
	case "a":
		m.toggleAllMarks(len(g.rows))
	case "esc":
		m.clearMarks(len(g.rows))
	case "y":
		m.startCopy()
	case "v":
		m.startCellView()
	case "o":
		return m, m.followKey()
	case "O":
		return m, m.jumpBack()
	}
	m.clamp()
	return m, nil
}

// canEdit reports whether the grid can change, and explains when it cannot.
func (m *model) canEdit() bool {
	// A write reloads the tables when it ends, which would discard the edit.
	if m.running {
		m.flash, m.failed = "A query is running: wait or press esc to cancel it", true
		return false
	}
	if m.tab != 0 {
		m.flash = tabs[m.tab] + " is read-only"
		return false
	}
	if m.nothingOpen() {
		m.flash = "No " + m.listed() + " open: press enter on one in the sidebar"
		return false
	}
	if !m.table().loaded {
		m.flash = m.table().name + " is not loaded: press enter on it in the sidebar"
		return false
	}
	if m.refuseReadOnly() {
		return false
	}
	if m.table().pk < 0 {
		m.flash = m.table().name + " is read-only: it has no single-column primary key"
		return false
	}
	return true
}

func (m *model) updateCell(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.editing = false
		m.cell.Blur()
		return m, nil
	case "enter":
		// The input flattens line breaks, so compare with what it showed: pressing
		// enter without typing must not rewrite the stored text.
		if v := m.cell.Value(); v != m.cellStart {
			if r := m.shownResult(); r != nil {
				if src := m.knownSource(); src != nil {
					r.setCell(src, m.rowCursor, m.colCursor, v)
				}
			} else {
				t := m.table()
				t.snapshot()
				t.rows[m.rowCursor].cells[m.colCursor] = v
			}
		}
		m.editing = false
		m.cell.Blur()
		return m, nil
	}
	var cmd tea.Cmd
	m.cell, cmd = m.cell.Update(msg)
	return m, cmd
}

func (m *model) updateQuery(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	set := m.queryCompletions()
	items := set.items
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
	stmts := m.dialect().splitStatements(text)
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
	case !slices.ContainsFunc(stmts, func(s statement) bool { return !m.dialect().isReadOnly(s.text) }):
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
	db, d := m.db, m.dialect()
	stmts := d.splitStatements(text)
	return func() tea.Msg {
		return queryDoneMsg{id: id, results: executeScript(ctx, db, d, stmts)}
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
		wrote = wrote || r.wrote
		if r.err != nil {
			failedAt = i
		}
	}
	inTx := m.db != nil && m.db.inTransaction()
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
	if failedAt >= 0 && inTx && m.dialect() == dPostgres {
		return nil
	}
	// Reload after any write, even a failed one: a script may have partly applied.
	if wrote {
		return m.reloadSchema()
	}
	return nil
}

// describeResult turns what a statement returned into what the UI shows.
func (m *model) describeResult(r queryResult) scriptResult {
	out := scriptResult{grid: grid{headers: r.headers, rows: r.rows, capped: r.truncated, types: r.types}, failed: r.err != nil, sql: r.sql, text: r.text}
	// Postgres allows SELECT FROM t, which has rows without columns: there is nothing to draw.
	if len(r.headers) == 0 {
		out.grid.rows = nil
	}
	took := r.elapsed.Round(time.Microsecond)
	switch {
	case r.skipped:
		out.short = "not run"
	case r.err != nil && m.cancelled && m.dialect() == dMySQL:
		// The driver only closes the connection: MySQL finishes the statement anyway.
		out.msg, out.short = "Stopped waiting: the server may still finish this statement", "stopped"
	case r.err != nil && m.cancelled:
		out.msg, out.short = "Query cancelled", "cancelled"
	case r.err != nil:
		out.msg, out.short = oneLine(r.err), "error"
	case r.wrote && r.headers == nil && m.dialect().isTxControl(r.sql):
		out.msg, out.short = fmt.Sprintf("OK in %s", took), "OK"
	case r.wrote && r.headers == nil:
		out.msg = fmt.Sprintf("OK: %d row(s) affected in %s", r.affected, took)
		out.short = fmt.Sprintf("%d affected", r.affected)
	case r.truncated:
		out.msg = fmt.Sprintf("Showing first %d rows in %s: more rows exist", maxRows, took)
		out.short = fmt.Sprintf("%d+ rows", maxRows)
	default:
		out.msg = fmt.Sprintf("%d row(s) in %s", len(r.rows), took)
		out.short = fmt.Sprintf("%d rows", len(r.rows))
	}
	return out
}

// firstResultToShow picks the failure if any, else the first result with a grid, else
// the last: after a script of writes, that says how it ended.
func (m *model) firstResultToShow(failedAt int) int {
	if failedAt >= 0 {
		return failedAt
	}
	if i := slices.IndexFunc(m.results, func(r scriptResult) bool { return len(r.grid.headers) > 0 }); i >= 0 {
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

// tabCount counts the tabs: the fixed ones, then one per result of the last run.
func (m *model) tabCount() int { return resultsTab + max(len(m.results), 1) }

// tabPos is the selected tab's place among all tabs, results included.
func (m *model) tabPos() int {
	if m.tab == resultsTab {
		return resultsTab + m.resultIdx
	}
	return m.tab
}

// goToTab selects the tab at place p among all tabs, results included.
func (m *model) goToTab(p int) {
	if p < resultsTab {
		m.setTab(p)
		return
	}
	m.selectResult(p - resultsTab)
	m.setTab(resultsTab)
}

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

func (m *model) openForm() tea.Cmd {
	m.form = make([]textinput.Model, len(formLabels))
	for i := range m.form {
		m.form[i] = newInput("")
		m.form[i].Width = 30
	}
	m.form[inPass].EchoMode = textinput.EchoPassword
	m.form[inPass].EchoCharacter = '•'
	m.form[inHost].SetValue("127.0.0.1")
	m.form[inPort].SetValue(connPorts[0])
	m.form[inOpts].Placeholder = "key=value&key=value"
	m.form[inSSH].Placeholder = "user@host or ssh config name"
	m.formType, m.formPos, m.formMsg, m.formOK = 0, 0, "", false
	m.formReadOnly, m.formEdit = false, -1
	m.screen = screenConn
	return m.form[inName].Focus()
}

// editConnection opens the form on connection i. Saving a change closes its session,
// so it refuses while that would lose unsaved work or an open transaction.
func (m *model) editConnection(i int) tea.Cmd {
	c := m.conns[i]
	if i == m.activeConn && m.refuseSwitch("editing the connection") {
		return nil
	}
	if db := c.session(); db != nil && db.inTransaction() {
		m.flash, m.failed = "A transaction is open on "+c.name+": run COMMIT or ROLLBACK first", true
		return nil
	}
	cmd := m.openForm()
	for input, value := range map[int]string{
		inName: c.name, inHost: c.host, inPort: c.port, inUser: c.user, inPass: c.password,
		inDB: c.database, inOpts: c.options, inSSH: c.ssh,
	} {
		m.form[input].SetValue(value)
	}
	m.formType = max(slices.Index(connTypes, c.kind), 0)
	m.formReadOnly, m.formEdit = c.readOnly, i
	return cmd
}

// saveEdit applies the form to the edited connection. A session keeps the settings it
// opened with, so any change but the name closes it, and the next connect uses the new ones.
func (m *model) saveEdit() {
	i := m.formEdit
	old, c := m.conns[i], m.formConnection()
	renamed := old
	renamed.name, renamed.db, renamed.opened, renamed.connected = c.name, nil, nil, false
	text := "Saved " + c.name
	if renamed == c {
		c.db, c.opened, c.connected = old.db, old.opened, old.connected
	} else if old.db != nil {
		old.close()
		if i == m.activeConn {
			m.leaveConnection()
		}
		text += ": press enter to connect"
	}
	m.conns[i] = c
	m.screen, m.focus = screenMain, focusSidebar
	m.selectConnRow(i)
	note := m.persistConns()
	m.flash, m.failed = text+note, note != ""
}

// formPositions lists the rows of the form.
func (m *model) formPositions() []int {
	return []int{0, formTypePos, 2, 3, 4, 5, 6, 7, 8, formReadOnlyPos}
}

// formInput maps the focused form row to its input, or -1 for a row without one.
func (m *model) formInput() int {
	switch {
	case m.formPos == 0:
		return inName
	case m.formPos == formTypePos || m.formPos == formReadOnlyPos:
		return -1
	}
	return m.formPos - 1
}

func (m *model) moveForm(delta int) tea.Cmd {
	if idx := m.formInput(); idx >= 0 {
		m.form[idx].Blur()
	}
	pos := m.formPositions()
	at := 0
	for i, p := range pos {
		if p == m.formPos {
			at = i
		}
	}
	m.formPos = pos[(at+delta+len(pos))%len(pos)]
	if idx := m.formInput(); idx >= 0 {
		return m.form[idx].Focus()
	}
	return nil
}

func (m *model) validateForm() string {
	if strings.TrimSpace(m.form[inName].Value()) == "" {
		return "Name is required"
	}
	if strings.TrimSpace(m.form[inHost].Value()) == "" {
		return "Host is required"
	}
	if _, _, err := connectionDSN(m.formConnection()); err != nil {
		return oneLine(err)
	}
	return ""
}

// formConnection builds a connection from the form's current values.
func (m *model) formConnection() connection {
	value := func(i int) string { return strings.TrimSpace(m.form[i].Value()) }
	c := connection{
		name:     value(inName),
		kind:     connTypes[m.formType],
		host:     value(inHost),
		port:     value(inPort),
		user:     value(inUser),
		database: value(inDB),
		options:  value(inOpts),
		ssh:      value(inSSH),
		readOnly: m.formReadOnly,
		// Spaces can be part of a password.
		password: m.form[inPass].Value(),
	}
	if c.port == "" {
		c.port = connPorts[m.formType]
	}
	return c
}

func (m *model) updateForm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.screen = screenMain
		return m, nil
	case "tab", "enter", "down":
		return m, m.moveForm(1)
	case "shift+tab", "up":
		return m, m.moveForm(-1)
	case "ctrl+t":
		if e := m.validateForm(); e != "" {
			m.formMsg, m.formOK = e, false
			return m, nil
		}
		if m.running {
			m.formMsg, m.formOK = "A query is running: wait or cancel it first", false
			return m, nil
		}
		c := m.formConnection()
		m.formMsg = ""
		return m, m.begin("Testing connection", 30*time.Second, func(ctx context.Context) func(*model) tea.Cmd {
			err := testConnection(ctx, c)
			return func(m *model) tea.Cmd {
				if err != nil {
					m.formMsg, m.formOK = oneLine(err), false
					return nil
				}
				m.formMsg, m.formOK = "Connected", true
				return nil
			}
		})
	case "ctrl+s":
		if e := m.validateForm(); e != "" {
			m.formMsg, m.formOK = e, false
			return m, nil
		}
		if m.formEdit >= 0 {
			m.saveEdit()
			return m, nil
		}
		m.conns = append(m.conns, m.formConnection())
		m.screen = screenMain
		m.focus = focusSidebar
		m.selectConnRow(len(m.conns) - 1)
		note := m.persistConns()
		m.flash, m.failed = "Added "+m.conns[len(m.conns)-1].name+": press enter to connect"+note, note != ""
		return m, nil
	}
	if m.formPos == formTypePos {
		switch msg.String() {
		case "left", "h":
			m.setFormType((m.formType + len(connTypes) - 1) % len(connTypes))
		case "right", "l", " ":
			m.setFormType((m.formType + 1) % len(connTypes))
		}
		return m, nil
	}
	if m.formPos == formReadOnlyPos {
		switch msg.String() {
		case "left", "h", "right", "l", " ":
			m.formReadOnly = !m.formReadOnly
		}
		return m, nil
	}
	idx := m.formInput()
	var cmd tea.Cmd
	m.form[idx], cmd = m.form[idx].Update(msg)
	return m, cmd
}

func (m *model) setFormType(t int) {
	if m.form[inPort].Value() == connPorts[m.formType] {
		m.form[inPort].SetValue(connPorts[t])
	}
	m.formType = t
}

func (m *model) setTab(t int) {
	m.tab = t
	m.rowCursor, m.colCursor = 0, 0
}

func (m *model) gridData() grid {
	t := m.table()
	if m.tab == resultsTab {
		return m.resultGrid
	}
	if m.tab > 0 {
		return t.meta[m.tab-1]
	}
	g := grid{headers: t.columns, capped: t.capped}
	for _, r := range t.rows {
		g.rows = append(g.rows, r.cells)
	}
	return g
}

func (m *model) clamp() {
	g := m.gridData()
	m.rowCursor = min(m.rowCursor, len(g.rows)-1)
	m.rowCursor = max(m.rowCursor, 0)
	m.colCursor = min(m.colCursor, len(g.headers)-1)
	m.colCursor = max(m.colCursor, 0)
}

// Layout.
const (
	sidebarWidth = 28
	searchPrompt = "find "
	readOnlyTag  = " RO"
)

func (m *model) queryHeight() int {
	if m.focus == focusQuery {
		return 8
	}
	return 3
}

func (m *model) gridHeight() int { return m.h - 2 - m.queryHeight() }

// visibleRows is the pane height minus borders, tabs, header, rule and footer.
func (m *model) visibleRows() int {
	return max(m.gridHeight()-6, 1)
}

func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	width := lipgloss.Width(s)
	if width > w {
		r := []rune(s)
		r = r[:min(len(r), w)]
		for len(r) > 0 && lipgloss.Width(string(r))+1 > w {
			r = r[:len(r)-1]
		}
		s = string(r) + "…"
		width = lipgloss.Width(s)
	}
	return s + strings.Repeat(" ", max(w-width, 0))
}

// clip shortens s to w columns without padding it.
func clip(s string, w int) string {
	if lipgloss.Width(s) <= w {
		return s
	}
	return fit(s, w)
}

// cleanCell makes text from a database safe to print on one line. Control
// characters would break the layout, and escape sequences would reach the terminal.
func cleanCell(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// cellText is a value as the grid shows it. Only the start of a long value is
// measured and drawn: a single cell can hold megabytes.
func cellText(s string) string {
	const longest = 256
	if len(s) > longest {
		s = strings.ToValidUTF8(s[:longest], "")
	}
	return cleanCell(s)
}

func pane(content string, w, h int, active bool) string {
	color := cBorder
	if active {
		color = cViolet
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(color).
		Width(w - 2).
		Height(h - 2).
		MaxHeight(h).
		Render(content)
}

func (m *model) View() string {
	if m.w == 0 {
		return ""
	}
	if m.w < 70 || m.h < 18 {
		return "Terminal too small: needs at least 70x18"
	}
	switch m.screen {
	case screenSave:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewSave())
	case screenConn:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewForm())
	case screenConfirm:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewConfirm())
	case screenSchemaName:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewSchemaName())
	case screenCopy:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewCopy())
	case screenCell:
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.viewCellView())
	}
	right := lipgloss.JoinVertical(lipgloss.Left, m.viewGrid(), m.viewQuery())
	body := lipgloss.JoinHorizontal(lipgloss.Top, m.viewSidebar(), right)
	return m.withCompletions(lipgloss.JoinVertical(lipgloss.Left, m.viewTitle(), body, m.viewStatus()))
}

func (m *model) viewTitle() string {
	logo := ""
	for i, ch := range "cubby" {
		color := []lipgloss.Color{cPink, cViolet, cBlue, cCyan, cGreen}[i]
		logo += lipgloss.NewStyle().Foreground(color).Bold(true).Render(string(ch))
	}
	if m.activeConn < 0 {
		return " " + logo + muted.Render("  ·  not connected")
	}
	c := m.conns[m.activeConn]
	title := " " + logo
	// First, so that a long name cannot push it off the screen.
	if m.db != nil && m.db.inTransaction() {
		title += muted.Render("  ·  ") + lipgloss.NewStyle().Foreground(cAmber).Bold(true).Render("transaction open")
	}
	title += muted.Render("  ·  ") + fg.Render(c.name) + muted.Render("  ·  "+c.kind)
	if c.database != "" {
		title += muted.Render("  ·  " + c.database)
	}
	if m.db != nil {
		if s := m.db.database; s != "" {
			title += muted.Render("  ·  ") + fg.Render(cleanCell(s))
		}
		if s := m.db.selectedSchema(); s != "" {
			title += muted.Render("  ·  ") + fg.Render(cleanCell(s))
		}
	}
	return lipgloss.NewStyle().MaxWidth(m.w).Render(title)
}

func (m *model) viewSidebar() string {
	active := m.focus == focusSidebar || m.focus == focusSearch
	inner := sidebarWidth - 2
	searchBar := m.search.View()
	if m.focus != focusSearch && m.search.Value() == "" {
		searchBar = muted.Render(searchPrompt + "press f")
	}
	lines := []string{bold.Render("Connections"), lipgloss.NewStyle().MaxWidth(inner).Render(searchBar)}
	// Scroll: a server can have more tables than fit. Borders and headers take 4 rows.
	visible := max(m.h-6, 1)
	first := max(m.sideCursor-visible+1, 0)
	for i, it := range m.sideItems() {
		if i < first || i >= first+visible {
			continue
		}
		var line string
		style := fg
		// Tables sit one level deeper when listed under a schema.
		indent := ""
		if m.browsing {
			indent = "  "
		}
		switch {
		case it.isConn():
			c := m.conns[it.conn]
			arrow := "▸ "
			if it.conn == m.activeConn && !m.sideFolded {
				arrow = "▾ "
			}
			dot := muted.Render("○")
			if c.connected {
				dot = lipgloss.NewStyle().Foreground(cGreen).Render("●")
			}
			width, tag := inner-5, ""
			if c.readOnly {
				width, tag = width-len(readOnlyTag), lipgloss.NewStyle().Foreground(cAmber).Render(readOnlyTag)
			}
			line = muted.Render(arrow) + fg.Bold(true).Render(fit(c.name, width)) + tag + " " + dot
		case it.schema >= 0:
			name := m.schemas[it.schema]
			arrow := "▸ "
			if name == m.schema {
				arrow = "▾ "
			}
			line = muted.Render("  "+arrow) + fg.Render(fit(cleanCell(name), inner-4))
		default:
			t := m.tables[it.table]
			prefix := "    "
			if it.table == m.tableIdx {
				prefix = "  › "
				style = lipgloss.NewStyle().Foreground(cCyan).Bold(true)
			}
			name := m.sideName(t)
			if len(t.pendingSQL()) > 0 {
				name += " *"
			}
			line = style.Render(fit(indent+prefix+name, inner))
		}
		if active && i == m.sideCursor {
			text := ""
			switch {
			case it.isConn():
				text = m.conns[it.conn].name
				if m.conns[it.conn].readOnly {
					text = fit(text, inner-len(readOnlyTag)) + readOnlyTag
				}
			case it.schema >= 0:
				text = "  " + cleanCell(m.schemas[it.schema])
			default:
				text = indent + "    " + m.sideName(m.tables[it.table])
			}
			line = lipgloss.NewStyle().Foreground(cInk).Background(cViolet).Bold(true).Render(fit(text, inner))
		}
		lines = append(lines, line)
	}
	return pane(strings.Join(lines, "\n"), sidebarWidth, m.h-2, active)
}

// viewTabs draws the tabs, one per result of the last run after the fixed ones, scrolled
// so that the selected tab shows.
func (m *model) viewTabs(width int) string {
	labels := make([]string, 0, m.tabCount())
	for _, name := range tabs[:resultsTab] {
		labels = append(labels, " "+name+" ")
	}
	several := len(m.results) > 1
	if several {
		for i, r := range m.results {
			labels = append(labels, fmt.Sprintf(" #%d %s ", i+1, r.short))
		}
	} else {
		labels = append(labels, " "+tabs[resultsTab]+" ")
	}
	failed := func(p int) bool { return several && p >= resultsTab && m.results[p-resultsTab].failed }

	head := bold.Render(m.table().name) + "  "
	const moreWidth = 2 // room for the marks that say more tabs are off screen
	room := func(from, to int) int {
		used := 0
		for _, l := range labels[from:to] {
			used += lipgloss.Width(l)
		}
		return used
	}
	pos := m.tabPos()
	if room(pos, pos+1)+2*moreWidth > width-lipgloss.Width(head) {
		head = "" // the table name gives way before the selected tab does
	}
	avail := width - lipgloss.Width(head)
	first := pos
	for first > 0 && room(first-1, pos+1) <= avail-2*moreWidth {
		first--
	}
	last := pos + 1
	for last < len(labels) && room(first, last+1) <= avail-2*moreWidth {
		last++
	}

	var out strings.Builder
	out.WriteString(head)
	if first > 0 {
		out.WriteString(muted.Render("‹ "))
	}
	for p := first; p < last; p++ {
		style := muted
		switch {
		case p == pos && failed(p):
			style = lipgloss.NewStyle().Foreground(cInk).Background(cPink).Bold(true)
		case p == pos:
			style = lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true)
		case failed(p):
			style = lipgloss.NewStyle().Foreground(cPink)
		}
		out.WriteString(style.Render(labels[p]))
	}
	if last < len(labels) {
		out.WriteString(muted.Render(" ›"))
	}
	return lipgloss.NewStyle().MaxWidth(width).Render(out.String())
}

func cellStyle(v string) lipgloss.Style {
	switch {
	case v == "NULL":
		return muted.Italic(true)
	case v == "true":
		return lipgloss.NewStyle().Foreground(cGreen)
	case v == "false":
		return lipgloss.NewStyle().Foreground(cPink)
	case numberRe.MatchString(v):
		return lipgloss.NewStyle().Foreground(cCyan)
	case dateRe.MatchString(v):
		return lipgloss.NewStyle().Foreground(cViolet)
	}
	return fg
}

const (
	markerWidth = 3 // a row's mark, then its pending state
	sepWidth    = 3 // " │ " between columns
	// narrowCell is the width a column is cut to when the columns do not all fit.
	narrowCell = 26
)

// columnWidths lays out the grid's columns in inner columns of screen. A column
// is as wide as its longest value when all of them fit. Otherwise each is cut to
// narrowCell, and the room that leaves is shared out among the cut columns, so
// that a value is cut only when the screen is too narrow for it.
func columnWidths(g grid, inner int) []int {
	// No column is wider than the screen, so that the grid can scroll to each one.
	widest := max(inner-markerWidth-sepWidth, 1)
	full := make([]int, len(g.headers))
	widths := make([]int, len(g.headers))
	room := inner - markerWidth
	for c, h := range g.headers {
		head := lipgloss.Width(cellText(h))
		full[c], widths[c] = head, head
		for _, r := range g.rows {
			v := lipgloss.Width(cellText(r[c]))
			full[c] = max(full[c], v)
			widths[c] = max(widths[c], min(v, narrowCell))
		}
		full[c] = min(full[c], widest)
		widths[c] = min(widths[c], full[c])
		room -= widths[c] + sepWidth
	}
	// Share the room evenly among the columns still cut, one column at a time
	// so that it is never left over.
	for room > 0 {
		var cut []int
		for c := range widths {
			if widths[c] < full[c] {
				cut = append(cut, c)
			}
		}
		if len(cut) == 0 {
			break
		}
		share := max(room/len(cut), 1)
		for _, c := range cut {
			add := min(share, full[c]-widths[c], room)
			widths[c] += add
			room -= add
		}
	}
	return widths
}

func (m *model) viewGrid() string {
	width := m.w - sidebarWidth
	inner := width - 2
	g := m.gridData()
	t := m.table()
	isData := m.tab == 0
	active := m.focus == focusGrid

	widths := columnWidths(g, inner)

	// Scroll horizontally until the cursor column fits.
	firstCol := 0
	for firstCol < m.colCursor {
		used := markerWidth
		for c := firstCol; c <= m.colCursor; c++ {
			used += widths[c] + sepWidth
		}
		if used <= inner {
			break
		}
		firstCol++
	}

	sep := muted.Render(" │ ")
	var header, rule []string
	used := markerWidth
	lastCol := firstCol
	for c := firstCol; c < len(g.headers); c++ {
		if c > firstCol && used+widths[c]+sepWidth > inner {
			break
		}
		used += widths[c] + sepWidth
		lastCol = c
		header = append(header, lipgloss.NewStyle().Foreground(cBlue).Bold(true).Render(fit(cellText(g.headers[c]), widths[c])))
		rule = append(rule, muted.Render(strings.Repeat("─", widths[c])))
	}
	lines := []string{m.viewTabs(inner)}
	lines = append(lines,
		strings.Repeat(" ", markerWidth)+strings.Join(header, sep),
		strings.Repeat(" ", markerWidth)+strings.Join(rule, muted.Render("─┼─")),
	)
	above := len(lines)

	visible := m.visibleRows()
	start := max(m.rowCursor-visible+1, 0)
	for ri := start; ri < min(start+visible, len(g.rows)); ri++ {
		lines = append(lines, m.viewRow(g, ri, firstCol, lastCol, widths, isData, active))
	}
	if m.tab == resultsTab && len(g.headers) == 0 {
		color := cCyan
		if m.resultFailed {
			color = cPink
		}
		body := lipgloss.NewStyle().Foreground(color).Width(inner).Render(m.resultMsg)
		wrapped := strings.Split(body, "\n")
		lines = append(lines, wrapped[:min(len(wrapped), visible)]...)
	}
	for len(lines) < visible+above {
		lines = append(lines, "")
	}
	footer := fmt.Sprintf("rows %d-%d of %d", min(start+1, len(g.rows)), min(start+visible, len(g.rows)), len(g.rows))
	switch {
	case m.tab != resultsTab && m.nothingOpen():
		footer = "no " + m.listed() + " open: press enter on one in the sidebar"
	case m.tab != resultsTab && !t.loaded:
		footer = "not loaded: press enter on it in the sidebar"
		if t.loadErr != "" {
			footer = cleanCell(t.loadErr)
		}
	case m.tab == resultsTab && len(g.headers) == 0:
		footer = ""
	case m.tab == resultsTab:
		footer = m.resultMsg
		if src := m.knownSource(); src != nil && src.pk >= 0 && src.table.pk >= 0 {
			footer += "  ·  rows of " + src.table.name
		}
	case isData && t.pk < 0:
		footer += "  ·  read-only: no single-column primary key"
	case isData:
		footer += "  ·  primary key " + cleanCell(t.columns[t.pk])
		if t.capped {
			footer += fmt.Sprintf("  ·  first %d rows only", maxRows)
		}
	}
	if m.showsSeveralResults() {
		sql := m.results[m.resultIdx].sql
		if footer != "" {
			sql = "  ·  " + sql
		}
		footer += sql
	}
	if n := m.markedCount(len(g.rows)); n > 0 {
		footer = fmt.Sprintf("%d marked  ·  %s", n, footer)
	}
	footer = clip(footer, inner)
	lines = append(lines, muted.Render(footer))
	return pane(strings.Join(lines, "\n"), width, m.gridHeight(), active)
}

func (m *model) viewRow(g grid, ri, firstCol, lastCol int, widths []int, isData, active bool) string {
	marker, markerStyle := "  ", lipgloss.NewStyle()
	var state lipgloss.Style
	hasState := false
	var r row
	var orig []string // what the row held when read, to show what changed
	if isData {
		r = m.table().rows[ri]
		orig = r.orig
		switch {
		case r.isNew():
			marker, hasState = "+ ", true
			state = lipgloss.NewStyle().Foreground(cGreen)
		case r.deleted:
			marker, hasState = "- ", true
			state = lipgloss.NewStyle().Foreground(cPink).Strikethrough(true)
		case r.isEdited():
			marker = "~ "
			state = lipgloss.NewStyle().Foreground(cAmber)
		}
		markerStyle = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
		if r.isNew() {
			markerStyle = markerStyle.Foreground(cGreen)
		} else if r.deleted {
			markerStyle = markerStyle.Foreground(cPink)
		}
	} else if res := m.shownResult(); res != nil && ri < len(res.orig) {
		orig = res.orig[ri]
		if !slices.Equal(orig, g.rows[ri]) {
			marker, state = "~ ", lipgloss.NewStyle().Foreground(cAmber)
		}
		markerStyle = lipgloss.NewStyle().Foreground(cAmber).Bold(true)
	}
	isCursorRow := active && ri == m.rowCursor
	marked := m.isMarked(ri)
	withBg := func(s lipgloss.Style) lipgloss.Style {
		switch {
		case isCursorRow:
			return s.Background(cRowBg)
		case marked:
			return s.Background(cMarkBg)
		}
		return s
	}
	mark := withBg(lipgloss.NewStyle()).Render(" ")
	if marked {
		mark = withBg(lipgloss.NewStyle().Foreground(cCyan).Bold(true)).Render("●")
	}

	parts := make([]string, 0, lastCol-firstCol+1)
	for c := firstCol; c <= lastCol; c++ {
		v := g.rows[ri][c]
		style := cellStyle(v)
		switch {
		case hasState:
			style = state
		case orig != nil && !r.deleted && orig[c] != v:
			style = state.Bold(true)
		}
		text := fit(cellText(v), widths[c])
		switch {
		case m.editing && ri == m.rowCursor && c == m.colCursor:
			m.cell.Width = max(widths[c]-1, 1)
			parts = append(parts, lipgloss.NewStyle().Width(widths[c]).MaxWidth(widths[c]).Render(m.cell.View()))
		case isCursorRow && c == m.colCursor:
			parts = append(parts, lipgloss.NewStyle().Foreground(cInk).Background(cCellBg).Bold(true).Render(text))
		default:
			parts = append(parts, withBg(style).Render(text))
		}
	}
	return mark + withBg(markerStyle).Render(marker) + strings.Join(parts, withBg(muted).Render(" │ "))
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

func (m *model) viewStatus() string {
	key := func(k, label string) string {
		return lipgloss.NewStyle().Foreground(cCyan).Bold(true).Render(k) + muted.Render(" "+label)
	}
	edits, inserts, deletes := m.table().counts()
	if m.tab == resultsTab {
		edits, inserts, deletes = 0, 0, 0
		if r := m.shownResult(); r != nil {
			edits = r.editedRows()
		}
	}
	left := muted.Render(" no pending changes")
	if total := edits + inserts + deletes; total > 0 {
		left = " " + lipgloss.NewStyle().Foreground(cInk).Background(cAmber).Bold(true).
			Render(fmt.Sprintf(" %d pending ", total)) + " " +
			lipgloss.NewStyle().Foreground(cAmber).Render(fmt.Sprintf("~%d", edits)) + " " +
			lipgloss.NewStyle().Foreground(cGreen).Render(fmt.Sprintf("+%d", inserts)) + " " +
			lipgloss.NewStyle().Foreground(cPink).Render(fmt.Sprintf("-%d", deletes))
	}
	if m.flash != "" {
		color := cCyan
		if m.failed {
			color = cPink
		}
		left = " " + lipgloss.NewStyle().Foreground(color).Render(clip(m.flash, m.w-2))
	}
	if m.running {
		left = " " + lipgloss.NewStyle().Foreground(cAmber).Render("Running: press esc to cancel")
	}
	if m.busy != "" {
		left = " " + lipgloss.NewStyle().Foreground(cAmber).Render(clip(cleanCell(m.busy)+": press esc to cancel", m.w-2))
	}
	var hints []string
	switch {
	case m.editing:
		hints = []string{key("enter", "apply"), key("esc", "cancel")}
	case m.focus == focusQuery:
		clear := key("^L", "clear")
		if m.query.Value() == "" && m.clearedQuery != "" {
			clear = key("^L", "restore")
		}
		hints = []string{key("⌘↵ ^R", "run"), clear, key("enter", "new line"), key("esc", "back")}
		if len(m.queryCompletions().items) > 0 {
			hints = []string{key("tab", "complete"), key("↑ ↓", "pick"), key("esc", "hide"), key("⌘↵ ^R", "run"), clear}
		}
	case m.focus == focusSearch:
		hints = []string{key("enter", "open"), key("↑ ↓", "pick"), key("esc", "clear")}
	case m.focus == focusSidebar:
		items := m.sideItems()
		switch {
		case m.onSchemaRow() && m.databases:
			hints = []string{key("enter", "open")}
		case m.onSchemaRow():
			hints = []string{key("enter", "open"), key("n", "new schema")}
			if m.dialect().canRenameSchema() {
				hints = append(hints, key("e", "rename schema"))
			}
			hints = append(hints, key("x", "drop schema"))
		case m.sideCursor < len(items) && items[m.sideCursor].isConn():
			hints = []string{key("enter", "connect"), key("n", "new"), key("e", "edit"), key("d", "duplicate"), key("x", "remove")}
		case m.sideCursor < len(items):
			hints = []string{key("enter", "open"), key("n", "new connection")}
		default:
			hints = []string{key("n", "new connection")}
		}
		hints = append(hints, key("f", "find table"), key("/", "sql"), key("tab", "grid"), key("q", "quit"))
	default:
		hints = []string{key("e", "edit"), key("n", "new"), key("d", "duplicate"), key("x", "delete"), key("u", "undo"), key("^S", "save"),
			key("space", "mark"), key("a", "all"), key("y", "copy"), key("v", "view"), key("[ ]", "tabs"), key("/", "sql"), key("tab", "sidebar"), key("q", "quit")}
		if m.tab == resultsTab {
			hints = slices.Delete(hints, 1, 4)
		}
		if len(m.jumps) > 0 {
			hints = append([]string{key("O", "back")}, hints...)
		}
		if k, ok := m.cursorKey(); ok {
			hints = append([]string{key("o", "go to "+cleanCell(k.refTable))}, hints...)
		}
	}
	// Drop hints from the end when they do not fit next to the status text.
	right := strings.Join(hints, "  ")
	for len(hints) > 0 && lipgloss.Width(left)+lipgloss.Width(right)+2 > m.w {
		hints = hints[:len(hints)-1]
		right = strings.Join(hints, "  ")
	}
	gap := max(m.w-lipgloss.Width(left)-lipgloss.Width(right)-1, 1)
	return left + strings.Repeat(" ", gap) + right
}

func modal(content string, color lipgloss.Color) string {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(color).
		Padding(1, 2).
		Render(content)
}

func highlightSQL(s string) string {
	style := lipgloss.NewStyle().Foreground(cFg)
	switch {
	case strings.HasPrefix(s, "UPDATE"):
		style = lipgloss.NewStyle().Foreground(cAmber)
	case strings.HasPrefix(s, "INSERT"):
		style = lipgloss.NewStyle().Foreground(cGreen)
	case strings.HasPrefix(s, "DELETE"):
		style = lipgloss.NewStyle().Foreground(cPink)
	}
	return style.Render(s)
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

func (m *model) viewConfirm() string {
	width := max(m.w-10, 20)
	limit := max(m.h-10, 1)
	// Text the app cannot read reliably needs confirmation too, so the title does not
	// claim the statement writes.
	title := "Run this statement?"
	if n := len(m.dialect().splitStatements(m.confirmSQL)); n > 1 {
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
		lines = append(lines, fg.Render(clip(cleanCell(l), width)))
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" run      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cPink)
}

func (m *model) viewSchemaName() string {
	title := "New schema"
	if m.change.from != "" {
		title = "Rename schema " + cleanCell(m.change.from)
	}
	lines := []string{bold.Render(clip(title, max(m.w-10, 20))), "", m.schemaName.View(), ""}
	if m.formMsg != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(cPink).Render("✗ "+m.formMsg), "")
	}
	lines = append(lines,
		lipgloss.NewStyle().Foreground(cGreen).Bold(true).Render("enter")+muted.Render(" next      ")+
			lipgloss.NewStyle().Foreground(cPink).Bold(true).Render("esc")+muted.Render(" cancel"))
	return modal(strings.Join(lines, "\n"), cCyan)
}

func (m *model) viewForm() string {
	focusLabel := lipgloss.NewStyle().Foreground(cCyan).Bold(true)
	field := func(pos int, label string, input textinput.Model) string {
		style := muted
		if m.formPos == pos {
			style = focusLabel
		}
		return style.Render(fit(label, 10)) + input.View()
	}
	title := "New connection"
	if m.formEdit >= 0 {
		title = "Edit connection"
	}
	lines := []string{bold.Render(title), "", field(0, "Name", m.form[inName])}

	var opts []string
	for i, name := range connTypes {
		if i == m.formType {
			opts = append(opts, lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true).Render(" "+name+" "))
		} else {
			opts = append(opts, muted.Render(" "+name+" "))
		}
	}
	typeLabel := muted
	if m.formPos == formTypePos {
		typeLabel = focusLabel
	}
	lines = append(lines, typeLabel.Render(fit("Type", 10))+strings.Join(opts, " "))

	lines = append(lines,
		field(2, "Host", m.form[inHost]),
		field(3, "Port", m.form[inPort]),
		field(4, "User", m.form[inUser]),
		field(5, "Password", m.form[inPass]),
		field(6, "Database", m.form[inDB]),
		field(7, "Options", m.form[inOpts]),
		field(8, "SSH", m.form[inSSH]))
	readOnlyLabel, readOnlyBox := muted, "[ ] no"
	if m.formPos == formReadOnlyPos {
		readOnlyLabel = focusLabel
	}
	if m.formReadOnly {
		readOnlyBox = "[x] yes"
	}
	lines = append(lines, readOnlyLabel.Render(fit("Read-only", 10))+fg.Render(readOnlyBox))
	lines = append(lines, "")
	switch {
	case m.busy != "":
		lines = append(lines, lipgloss.NewStyle().Foreground(cAmber).Render(m.busy+": press esc to cancel"), "")
	case m.formMsg != "":
		color, mark := cPink, "✗ "
		if m.formOK {
			color, mark = cGreen, "✓ "
		}
		// Server errors can be long. Wrap them, and keep the form on screen.
		wrapped := strings.Split(lipgloss.NewStyle().Foreground(color).Width(max(m.w-10, 20)).Render(mark+m.formMsg), "\n")
		lines = append(lines, wrapped[:min(len(wrapped), max(m.h-19, 1))]...)
		lines = append(lines, "")
	}
	key := func(k, label string) string {
		return lipgloss.NewStyle().Foreground(cCyan).Bold(true).Render(k) + muted.Render(" "+label)
	}
	lines = append(lines, strings.Join([]string{key("^T", "test"), key("^S", "save"), key("tab", "next"), key("esc", "cancel")}, "   "))
	return modal(strings.Join(lines, "\n"), cCyan)
}

func main() {
	m := newModel()
	defer m.closeAll()
	if path, err := connectionsPath(); err != nil {
		m.flash, m.failed = "Connections will not be saved: "+oneLine(err), true
	} else {
		moveErr := moveLegacyDir(path)
		m.restoreConns(path)
		if moveErr != nil {
			m.flash, m.failed = "Could not move the old "+legacyName+" connections: "+oneLine(moveErr), true
		}
	}
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		m.closeAll()
		fmt.Fprintln(os.Stderr, "cubby:", err)
		os.Exit(1)
	}
}
