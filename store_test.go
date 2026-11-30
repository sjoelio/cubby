package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// TestMain keeps the tests away from the real keychain.
func TestMain(m *testing.M) {
	keyring.MockInit()
	os.Exit(m.Run())
}

// emptyKeychain gives the test a keychain of its own.
func emptyKeychain(t *testing.T) {
	t.Helper()
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
}

// brokenKeychain makes every keychain call fail.
func brokenKeychain(t *testing.T) {
	t.Helper()
	keyring.MockInitWithError(errors.New("locked"))
	t.Cleanup(keyring.MockInit)
}

func TestConnectionsPathIsInDotConfig(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	path, err := connectionsPath()
	if err != nil {
		t.Fatal(err)
	}
	if path != "/home/me/.config/cubby/connections.json" {
		t.Fatalf("path %q", path)
	}
}

func TestConnectionsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "dir", "connections.json")
	want := []connection{
		{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: " p w ", database: "shop", options: "sslmode=disable", ssh: "me@bastion", readOnly: true},
		{name: "b", kind: "MySQL", host: "h", port: "3306"},
	}
	if _, err := saveConnections(path, want, nil); err != nil {
		t.Fatal(err)
	}
	got, _, err := loadConnections(path)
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
	if _, err := saveConnections(path, []connection{{name: "a", password: "secret"}}, nil); err != nil {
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
	got, _, err := loadConnections(path)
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
	got, _, err := loadConnections(path)
	if err != nil || len(got) != 2 || got[1] != want {
		t.Fatalf("file holds %+v, %v", got, err)
	}
}

func TestPasswordsAreInTheKeychainNotTheFile(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	c := connection{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: "s3cret", database: "shop"}
	held, err := saveConnections(path, []connection{c, {name: "b"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "s3cret") || strings.Count(string(data), `"keychain": true`) != 1 {
		t.Fatalf("file holds %s", data)
	}
	if p, err := keyring.Get(keychainService, secretKey(c)); err != nil || p != "s3cret" {
		t.Fatalf("keychain holds %q, %v", p, err)
	}
	if len(held) != 1 || held[secretKey(c)] != "s3cret" {
		t.Fatalf("held %v", held)
	}
}

func TestChangedConnectionReplacesItsKeychainItem(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	old := connection{name: "a", host: "db", password: "one"}
	held, err := saveConnections(path, []connection{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	renamed := old
	renamed.name, renamed.password = "b", "two"
	if held, err = saveConnections(path, []connection{renamed}, held); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Get(keychainService, secretKey(old)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("old item: %v", err)
	}
	if len(held) != 1 || held[secretKey(renamed)] != "two" {
		t.Fatalf("held %v", held)
	}
	if held, err = saveConnections(path, nil, held); err != nil || len(held) != 0 {
		t.Fatalf("held %v, %v", held, err)
	}
	if _, err := keyring.Get(keychainService, secretKey(renamed)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("removed connection's item: %v", err)
	}
}

func TestFailedFileWriteKeepsTheOldItems(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	old := connection{name: "a", host: "db", password: "one"}
	held, err := saveConnections(path, []connection{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	renamed := old
	renamed.name = "b"
	// A directory in the file's place makes the rename fail.
	blocked := filepath.Join(t.TempDir(), "connections.json")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := saveConnections(blocked, []connection{renamed}, held); err == nil {
		t.Fatal("saved over a directory")
	}
	got, _, err := loadConnections(path)
	if err != nil || len(got) != 1 || got[0] != old {
		t.Fatalf("old file gives %+v, %v", got, err)
	}
}

func TestSameKeyDifferentPasswordsStayApart(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	want := []connection{{name: "a", host: "db", password: "one"}, {name: "a", host: "db", password: "two"}}
	if _, err := saveConnections(path, want, nil); err != nil {
		t.Fatal(err)
	}
	got, _, err := loadConnections(path)
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestMissingKeychainItemLeavesThePasswordEmpty(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	c := connection{name: "a", host: "db", password: "one"}
	if _, err := saveConnections(path, []connection{c}, nil); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Delete(keychainService, secretKey(c)); err != nil {
		t.Fatal(err)
	}
	got, held, err := loadConnections(path)
	c.password = ""
	if err != nil || len(got) != 1 || got[0] != c || len(held) != 0 {
		t.Fatalf("got %+v, %v, %v", got, held, err)
	}
}

func TestBrokenKeychainKeepsPasswordsInTheFile(t *testing.T) {
	brokenKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	m.conns = []connection{{name: "a", host: "db", password: "one"}}
	note := m.persistConns()
	if !strings.Contains(note, "passwords kept in the file: keychain: locked") {
		t.Fatalf("note %q", note)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"password": "one"`) || strings.Contains(string(data), "keychain") {
		t.Fatalf("file holds %s, %v", data, err)
	}
}

func TestUnreadableKeychainStopsSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	emptyKeychain(t)
	if _, err := saveConnections(path, []connection{{name: "a", host: "db", password: "one"}}, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	brokenKeychain(t)
	m := newModel()
	m.restoreConns(path)
	if !m.failed || m.flash != "Connections will not be saved: keychain: locked" || m.connsPath != "" {
		t.Fatalf("flash %q, path %q", m.flash, m.connsPath)
	}
	m.conns = append(m.conns, connection{name: "b"})
	m.persistConns()
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
		t.Fatalf("file changed: %s", after)
	}
}

func TestPlaintextPasswordsMoveIntoTheKeychain(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	old := `[{"name": "a", "kind": "Postgres", "host": "db", "port": "5432", "user": "me", "password": "one", "database": "", "options": "", "ssh": "", "read_only": false}]`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel()
	m.restoreConns(path)
	if m.failed || m.flash != "Moved saved passwords into the keychain: press enter to connect" {
		t.Fatalf("flash %q", m.flash)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "one") {
		t.Fatalf("file holds %s, %v", data, err)
	}
	again := newModel()
	again.restoreConns(path)
	if len(again.conns) != 1 || again.conns[0].password != "one" || again.flash != "Loaded saved connections: press enter to connect" {
		t.Fatalf("conns %+v, flash %q", again.conns, again.flash)
	}
}

func TestLegacyDirMovesOnce(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "cubby", "connections.json")
	if err := moveLegacyDir(path); err != nil {
		t.Fatalf("nothing to move: %v", err)
	}
	old := filepath.Join(home, ".config", legacyName)
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "connections.json"), []byte("[]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := moveLegacyDir(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("not moved: %v", err)
	}
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := moveLegacyDir(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("moved over an existing directory: %v", err)
	}
}

func TestLegacyKeychainItemsMove(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	c := connection{name: "a", kind: "Postgres", host: "db", port: "5432", user: "me", password: "s3cret", database: "shop"}
	if _, err := saveConnections(path, []connection{c}, nil); err != nil {
		t.Fatal(err)
	}
	// As dbtui left it: the item is under the old name only.
	if err := keyring.Delete(keychainService, secretKey(c)); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Set(legacyName, secretKey(c), "s3cret"); err != nil {
		t.Fatal(err)
	}
	m := newModel()
	m.restoreConns(path)
	if m.failed || len(m.conns) != 1 || m.conns[0] != c {
		t.Fatalf("conns %+v, flash %q", m.conns, m.flash)
	}
	if p, err := keyring.Get(keychainService, secretKey(c)); err != nil || p != "s3cret" {
		t.Fatalf("new item %q, %v", p, err)
	}
	if _, err := keyring.Get(legacyName, secretKey(c)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("old item: %v", err)
	}
}
