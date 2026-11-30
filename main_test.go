package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var specialKeys = map[string]tea.KeyType{
	"enter": tea.KeyEnter, "esc": tea.KeyEsc, "tab": tea.KeyTab, "shift+tab": tea.KeyShiftTab,
	"ctrl+s": tea.KeyCtrlS, "ctrl+t": tea.KeyCtrlT, "ctrl+u": tea.KeyCtrlU, "ctrl+r": tea.KeyCtrlR,
	"ctrl+n": tea.KeyCtrlN, "ctrl+p": tea.KeyCtrlP, "left": tea.KeyLeft, "backspace": tea.KeyBackspace,
	"up": tea.KeyUp, "down": tea.KeyDown, "ctrl+l": tea.KeyCtrlL,
}

func press(m *model, keys ...string) {
	for _, k := range keys {
		if typ, ok := specialKeys[k]; ok {
			m.Update(tea.KeyMsg{Type: typ})
		} else {
			m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		}
	}
}

// sized returns a model with no connections, as the app starts.
func sized(t *testing.T, w, h int) *model {
	t.Helper()
	m := newModel()
	t.Cleanup(m.closeAll)
	// A test must not overwrite the clipboard of whoever runs it.
	m.clipboard = func(string) error { return nil }
	// Finish background work inside Update, so that a test can read the result.
	m.spawn = func(work func() tea.Msg) tea.Cmd {
		m.Update(work())
		return nil
	}
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m
}

func fixtureTable(name string, columns []string, rows int, cells func(i int) []string) *dbTable {
	t := &dbTable{d: dPostgres, schema: "public", base: name, name: name, columns: columns, loaded: true, keysAsked: true}
	for i := 0; i < rows; i++ {
		c := cells(i)
		t.rows = append(t.rows, row{cells: c, orig: append([]string(nil), c...)})
	}
	return t
}

// offline returns a model showing tables already read, with no server behind them.
// It is for tests of the UI. A statement that reaches the server would panic, so
// tests that need one belong in TestServers.
func offline(t *testing.T, w, h int) *model {
	t.Helper()
	m := sized(t, w, h)
	m.conns = []connection{{name: "test", kind: "Postgres", database: "shop", connected: true}}
	m.activeConn, m.db, m.focus, m.flash = 0, &session{}, focusGrid, ""
	invoices := fixtureTable("invoices", []string{"id", "number"}, 2, func(i int) []string {
		return []string{fmt.Sprint(i + 1), fmt.Sprintf("INV-%d", 1001+i)}
	})
	orders := fixtureTable("orders", []string{"id", "user_id", "total"}, 12, func(i int) []string {
		return []string{fmt.Sprint(i + 1), fmt.Sprint(i%10 + 1), "20.00"}
	})
	users := fixtureTable("users", []string{"id", "email", "name", "active", "created_at"}, 40, func(i int) []string {
		return []string{fmt.Sprint(i + 1), fmt.Sprintf("user%d@example.com", i+1), "Ann", "1", "2026-01-01 09:30"}
	})
	users.meta = [3]grid{
		{headers: []string{"column", "type"}, rows: [][]string{{"id", "integer"}}},
		{headers: []string{"index", "columns"}, rows: [][]string{{"users_created_idx", "created_at"}}},
		{headers: []string{"constraint", "type"}, rows: [][]string{{"users_email_key", "UNIQUE"}}},
	}
	m.tables, m.tableIdx, m.sideCursor = []*dbTable{invoices, orders, users}, 2, 3
	return m
}

// offlineBrowsing returns a model whose session has no default schema, with the
// schema shop open. Opening another schema needs a server: see TestServers.
func offlineBrowsing(t *testing.T, w, h int) *model {
	t.Helper()
	m := offline(t, w, h)
	m.browsing, m.schemas, m.schema = true, []string{"crm", "shop", "stats"}, "shop"
	for _, table := range m.tables {
		table.schema, table.name, table.qualified = "shop", "shop."+table.base, true
	}
	m.focus = focusSidebar
	m.sideCursor = 0
	return m
}

func sidebarTables(m *model) []string {
	var names []string
	for _, it := range m.sideItems() {
		if it.table >= 0 {
			names = append(names, m.tables[it.table].base)
		}
	}
	return names
}

func TestBrowsingListsSchemasAndOnlyTheOpenSchemasTables(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	view := m.View()
	for _, want := range []string{"crm", "shop", "stats", "invoices", "orders"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in view:\n%s", want, view)
		}
	}
	if strings.Contains(view, "shop.invoices") {
		t.Fatalf("the sidebar repeats the schema:\n%s", view)
	}

	// Enter on the open schema closes it, and nothing is listed under any schema.
	m.selectSchemaRow(1)
	press(m, "enter")
	if m.schema != "" || len(m.tables) != 0 || len(m.sideItems()) != 4 {
		t.Fatalf("schema=%q tables=%d items=%v", m.schema, len(m.tables), m.sideItems())
	}
	if it := m.sideItems()[m.sideCursor]; it.schema != 1 {
		t.Fatalf("cursor on %+v", it)
	}
	view = m.View()
	if strings.Contains(view, "invoices") || !strings.Contains(view, "no schema open") {
		t.Fatalf("view:\n%s", view)
	}
	press(m, "f")
	if m.focus == focusSearch || !strings.Contains(m.flash, "Open a schema first") {
		t.Fatalf("focus=%d flash=%q", m.focus, m.flash)
	}
	press(m, "tab", "e", "n", "x")
	if !strings.Contains(m.flash, "No schema open") {
		t.Fatalf("flash = %q", m.flash)
	}
}

func TestSchemaStaysOpenWhilePendingEditsExist(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.tableIdx = 2
	m.focus = focusGrid
	press(m, "x", "tab")
	m.selectSchemaRow(1)
	press(m, "enter")
	if !m.failed || !strings.Contains(m.flash, "Save or undo") || m.schema != "shop" || !m.hasPending() {
		t.Fatalf("schema=%q flash=%q", m.schema, m.flash)
	}
}

func TestRemovingKeysOnASchemaRowKeepTheConnection(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.conns = append(m.conns, connection{name: "other", kind: "MySQL"})
	m.selectSchemaRow(0)
	press(m, "x")
	if m.screen != screenConfirm || !strings.Contains(m.View(), `DROP SCHEMA "crm"`) {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "esc")
	if len(m.conns) != 2 || m.failed || m.screen != screenMain || m.change != nil {
		t.Fatalf("conns=%d flash=%q screen=%d", len(m.conns), m.flash, m.screen)
	}
}

func TestDuplicateChangesNothingOnSchemaAndTableRows(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	for name, at := range map[string]func(){
		"schema": func() { m.selectSchemaRow(0) },
		"table": func() {
			m.selectSchemaRow(1)
			m.sideCursor++
		},
	} {
		at()
		press(m, "d")
		if m.screen != screenMain || m.change != nil || len(m.conns) != 1 || !strings.Contains(m.flash, "can be duplicated") {
			t.Fatalf("%s: screen=%d conns=%d flash=%q", name, m.screen, len(m.conns), m.flash)
		}
	}
}

func TestSchemaRowKeysAskBeforeChangingAnything(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.selectSchemaRow(0)
	if s := m.viewStatus(); !strings.Contains(s, "new schema") || !strings.Contains(s, "drop schema") || !strings.Contains(s, "rename schema") {
		t.Fatalf("status: %s", s)
	}
	if s := m.viewSidebar(); strings.Contains(s, "e rename") {
		t.Fatalf("sidebar:\n%s", s)
	}

	press(m, "n")
	if m.screen != screenSchemaName || !strings.Contains(m.View(), "New schema") {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "enter")
	if m.screen != screenSchemaName || !strings.Contains(m.View(), "Name is required") {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, `a"b`, "enter")
	if m.screen != screenConfirm || !strings.Contains(m.View(), `CREATE SCHEMA "a""b"`) {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "esc")
	if m.screen != screenMain || m.change != nil || len(m.schemas) != 3 {
		t.Fatalf("screen=%d schemas=%v", m.screen, m.schemas)
	}

	press(m, "e")
	if m.schemaName.Value() != "crm" {
		t.Fatalf("name = %q", m.schemaName.Value())
	}
	press(m, "enter")
	if m.screen != screenMain || m.flash != "Name unchanged" {
		t.Fatalf("screen=%d flash=%q", m.screen, m.flash)
	}
	press(m, "e", "ctrl+u", "sales", "enter")
	if !strings.Contains(m.View(), `ALTER SCHEMA "crm" RENAME TO "sales"`) {
		t.Fatalf("view:\n%s", m.View())
	}
	press(m, "esc", "x")
	if v := m.View(); !strings.Contains(v, `DROP SCHEMA "crm"`) || !strings.Contains(v, "refuses if anything") {
		t.Fatalf("view:\n%s", v)
	}
}

func TestMySQLSchemaRowsWarnOfTablesAndCannotRename(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.conns[0].kind = "MySQL"
	m.selectSchemaRow(0)
	if s := m.viewStatus(); strings.Contains(s, "rename") {
		t.Fatalf("status: %s", s)
	}
	press(m, "e")
	if m.screen != screenMain || !m.failed || !strings.Contains(m.flash, "no statement to rename") {
		t.Fatalf("screen=%d flash=%q", m.screen, m.flash)
	}
	press(m, "x")
	if v := m.View(); !strings.Contains(v, "DROP SCHEMA `crm`") || !strings.Contains(v, "every table in it") {
		t.Fatalf("view:\n%s", v)
	}
}

func TestSchemaChangesWaitForOtherWork(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*model)
		flash string
	}{
		"query": {func(m *model) { m.running, m.cancel = true, func() {} }, "query is running"},
		"edits": {func(m *model) { m.tables[0].rows[0].deleted = true; m.tables[0].pk = 0 }, "Save or undo"},
		"tx":    {func(m *model) { m.db.inTx = true }, "transaction is open"},
	} {
		t.Run(name, func(t *testing.T) {
			m := offlineBrowsing(t, 120, 30)
			c.setup(m)
			m.selectSchemaRow(0)
			for _, key := range []string{"n", "e", "x"} {
				press(m, key)
				if m.screen != screenMain || !strings.Contains(m.flash, c.flash) {
					t.Fatalf("%s: screen=%d flash=%q", key, m.screen, m.flash)
				}
			}
		})
	}
}

func TestSchemaRowKeysLeaveOtherRowsAlone(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.selectConnRow(0)
	press(m, "n")
	if m.screen != screenConn {
		t.Fatalf("connection row: screen=%d", m.screen)
	}
	press(m, "esc")
	for i, it := range m.sideItems() {
		if it.table >= 0 {
			m.sideCursor = i
			break
		}
	}
	press(m, "x", "e")
	if m.screen != screenMain || m.change != nil {
		t.Fatalf("table row: screen=%d", m.screen)
	}
	if s := m.viewStatus(); strings.Contains(s, "drop schema") {
		t.Fatalf("status: %s", s)
	}
}

func TestSchemaNameFromTheServerCannotReachTheTerminal(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.schemas[0] = "x\x1b[31m"
	m.selectSchemaRow(0)
	press(m, "x")
	if v := m.View(); strings.Contains(v, "x\x1b[31m") {
		t.Fatalf("view: %q", v)
	}
}

func TestSearchFiltersTheSidebar(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "f", "O", "r")
	if got := fmt.Sprint(sidebarTables(m)); got != "[orders]" {
		t.Fatalf("tables = %s", got)
	}
	if view := m.View(); strings.Contains(view, "invoices") || !strings.Contains(view, "find Or") {
		t.Fatalf("view:\n%s", view)
	}
	press(m, "enter")
	if m.table().base != "orders" || m.focus != focusGrid {
		t.Fatalf("opened %s focus=%d", m.table().base, m.focus)
	}
	// The filter stays until cleared, with the cursor on the same row.
	if got := fmt.Sprint(sidebarTables(m)); got != "[orders]" {
		t.Fatalf("after opening: %s", got)
	}
	press(m, "tab", "esc")
	if got := len(sidebarTables(m)); got != 3 {
		t.Fatalf("after esc: %d tables", got)
	}
	if it := m.sideItems()[m.sideCursor]; it.table != 1 {
		t.Fatalf("cursor on %+v", it)
	}
}

func TestSearchTakesLetterKeysAsText(t *testing.T) {
	m := offline(t, 120, 30)
	before := len(m.tables[0].rows)
	press(m, "f")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd != nil {
		if _, quit := cmd().(tea.QuitMsg); quit {
			t.Fatal("q quit while searching")
		}
	}
	press(m, "n", "x", "/", "1", "u")
	if m.search.Value() != "qnx/1u" || m.screen != screenMain || m.tab != 0 || len(m.tables[0].rows) != before {
		t.Fatalf("value=%q screen=%d tab=%d", m.search.Value(), m.screen, m.tab)
	}
}

func TestSearchWithoutMatchOpensNothing(t *testing.T) {
	m := offline(t, 120, 30)
	open := m.tableIdx
	press(m, "f", "zzz")
	if m.flash != "No table matches" || len(sidebarTables(m)) != 0 {
		t.Fatalf("flash=%q tables=%v", m.flash, sidebarTables(m))
	}
	press(m, "up", "down", "enter")
	if m.focus != focusSearch || m.tableIdx != open || m.flash != "No table matches" {
		t.Fatalf("focus=%d open=%d flash=%q", m.focus, m.tableIdx, m.flash)
	}
	press(m, "esc")
	if m.focus != focusSidebar || m.search.Value() != "" || len(sidebarTables(m)) != 3 {
		t.Fatalf("focus=%d search=%q", m.focus, m.search.Value())
	}
}

func TestSearchPicksAmongMatches(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "f", "s") // invoices, orders and users all hold an s.
	press(m, "down", "down", "down", "up")
	if it := m.sideItems()[m.sideCursor]; it.table != 1 {
		t.Fatalf("cursor on %+v", it)
	}
	press(m, "up", "up", "up")
	if it := m.sideItems()[m.sideCursor]; it.table != 0 {
		t.Fatalf("up left the tables: %+v", it)
	}
}

func TestSearchWhileBrowsingIgnoresTheSchemaName(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	press(m, "f", "shop")
	if got := sidebarTables(m); len(got) != 0 {
		t.Fatalf("tables = %v", got)
	}
	press(m, "esc", "f", "use")
	if got := fmt.Sprint(sidebarTables(m)); got != "[users]" {
		t.Fatalf("tables = %s", got)
	}
	// Schema rows stay, so another schema can still be reached.
	if got := len(m.sideItems()); got != 5 {
		t.Fatalf("items = %v", m.sideItems())
	}
}

// runSQL types a query, presses run, confirms if asked, and waits for the result.
func runSQL(t *testing.T, m *model, text string) {
	t.Helper()
	press(m, "/")
	m.query.SetValue(text)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	if m.screen == screenConfirm {
		_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	}
	if cmd == nil {
		t.Fatalf("query did not start: %s", m.flash)
	}
	m.Update(cmd())
}

func TestStartsWithNoConnections(t *testing.T) {
	m := sized(t, 120, 30)
	view := m.View()
	for _, want := range []string{"not connected", "press n to add one", "no tables"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in view:\n%s", want, view)
		}
	}
	// Every key that acts on a connection, a table or a row must find nothing to do.
	press(m, "enter", "x", "d", "j", "k", "tab", "e", "n", "x", "u", "G", "g", "l", "h", "enter")
	for _, tab := range []string{"1", "2", "3", "4", "5"} {
		press(m, tab, "e", "n", "x")
		_ = m.View()
	}
	press(m, "ctrl+s", "tab", "enter", "x")
	if len(m.conns) != 0 || m.activeConn != -1 {
		t.Fatalf("conns=%v active=%d", m.conns, m.activeConn)
	}
	press(m, "/", "SELECT * FROM x", "ctrl+r")
	if !m.failed || !strings.Contains(m.flash, "Not connected") {
		t.Fatalf("running a query: failed=%v flash=%q", m.failed, m.flash)
	}
}

// rawInput is a program that keeps the first message Bubble Tea reads from input.
type rawInput struct{ got tea.Msg }

func (r *rawInput) Init() tea.Cmd { return nil }
func (r *rawInput) View() string  { return "" }
func (r *rawInput) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(tea.WindowSizeMsg); ok {
		return r, nil
	}
	r.got = msg
	return r, tea.Quit
}

// The message comes from a real Bubble Tea input reader, because its type is
// unexported and its printed form could change with a Bubble Tea upgrade.
func TestEnterShortcutsRunQuery(t *testing.T) {
	for name, seq := range map[string]string{
		"cmd+enter":        "\x1b[13;9u",
		"ctrl+enter csi u": "\x1b[13;5u",
		"ctrl+enter xterm": "\x1b[27;5;13~",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			raw := &rawInput{}
			p := tea.NewProgram(raw, tea.WithContext(ctx), tea.WithInput(strings.NewReader(seq)),
				tea.WithOutput(io.Discard), tea.WithoutRenderer(), tea.WithoutSignalHandler())
			if _, err := p.Run(); err != nil {
				t.Fatal(err)
			}

			m := sized(t, 120, 30)
			m.Update(raw.got)
			if m.flash != "" {
				t.Fatalf("outside the query editor: flash=%q", m.flash)
			}
			press(m, "/", "SELECT 1")
			m.Update(raw.got)
			if !m.failed || !strings.Contains(m.flash, "Not connected") {
				t.Fatalf("in the query editor: failed=%v flash=%q", m.failed, m.flash)
			}
			if got := m.query.Value(); got != "SELECT 1" {
				t.Fatalf("query text changed to %q", got)
			}
		})
	}
}

func TestCtrlLClearsAndRestoresALongQuery(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "/")
	long := strings.TrimSuffix(strings.Repeat("SELECT a, b FROM some_table WHERE id = 1;\n", 500), "\n")
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(long), Paste: true})
	if got := m.query.Value(); got != long {
		t.Fatalf("paste left %d bytes, want %d", len(got), len(long))
	}

	press(m, "ctrl+l")
	if got := m.query.Value(); got != "" {
		t.Fatalf("after clearing: %d bytes left", len(got))
	}
	if view := m.View(); !strings.Contains(view, "Type SQL here") || !strings.Contains(view, "restore") {
		t.Fatalf("empty box should show the placeholder and offer restore:\n%s", view)
	}

	press(m, "ctrl+l")
	if got := m.query.Value(); got != long {
		t.Fatalf("restore left %d bytes, want %d", len(got), len(long))
	}
	if view := m.View(); !strings.Contains(view, "some_table") || !strings.Contains(view, "clear") {
		t.Fatalf("restored box should show the text and offer clear:\n%s", view)
	}

	// Text typed after clearing replaces what a later restore brings back.
	press(m, "ctrl+l", "SELECT 2", "ctrl+l", "ctrl+l")
	if got := m.query.Value(); got != "SELECT 2" {
		t.Fatalf("restored %d bytes, want the typed query", len(got))
	}

	// With nothing to restore, the key does nothing.
	fresh := sized(t, 120, 30)
	press(fresh, "/", "ctrl+l")
	if got := fresh.query.Value(); got != "" {
		t.Fatalf("got %q", got)
	}
	if view := fresh.View(); strings.Contains(view, "restore") {
		t.Fatalf("nothing to restore, yet it is offered:\n%s", view)
	}
}

func TestCtrlLOnlyClearsTheQueryInTheEditor(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "/", "SELECT 1", "esc", "ctrl+l")
	if got := m.query.Value(); got != "SELECT 1" {
		t.Fatalf("outside the editor the query changed to %q", got)
	}
}

func TestEditThenUndoRestoresRow(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "l", "e", "ctrl+u", "x'y", "enter")
	if got := m.table().rows[0].cells[1]; got != "x'y" {
		t.Fatalf("cell = %q", got)
	}
	sql := m.table().pendingSQL()
	if len(sql) != 1 || sql[0] != "UPDATE users SET email = 'x''y' WHERE id = 1;" {
		t.Fatalf("sql = %v", sql)
	}
	press(m, "u")
	if got := m.table().pendingSQL(); len(got) != 0 {
		t.Fatalf("pending after undo = %v", got)
	}
}

func TestEscCancelsCellEdit(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "e", "9", "esc")
	if got := m.table().pendingSQL(); len(got) != 0 {
		t.Fatalf("pending = %v", got)
	}
}

func TestDeleteUnsavedRowIsUndoable(t *testing.T) {
	m := offline(t, 120, 30)
	before := len(m.table().rows)
	press(m, "n", "x")
	if len(m.table().rows) != before {
		t.Fatalf("rows = %d", len(m.table().rows))
	}
	press(m, "u")
	if len(m.table().rows) != before+1 {
		t.Fatalf("rows after undo = %d", len(m.table().rows))
	}
}

func TestDuplicateRowIsAPendingInsertBelowIt(t *testing.T) {
	m := offline(t, 120, 30)
	before := len(m.table().rows)
	press(m, "j", "d")
	tb := m.table()
	if len(tb.rows) != before+1 || m.rowCursor != 2 || !tb.rows[2].isNew() {
		t.Fatalf("rows=%d cursor=%d new=%v", len(tb.rows), m.rowCursor, tb.rows[2].isNew())
	}
	if m.flash != "Duplicated row without id" {
		t.Fatalf("flash = %q", m.flash)
	}
	want := "INSERT INTO users (email, name, active, created_at) VALUES ('user2@example.com', 'Ann', 1, '2026-01-01 09:30');"
	if sql := tb.pendingSQL(); len(sql) != 1 || sql[0] != want {
		t.Fatalf("sql = %v", sql)
	}

	// The copy is its own row.
	press(m, "l", "e", "ctrl+u", "copy@x", "enter")
	if tb.rows[1].cells[1] != "user2@example.com" || tb.rows[2].cells[1] != "copy@x" {
		t.Fatalf("source=%q copy=%q", tb.rows[1].cells[1], tb.rows[2].cells[1])
	}
	press(m, "u", "u")
	if len(tb.rows) != before || len(tb.pendingSQL()) != 0 {
		t.Fatalf("after undo: rows=%d sql=%v", len(tb.rows), tb.pendingSQL())
	}
}

func TestDuplicateRowLeavesOutWhatCannotBeCopied(t *testing.T) {
	m := offline(t, 120, 30)
	m.table().notCopied = map[int]bool{2: true, 4: true}
	press(m, "d")
	if m.flash != "Duplicated row without id, name, created_at" {
		t.Fatalf("flash = %q", m.flash)
	}
	want := "INSERT INTO users (email, active) VALUES ('user1@example.com', 1);"
	if sql := m.table().pendingSQL(); len(sql) != 1 || sql[0] != want {
		t.Fatalf("sql = %v", sql)
	}
}

func TestDuplicateRowRefusals(t *testing.T) {
	m := offline(t, 120, 30)
	before := len(m.table().rows)
	press(m, "x", "d")
	if len(m.table().rows) != before || !m.failed || !strings.Contains(m.flash, "marked for deletion") {
		t.Fatalf("deleted row: rows=%d flash=%q", len(m.table().rows), m.flash)
	}
	press(m, "u", "2", "d")
	if len(m.table().rows) != before || !strings.Contains(m.flash, "read-only") {
		t.Fatalf("metadata tab: rows=%d flash=%q", len(m.table().rows), m.flash)
	}
	m.setTab(0)
	m.table().pk = -1
	press(m, "d")
	if len(m.table().rows) != before || !strings.Contains(m.flash, "no single-column primary key") {
		t.Fatalf("no key: rows=%d flash=%q", len(m.table().rows), m.flash)
	}
	m.table().pk, m.table().rows = 0, nil
	press(m, "d")
	if len(m.table().rows) != 0 {
		t.Fatalf("empty table: rows=%d", len(m.table().rows))
	}
}

func TestDKeyNoLongerDeletes(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "d")
	if _, _, deletes := m.table().counts(); deletes != 0 {
		t.Fatalf("deletes = %d", deletes)
	}
}

func TestMetadataTabsAreReadOnly(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "3", "e", "x", "n")
	if m.editing || len(m.table().pendingSQL()) != 0 {
		t.Fatal("metadata tab changed data")
	}
	if view := m.View(); !strings.Contains(view, "users_created_idx") {
		t.Fatalf("indexes tab:\n%s", view)
	}
	press(m, "4")
	if !strings.Contains(m.View(), "UNIQUE") {
		t.Fatalf("constraints tab:\n%s", m.View())
	}
}

func TestWriteRefusedWhileGridHasPendingChanges(t *testing.T) {
	m := offline(t, 120, 30)
	press(m, "x", "/")
	m.query.SetValue("DELETE FROM invoices")
	press(m, "ctrl+r")
	if m.screen == screenConfirm || !strings.Contains(m.flash, "Save or undo") {
		t.Fatalf("screen %d flash %q", m.screen, m.flash)
	}
	if len(m.table().pending()) != 1 {
		t.Fatal("pending edits lost")
	}
}

func TestNoTablesDoesNotCrash(t *testing.T) {
	m := offline(t, 120, 30)
	m.tables, m.tableIdx = nil, 0
	press(m, "1", "e", "n", "x", "G")
	if !strings.Contains(m.View(), "no tables") {
		t.Fatalf("view:\n%s", m.View())
	}
}

func TestIsReadOnly(t *testing.T) {
	cases := map[string]bool{
		"SELECT 1":                             true,
		"  select 1;  ":                        true,
		"-- note\nSELECT 1":                    true,
		"/* c */ SELECT ';' , 'DROP TABLE x'":  true,
		"WITH a AS (SELECT 1) SELECT * FROM a": true,
		"WITH a AS (SELECT replace('x','y','z')) SELECT * FROM a": true,
		"EXPLAIN SELECT 1":                       true,
		"DELETE FROM users":                      false,
		"SELECT 1; DELETE FROM users":            false,
		"WITH a AS (SELECT 1) DELETE FROM users": false,
		"PRAGMA table_info(users)":               false,
		"DROP TABLE users":                       false,
		"-- only a comment":                      false,
	}
	for q, want := range cases {
		for _, d := range []dialect{dMySQL, dPostgres} {
			if got := d.isReadOnly(q); got != want {
				t.Errorf("%d isReadOnly(%q) = %v", d, q, got)
			}
		}
	}
}

func TestAddConnectionForm(t *testing.T) {
	m := sized(t, 120, 30)
	before := len(m.conns)
	press(m, "n", "ctrl+s")
	if m.screen != screenConn || m.formOK || m.formMsg == "" {
		t.Fatal("empty form should fail validation")
	}
	press(m, "my-db", "tab", "l", "tab", "tab", "tab", "tab", "tab", "shop")
	if e := m.validateForm(); e != "" {
		t.Fatalf("validation: %s", e)
	}
	press(m, "ctrl+s")
	got := m.conns[len(m.conns)-1]
	if len(m.conns) != before+1 || got.name != "my-db" || got.kind != "Postgres" || got.port != "5432" || got.database != "shop" {
		t.Fatalf("connection = %+v", got)
	}
}

// n means a new connection in the sidebar and a new row in the grid; a does nothing.
func TestNewConnectionKey(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "a")
	if m.screen == screenConn {
		t.Fatal("a opened the connection form")
	}
	press(m, "tab", "n")
	if m.screen == screenConn {
		t.Fatal("n in the grid opened the connection form")
	}
	press(m, "tab", "n")
	if m.screen != screenConn {
		t.Fatal("n in the sidebar did not open the connection form")
	}
}

func TestFormOffersOnlyMySQLAndPostgres(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "n", "my-db", "tab")
	for _, want := range []string{"Postgres", "3306", "Password", "Database"} {
		if !strings.Contains(m.View(), want) {
			t.Fatalf("missing %q in view:\n%s", want, m.View())
		}
	}
	press(m, "l")
	if m.form[inPort].Value() != "5432" || connTypes[m.formType] != "Postgres" {
		t.Fatalf("type %s port %s", connTypes[m.formType], m.form[inPort].Value())
	}
	press(m, "l")
	if m.form[inPort].Value() != "3306" || connTypes[m.formType] != "MySQL" {
		t.Fatalf("type %s port %s", connTypes[m.formType], m.form[inPort].Value())
	}
}

func TestDatabaseIsOptional(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "n", "my-db")
	if e := m.validateForm(); e != "" {
		t.Fatalf("MySQL without database: %s", e)
	}
	press(m, "tab", "l")
	if e := m.validateForm(); e != "" {
		t.Fatalf("Postgres without database: %s", e)
	}
}

// Every screen must fit the terminal, or the UI breaks when rendered.
func TestViewsFitTerminal(t *testing.T) {
	for _, size := range [][2]int{{70, 18}, {100, 24}, {200, 60}} {
		for name, setup := range map[string]func(m *model){
			"main": func(m *model) {},
			"none": func(m *model) {
				m.conns, m.activeConn, m.tables, m.db = nil, -1, nil, nil
			},
			"tabs": func(m *model) { press(m, "3") },
			"edit": func(m *model) { press(m, "e") },
			"save": func(m *model) { press(m, "x", "ctrl+s") },
			"form": func(m *model) { press(m, "tab", "n") },
			"sql":  func(m *model) { press(m, "/") },
			"suggest": func(m *model) {
				long := "s" + strings.Repeat("x", 300)
				m.tables = append(m.tables, &dbTable{d: dPostgres, schema: "public", base: long, name: long})
				press(m, "/")
				m.query.SetValue("")
				press(m, "s")
			},
			"scroll": func(m *model) { press(m, "G", "l", "l", "l", "l") },
			"search": func(m *model) { press(m, "f", strings.Repeat("user", 40)) },
			"browse": func(m *model) {
				m.browsing, m.schemas, m.schema = true, []string{strings.Repeat("long", 40), "a", "b"}, "a"
				m.focus = focusSidebar
				m.selectSchemaRow(0)
			},
			"closed schema": func(m *model) {
				m.browsing, m.schemas, m.schema, m.tables = true, []string{"a", "b"}, "", nil
			},
			"results": func(m *model) {
				m.setTab(resultsTab)
				m.resultGrid = grid{headers: m.table().columns, rows: [][]string{m.table().rows[0].cells}}
			},
			"error": func(m *model) {
				m.setTab(resultsTab)
				m.resultMsg, m.resultFailed = strings.Repeat("nope_", 200), true
			},
			"confirm": func(m *model) {
				press(m, "/")
				m.query.SetValue(strings.Repeat("DELETE FROM users WHERE id = 1 AND 1 = 1;\n", 60))
				press(m, "ctrl+r")
			},
		} {
			m := offline(t, size[0], size[1])
			setup(m)
			view := m.View()
			if w := lipgloss.Width(view); w > size[0] {
				t.Errorf("%s at %v: width %d", name, size, w)
			}
			if h := lipgloss.Height(view); h > size[1] {
				t.Errorf("%s at %v: height %d", name, size, h)
			}
		}
	}
}

func TestReadOnlyFormSavesTheChoice(t *testing.T) {
	m := sized(t, 120, 30)
	m.openForm()
	press(m, "p", "shift+tab", " ")
	if !strings.Contains(m.View(), "[x] yes") {
		t.Fatalf("no ticked box in view:\n%s", m.View())
	}
	press(m, "ctrl+s")
	if len(m.conns) != 1 || !m.conns[0].readOnly {
		t.Fatalf("saved %+v, flash %q", m.conns, m.flash)
	}
	m.openForm()
	if m.formReadOnly {
		t.Fatal("a new form starts read-only")
	}
}

func TestReadOnlyIsTaggedAndNotToggledInTheSidebar(t *testing.T) {
	m := sized(t, 120, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432", readOnly: true}}
	m.focus = focusSidebar
	if !strings.Contains(m.View(), "prod") || !strings.Contains(m.View(), readOnlyTag) {
		t.Fatalf("no tag in view:\n%s", m.View())
	}
	press(m, "r")
	if !m.conns[0].readOnly {
		t.Fatal("r changed the setting")
	}
}

func TestReadOnlyRefusesGridAndSchemaEdits(t *testing.T) {
	m := sized(t, 120, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", readOnly: true}}
	m.activeConn = 0
	m.tables = []*dbTable{fixtureTable("t", []string{"id"}, 1, func(int) []string { return []string{"1"} })}
	m.tables[0].pk = 0
	m.schemas, m.schema, m.browsing = []string{"public"}, "public", true
	m.focus = focusGrid
	for _, key := range []string{"e", "n", "x"} {
		press(m, key)
		if m.editing || m.hasPending() || !m.failed || !strings.Contains(m.flash, "read-only") {
			t.Fatalf("%s: editing %v, pending %v, flash %q", key, m.editing, m.hasPending(), m.flash)
		}
	}
	if m.newSchema(); m.screen != screenMain {
		t.Fatalf("new schema reached screen %v", m.screen)
	}
	if m.dropSchema("public"); m.screen != screenMain {
		t.Fatalf("drop schema reached screen %v", m.screen)
	}
}

func TestEditFormIsTitledAndNewFormIsNot(t *testing.T) {
	m := sized(t, 120, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432"}}
	m.focus = focusSidebar
	press(m, "e")
	if !strings.Contains(m.View(), "Edit connection") || m.formType != 1 {
		t.Fatalf("type %d, view:\n%s", m.formType, m.View())
	}
	press(m, "esc", "n")
	if !strings.Contains(m.View(), "New connection") || m.formEdit != -1 {
		t.Fatalf("edit %d, view:\n%s", m.formEdit, m.View())
	}
}

func TestEditRefusedWithPendingChanges(t *testing.T) {
	m := sized(t, 120, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432"}}
	m.activeConn = 0
	m.tables = []*dbTable{fixtureTable("t", []string{"id"}, 1, func(int) []string { return []string{"1"} })}
	m.tables[0].pk = 0
	m.focus = focusGrid
	press(m, "n")
	if !m.hasPending() {
		t.Fatal("no pending row")
	}
	m.focus = focusSidebar
	m.selectConnRow(0)
	press(m, "e")
	if m.screen != screenMain || !m.failed {
		t.Fatalf("screen %v, flash %q", m.screen, m.flash)
	}
}

func TestStatusKeysFollowFocus(t *testing.T) {
	m := sized(t, 200, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432"}}
	m.activeConn = 0
	m.tables = []*dbTable{fixtureTable("t", []string{"id"}, 1, func(int) []string { return []string{"1"} })}
	m.focus = focusSidebar
	check := func(want, not []string) {
		t.Helper()
		status := m.viewStatus()
		for _, s := range want {
			if !strings.Contains(status, s) {
				t.Errorf("missing %q in %q", s, status)
			}
		}
		for _, s := range not {
			if strings.Contains(status, s) {
				t.Errorf("unexpected %q in %q", s, status)
			}
		}
	}
	check([]string{"connect", "edit", "remove", "tab grid"}, []string{"delete", "undo", "save", "tabs"})
	press(m, "down")
	check([]string{"open", "new connection", "tab grid"}, []string{"edit", "remove", "delete", "undo"})
	press(m, "tab")
	check([]string{"edit", "delete", "undo", "save", "tabs", "tab sidebar"}, []string{"connect", "remove", "tab grid"})
}

func TestSidebarHasNoKeyHelp(t *testing.T) {
	m := sized(t, 120, 30)
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432"}}
	m.focus = focusSidebar
	if s := m.viewSidebar(); strings.Contains(s, "n new") || strings.Contains(s, "remove") {
		t.Fatalf("sidebar:\n%s", s)
	}
}

func TestSidebarUsesFreedRowsWithoutOverflow(t *testing.T) {
	m := sized(t, 120, 20)
	for i := 0; i < 40; i++ {
		m.tables = append(m.tables, fixtureTable(fmt.Sprintf("t%02d", i), []string{"id"}, 0, func(int) []string { return nil }))
	}
	m.conns = []connection{{name: "prod", kind: "Postgres", host: "h", port: "5432"}}
	m.activeConn = 0
	m.focus = focusSidebar
	press(m, "down")
	if got := lipgloss.Height(m.viewSidebar()); got != 18 {
		t.Fatalf("sidebar height %d, want 18:\n%s", got, m.viewSidebar())
	}
	if !strings.Contains(m.viewSidebar(), "t12") {
		t.Fatalf("freed rows unused:\n%s", m.viewSidebar())
	}
}

func TestColumnsUseTheRoomTheScreenHas(t *testing.T) {
	long := "a description that is longer than twenty-six characters"
	g := grid{headers: []string{"id", "text"}, rows: [][]string{{"1", long}}}

	// Room for everything: nothing is cut.
	if got := columnWidths(g, 100); got[0] != 2 || got[1] != len(long) {
		t.Fatalf("wide screen: widths=%v", got)
	}
	// Some room: the cut column takes all of it.
	inner := markerWidth + 2 + sepWidth + 40 + sepWidth
	if got := columnWidths(g, inner); got[1] != 40 {
		t.Fatalf("narrow screen: widths=%v", got)
	}
	// Too many columns to fit: each is cut to narrowCell, as before.
	var many grid
	for c := 0; c < 10; c++ {
		many.headers = append(many.headers, fmt.Sprint("c", c))
	}
	many.rows = [][]string{make([]string, 10)}
	for c := range many.rows[0] {
		many.rows[0][c] = long
	}
	for c, w := range columnWidths(many, 100) {
		if w != narrowCell {
			t.Fatalf("many columns: column %d is %d wide", c, w)
		}
	}

	// The grid shows the whole value.
	m := offline(t, 160, 30)
	m.tables[2].rows[0].cells[1] = long
	if v := m.View(); !strings.Contains(v, long) {
		t.Fatalf("value cut on a wide screen:\n%s", v)
	}
}

func TestLeftGoesUpTheSidebarALevelAtATime(t *testing.T) {
	m := offlineBrowsing(t, 120, 30)
	m.conns = append(m.conns, connection{name: "other", kind: "Postgres"})
	at := func() sideItem { return m.sideItems()[m.sideCursor] }

	// From a table to the schema it is listed under.
	m.sideCursor = 4 // orders, under shop
	press(m, "left")
	if it := at(); it.schema != 1 || m.schema != "shop" {
		t.Fatalf("cursor on %+v, schema %q", it, m.schema)
	}
	// On the open schema, left closes it.
	press(m, "left")
	if it := at(); it.schema != 1 || m.schema != "" || len(sidebarTables(m)) != 0 {
		t.Fatalf("cursor on %+v, schema %q, tables %v", it, m.schema, sidebarTables(m))
	}
	// On a closed schema, left goes to the connection.
	press(m, "left")
	if it := at(); !it.isConn() || it.conn != 0 {
		t.Fatalf("cursor on %+v", it)
	}
	// On the connection, left folds its list but keeps it connected.
	press(m, "left")
	if got := len(m.sideItems()); got != 2 || !m.conns[0].connected || m.activeConn != 0 {
		t.Fatalf("items %v, connected %v", m.sideItems(), m.conns[0].connected)
	}
	if view := m.View(); strings.Contains(view, "crm") || strings.Contains(view, "▾") {
		t.Fatalf("view:\n%s", view)
	}
	press(m, "left")
	if it := at(); !it.isConn() || it.conn != 0 {
		t.Fatalf("cursor on %+v", it)
	}
	// Right unfolds it again.
	press(m, "right")
	if got := len(m.sideItems()); got != 5 {
		t.Fatalf("items %v", m.sideItems())
	}
}

func TestLeftFromATableWithoutSchemasGoesToTheConnection(t *testing.T) {
	m := offline(t, 120, 30)
	m.focus = focusSidebar
	press(m, "left")
	if it := m.sideItems()[m.sideCursor]; !it.isConn() {
		t.Fatalf("cursor on %+v", it)
	}
	// Searching shows the folded tables again.
	press(m, "left", "f", "ord")
	if got := fmt.Sprint(sidebarTables(m)); got != "[orders]" {
		t.Fatalf("tables = %s", got)
	}
}
