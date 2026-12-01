package tui

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"cubby/internal/db"
)

func TestRecentJoinsComeFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.json")
	if _, err := saveConnections(path, []db.Connection{{Name: "one"}, {Name: "two"}}, nil); err != nil {
		t.Fatal(err)
	}
	m := typing(t, "")
	m.restoreConns(path)
	m.conns[0].Connected = true
	m.tables, m.activeConn = joinTables(), 0
	pick := func(typed, want string) {
		t.Helper()
		m.query.SetValue("")
		press(m, typed)
		i := slices.Index(offered(m), want)
		if i < 0 {
			t.Fatalf("%q does not offer %q: %v", typed, want, offered(m))
		}
		m.suggIdx = i
		m.Update(tea.KeyMsg{Type: tea.KeyTab})
		if got := m.query.Value(); got != typed+want {
			t.Fatalf("accepted %q", got)
		}
	}
	first := func(typed string) string {
		t.Helper()
		m.query.SetValue("")
		press(m, typed)
		if items := offered(m); len(items) > 0 {
			return items[0]
		}
		return ""
	}

	const orders = "orders ON orders.user_id = users.id"
	if got := first("SELECT * FROM users JOIN "); got == orders {
		t.Fatal("orders comes first before it is picked")
	}
	pick("SELECT * FROM users JOIN ", orders)
	if got := first("SELECT * FROM users JOIN "); got != orders {
		t.Fatalf("after picking orders, first = %q", got)
	}
	// The history is the table's, whatever the alias, and a name typed still ranks first.
	if got := first("select * from users u join "); got != "orders on orders.user_id = u.id" {
		t.Fatalf("with an alias, first = %q", got)
	}
	if got := first("SELECT * FROM users JOIN org"); !strings.HasPrefix(got, "organisations") {
		t.Fatalf("typing org, first = %q", got)
	}
	// Another connection has its own history.
	m.activeConn, m.conns[1].Connected = 1, true
	if got := first("SELECT * FROM users JOIN "); got == "" || got == orders {
		t.Fatal("history leaked to another connection")
	}

	// It survives a restart, newest first.
	m.activeConn = 0
	pick("SELECT * FROM users JOIN ", "organisations ON organisations.id = users.organisation_id")
	again := sized(t, 120, 30)
	again.restoreConns(path)
	want := joinHistory{"public.users": {
		"public.organisations(id)=(organisation_id)",
		"public.orders(user_id)=(id)",
	}}
	if !reflect.DeepEqual(again.joins["one"], want) {
		t.Fatalf("saved %v", again.joins)
	}
	if info, err := os.Stat(filepath.Join(dir, "joins.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("joins.json: %v %v", info, err)
	}
}

func TestJoinHistoryKeepsTheNewest(t *testing.T) {
	h := joinHistory{}
	for i := range joinsKept + 3 {
		h.add(joinLink{"public.a", string(rune('a' + i))})
	}
	h.add(joinLink{"public.a", "e"})
	got := h["public.a"]
	if len(got) != joinsKept || got[0] != "e" || got[1] != "m" || slices.Index(got[1:], "e") >= 0 {
		t.Fatalf("got %v", got)
	}
}
