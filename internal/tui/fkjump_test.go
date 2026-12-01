package tui

import (
	"strings"
	"testing"

	"cubby/internal/db"
)

// withOrderKey gives the offline tables the key orders.user_id -> users.id, and puts
// the cursor on the user_id of the order in row at.
func withOrderKey(t *testing.T, at int) *model {
	t.Helper()
	m := offline(t, 160, 30)
	key := db.ForeignKey{Schema: "public", Table: "orders", Columns: []string{"user_id"}, RefSchema: "public", RefTable: "users", RefColumns: []string{"id"}}
	m.tables[1].ForeignKeys = []db.ForeignKey{key}
	m.tables[2].ForeignKeys = []db.ForeignKey{key}
	m.tableIdx, m.tab, m.rowCursor, m.colCursor = 1, 0, at, 1
	return m
}

func TestFollowingAKeyLandsOnTheReferencedRow(t *testing.T) {
	m := withOrderKey(t, 11) // order 12 belongs to user 2
	if s := m.viewStatus(); !strings.Contains(s, "go to users") {
		t.Fatalf("status %q", s)
	}
	press(m, "o")
	if m.failed || m.table().Name != "users" || m.tab != 0 {
		t.Fatalf("table %s tab %d: %s", m.table().Name, m.tab, m.flash)
	}
	if got := m.table().Rows[m.rowCursor].Cells[0]; got != "2" || m.colCursor != 0 {
		t.Fatalf("row %s, column %d", got, m.colCursor)
	}
	if it := m.sideItems()[m.sideCursor]; it.table != 2 {
		t.Fatalf("sidebar on %+v", it)
	}
	// The key is from orders, so a users column has nothing to follow.
	if s := m.viewStatus(); strings.Contains(s, "go to") {
		t.Fatalf("status %q", s)
	}
	press(m, "o")
	if !strings.Contains(m.flash, "Not a foreign key") || m.table().Name != "users" {
		t.Fatalf("flash %q on %s", m.flash, m.table().Name)
	}
}

func TestFollowingAKeyFollowsAnUnsavedEdit(t *testing.T) {
	m := withOrderKey(t, 0)
	m.tables[1].Rows[0].Cells[1] = "7"
	press(m, "o")
	if got := m.table().Rows[m.rowCursor].Cells[0]; m.table().Name != "users" || got != "7" {
		t.Fatalf("%s row %s: %s", m.table().Name, got, m.flash)
	}
}

func TestFollowingAKeyShowsTheTableHiddenBySearch(t *testing.T) {
	m := withOrderKey(t, 0)
	m.search.SetValue("ord")
	press(m, "o")
	if m.search.Value() != "" || m.sideItems()[m.sideCursor].table != 2 {
		t.Fatalf("search %q, sidebar on %+v", m.search.Value(), m.sideItems()[m.sideCursor])
	}
}

func TestFollowingAKeyThatFindsNothing(t *testing.T) {
	for _, tc := range []struct {
		name, value, flash string
		moves              bool
	}{
		{"NULL", "NULL", "user_id is NULL", false},
		{"missing row", "99", "No row in users has id = 99", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := withOrderKey(t, 0)
			m.tables[1].Rows[0].Cells[1] = tc.value
			press(m, "o")
			if !strings.Contains(m.flash, tc.flash) {
				t.Fatalf("flash %q, want %q", m.flash, tc.flash)
			}
			if got := m.table().Name == "users"; got != tc.moves {
				t.Fatalf("on %s", m.table().Name)
			}
		})
	}
}

func TestFollowingAKeyToATableNotListed(t *testing.T) {
	m := withOrderKey(t, 0)
	m.tables[1].ForeignKeys[0].RefSchema = "crm"
	press(m, "o")
	if !m.failed || !strings.Contains(m.flash, "users is not listed") || m.table().Name != "orders" {
		t.Fatalf("flash %q on %s", m.flash, m.table().Name)
	}
	m = withOrderKey(t, 0)
	m.browsing, m.schemas, m.schema = true, []string{"crm", "public"}, "public"
	m.tables[1].ForeignKeys[0].RefSchema = "crm"
	press(m, "o")
	if !strings.Contains(m.flash, "in schema crm") {
		t.Fatalf("flash %q", m.flash)
	}
}

func TestFollowingACompositeKeyMatchesEveryColumn(t *testing.T) {
	m := offline(t, 160, 30)
	lines := fixtureTable("lines", []string{"order_id", "line", "qty"}, 4, func(i int) []string {
		return []string{[]string{"1", "1", "2", "2"}[i], []string{"1", "2", "1", "2"}[i], "3"}
	})
	notes := fixtureTable("notes", []string{"id", "order_id", "line"}, 1, func(int) []string { return []string{"1", "2", "1"} })
	key := db.ForeignKey{Schema: "public", Table: "notes", Columns: []string{"order_id", "line"}, RefSchema: "public", RefTable: "lines", RefColumns: []string{"order_id", "line"}}
	notes.ForeignKeys = []db.ForeignKey{key}
	m.tables = append(m.tables, lines, notes)
	m.tableIdx, m.colCursor = 4, 2
	press(m, "o")
	if m.table() != lines || m.rowCursor != 2 || m.colCursor != 0 {
		t.Fatalf("%s row %d column %d: %s", m.table().Name, m.rowCursor, m.colCursor, m.flash)
	}
}

func TestBackReturnsToWhereTheKeyWasFollowed(t *testing.T) {
	m := withOrderKey(t, 11)
	if s := m.viewStatus(); strings.Contains(s, "back") {
		t.Fatalf("status %q", s)
	}
	press(m, "o")
	if s := m.viewStatus(); !strings.Contains(s, "O back") {
		t.Fatalf("status %q", s)
	}
	press(m, "O")
	if m.table().Name != "orders" || m.rowCursor != 11 || m.colCursor != 1 || m.tab != 0 {
		t.Fatalf("%s row %d column %d tab %d: %s", m.table().Name, m.rowCursor, m.colCursor, m.tab, m.flash)
	}
	if it := m.sideItems()[m.sideCursor]; it.table != 1 {
		t.Fatalf("sidebar on %+v", it)
	}
	press(m, "O")
	if !strings.Contains(m.flash, "Nothing to go back to") || m.table().Name != "orders" {
		t.Fatalf("flash %q on %s", m.flash, m.table().Name)
	}
}

func TestBackRetracesSeveralJumps(t *testing.T) {
	m := withOrderKey(t, 11)
	press(m, "o") // to user 2
	m.tableIdx, m.rowCursor, m.colCursor = 1, 4, 1
	press(m, "o") // from order 5 to user 5
	press(m, "O")
	if m.table().Name != "orders" || m.rowCursor != 4 {
		t.Fatalf("%s row %d", m.table().Name, m.rowCursor)
	}
	press(m, "O")
	if m.table().Name != "orders" || m.rowCursor != 11 || len(m.jumps) != 0 {
		t.Fatalf("%s row %d, %d left", m.table().Name, m.rowCursor, len(m.jumps))
	}
}

func TestBackFindsTheRowByItsKeyAfterARowMoved(t *testing.T) {
	m := withOrderKey(t, 11)
	press(m, "o")
	orders := m.tables[1]
	orders.Rows = orders.Rows[1:] // as if order 1 was deleted and the table reread
	press(m, "O")
	if got := orders.Rows[m.rowCursor].Cells[0]; got != "12" {
		t.Fatalf("on order %s", got)
	}
}

func TestBackToATableNoLongerListed(t *testing.T) {
	m := withOrderKey(t, 11)
	press(m, "o")
	m.tables = []*db.Table{m.tables[0], m.tables[2]}
	m.tableIdx = 1
	press(m, "O")
	if !m.failed || !strings.Contains(m.flash, "orders is no longer listed") || len(m.jumps) != 0 {
		t.Fatalf("flash %q, %d left", m.flash, len(m.jumps))
	}
}
