package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectionsPathIsInDotConfig(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	path, err := connectionsPath()
	if err != nil {
		t.Fatal(err)
	}
	if path != "/home/me/.config/dbtui/connections.json" {
		t.Fatalf("path %q", path)
	}
}

func TestConnectionsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "dir", "connections.json")
	want := []connection{
		{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: " p w ", database: "shop", options: "sslmode=disable", ssh: "me@bastion", readOnly: true},
		{name: "b", kind: "MySQL", host: "h", port: "3306"},
	}
	if err := saveConnections(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadConnections(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
}

func TestConnectionsFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	// A loose mode on an existing file must not survive the next save.
	if err := os.WriteFile(path, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveConnections(path, []connection{{name: "a", password: "secret"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode %o", mode)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v", entries)
	}
}

func TestMissingConnectionsFileIsEmpty(t *testing.T) {
	m := newModel()
	path := filepath.Join(t.TempDir(), "connections.json")
	m.restoreConns(path)
	if m.failed || len(m.conns) != 0 || m.connsPath != path {
		t.Fatalf("failed=%v conns=%v path=%q", m.failed, m.conns, m.connsPath)
	}
}

func TestUnreadableConnectionsFileIsNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel()
	m.restoreConns(path)
	if !m.failed || !strings.Contains(m.flash, "will not be saved") {
		t.Fatalf("flash %q", m.flash)
	}
	m.conns = append(m.conns, connection{name: "a"})
	m.persistConns()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{broken" {
		t.Fatalf("file overwritten: %s", data)
	}
}

func TestFormAndRemoveUpdateTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	m.openForm()
	m.form[inName].SetValue("first")
	m.form[inHost].SetValue("db")
	m.form[inPass].SetValue("secret")
	press(m, "ctrl+s")
	if m.screen != screenMain {
		t.Fatalf("form stayed open: %q", m.formMsg)
	}

	reopened := newModel()
	reopened.restoreConns(path)
	if len(reopened.conns) != 1 || reopened.conns[0].name != "first" || reopened.conns[0].password != "secret" {
		t.Fatalf("after add: %+v", reopened.conns)
	}
	if !strings.Contains(reopened.flash, "Loaded saved") {
		t.Fatalf("flash %q", reopened.flash)
	}

	press(reopened, "x")
	again := newModel()
	again.restoreConns(path)
	if len(again.conns) != 0 {
		t.Fatalf("after remove: %+v", again.conns)
	}
}

func TestDuplicateConnectionCopiesSettingsNotTheSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	source := connection{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: " p w ", database: "shop", options: "sslmode=disable", ssh: "me@bastion", readOnly: true}
	active := source
	active.connected, active.db = true, &session{}
	m.conns = []connection{active, {name: "b", kind: "MySQL", host: "h", port: "3306"}}
	m.activeConn, m.db, m.focus = 0, active.db, focusSidebar
	m.selectConnRow(0)

	press(m, "d")
	want := source
	want.name = "a copy"
	if len(m.conns) != 3 || m.conns[2] != want {
		t.Fatalf("conns = %+v", m.conns)
	}
	if m.activeConn != 0 || m.db != active.db || !m.conns[0].connected {
		t.Fatalf("active=%d conns=%+v", m.activeConn, m.conns)
	}
	if it := m.sideItems()[m.sideCursor]; !it.isConn() || it.conn != 2 {
		t.Fatalf("cursor on %+v", it)
	}
	if m.flash != "Added a copy: press enter to connect" {
		t.Fatalf("flash = %q", m.flash)
	}
	got, err := loadConnections(path)
	if err != nil || len(got) != 3 || got[2] != want {
		t.Fatalf("file holds %+v, %v", got, err)
	}

	m.selectConnRow(0)
	press(m, "d")
	m.selectConnRow(0)
	press(m, "d")
	if m.conns[3].name != "a copy 2" || m.conns[4].name != "a copy 3" {
		t.Fatalf("conns = %+v", m.conns)
	}
}

func TestEditUpdatesTheConnectionAndFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	want := connection{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: " p w ", database: "shop", options: "sslmode=disable", ssh: "me@bastion", readOnly: true}
	m.conns = []connection{{name: "first", kind: "MySQL", host: "h", port: "3306"}, want}
	m.focus = focusSidebar
	m.selectConnRow(1)

	press(m, "e")
	if m.screen != screenConn || m.formConnection() != want {
		t.Fatalf("form shows %+v", m.formConnection())
	}
	press(m, "esc")
	if m.conns[1] != want {
		t.Fatalf("esc changed %+v", m.conns[1])
	}

	press(m, "e")
	m.form[inHost].SetValue("other")
	press(m, "shift+tab", " ", "ctrl+s")
	want.host, want.readOnly = "other", false
	if m.screen != screenMain || len(m.conns) != 2 || m.conns[1] != want {
		t.Fatalf("after save: %+v, %q", m.conns, m.formMsg)
	}
	got, err := loadConnections(path)
	if err != nil || len(got) != 2 || got[1] != want {
		t.Fatalf("file holds %+v, %v", got, err)
	}
}
