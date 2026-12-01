package tui

import (
	"context"
	"fmt"
	"time"

	"github.com/atotto/clipboard"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"cubby/internal/complete"
	"cubby/internal/db"
	"cubby/internal/sqltext"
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

type model struct {
	w, h   int
	screen screen
	focus  focusArea

	conns      []db.Connection
	connsPath  string                          // the file that keeps conns; empty means they are not saved
	secrets    map[string]string               // the passwords that the keychain holds, by secretKey
	joins      map[string]complete.JoinHistory // the joins last accepted, by connection name
	joinsPath  string                          // the file that keeps joins; empty means they are not saved
	activeConn int                             // -1 until a connection opens
	browsing   bool                            // the session has no default schema, so schemas are listed
	databases  bool                            // what browsing lists are the server's databases, not schemas
	schemas    []string                        // only while browsing
	schema     string                          // the schema whose tables are listed while browsing, if any
	tables     []*db.Table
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

	db           *db.Session
	running      bool
	cancelled    bool
	cancel       context.CancelFunc
	querySeq     int
	confirmSQL   string
	change       *schemaChange // what confirmSQL does, when it comes from a schema row
	schemaName   textinput.Model
	resultGrid   db.Grid // the selected result, in these three fields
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
	return m.activeConn >= 0 && m.conns[m.activeConn].ReadOnly
}

// refuseReadOnly explains that the active connection refuses writes, if so.
func (m *model) refuseReadOnly() bool {
	if !m.readOnly() {
		return false
	}
	m.flash, m.failed = m.conns[m.activeConn].Name+" is read-only", true
	return true
}

func (m *model) dialect() sqltext.Dialect {
	if m.activeConn < 0 {
		return sqltext.MySQL
	}
	return sqltext.DialectFor(m.conns[m.activeConn].Kind)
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

func (m *model) hasPending() bool {
	for _, t := range m.tables {
		if len(t.Pending()) > 0 {
			return true
		}
	}
	return m.resultPending()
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
			undone = m.table().UndoLast()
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
