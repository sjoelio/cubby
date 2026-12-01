package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"cubby/internal/db"
)

func TestConnectionsPathIsInDotConfig(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	path, err := ConnectionsPath()
	if err != nil {
		t.Fatal(err)
	}
	if path != "/home/me/.config/cubby/connections.json" {
		t.Fatalf("path %q", path)
	}
}

func TestConnectionsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "dir", "connections.json")
	want := []db.Connection{
		{Name: "a", Kind: "Postgres", Host: "db", Port: "5432", User: "me", Password: " p w ", Database: "shop", Options: "sslmode=disable", SSH: "me@bastion", ReadOnly: true},
		{Name: "b", Kind: "MySQL", Host: "h", Port: "3306"},
	}
	if _, err := SaveConnections(path, want, nil); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadConnections(path)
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
	if _, err := SaveConnections(path, []db.Connection{{Name: "a", Password: "secret"}}, nil); err != nil {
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

func TestPasswordsAreInTheKeychainNotTheFile(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	c := db.Connection{Name: "a", Kind: "Postgres", Host: "db", Port: "5432", User: "me", Password: "s3cret", Database: "shop"}
	held, err := SaveConnections(path, []db.Connection{c, {Name: "b"}}, nil)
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
	if p, err := keyring.Get(KeychainService, SecretKey(c)); err != nil || p != "s3cret" {
		t.Fatalf("keychain holds %q, %v", p, err)
	}
	if len(held) != 1 || held[SecretKey(c)] != "s3cret" {
		t.Fatalf("held %v", held)
	}
}

func TestChangedConnectionReplacesItsKeychainItem(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	old := db.Connection{Name: "a", Host: "db", Password: "one"}
	held, err := SaveConnections(path, []db.Connection{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	renamed := old
	renamed.Name, renamed.Password = "b", "two"
	if held, err = SaveConnections(path, []db.Connection{renamed}, held); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Get(KeychainService, SecretKey(old)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("old item: %v", err)
	}
	if len(held) != 1 || held[SecretKey(renamed)] != "two" {
		t.Fatalf("held %v", held)
	}
	if held, err = SaveConnections(path, nil, held); err != nil || len(held) != 0 {
		t.Fatalf("held %v, %v", held, err)
	}
	if _, err := keyring.Get(KeychainService, SecretKey(renamed)); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("removed connection's item: %v", err)
	}
}

func TestFailedFileWriteKeepsTheOldItems(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	old := db.Connection{Name: "a", Host: "db", Password: "one"}
	held, err := SaveConnections(path, []db.Connection{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	renamed := old
	renamed.Name = "b"
	// A directory in the file's place makes the rename fail.
	blocked := filepath.Join(t.TempDir(), "connections.json")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConnections(blocked, []db.Connection{renamed}, held); err == nil {
		t.Fatal("saved over a directory")
	}
	got, _, err := LoadConnections(path)
	if err != nil || len(got) != 1 || got[0] != old {
		t.Fatalf("old file gives %+v, %v", got, err)
	}
}

func TestSameKeyDifferentPasswordsStayApart(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	want := []db.Connection{{Name: "a", Host: "db", Password: "one"}, {Name: "a", Host: "db", Password: "two"}}
	if _, err := SaveConnections(path, want, nil); err != nil {
		t.Fatal(err)
	}
	got, _, err := LoadConnections(path)
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestMissingKeychainItemLeavesThePasswordEmpty(t *testing.T) {
	emptyKeychain(t)
	path := filepath.Join(t.TempDir(), "connections.json")
	c := db.Connection{Name: "a", Host: "db", Password: "one"}
	if _, err := SaveConnections(path, []db.Connection{c}, nil); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Delete(KeychainService, SecretKey(c)); err != nil {
		t.Fatal(err)
	}
	got, held, err := LoadConnections(path)
	c.Password = ""
	if err != nil || len(got) != 1 || got[0] != c || len(held) != 0 {
		t.Fatalf("got %+v, %v, %v", got, held, err)
	}
}

func TestLegacyDirMovesOnce(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "cubby", "connections.json")
	if err := MoveLegacyDir(path); err != nil {
		t.Fatalf("nothing to move: %v", err)
	}
	old := filepath.Join(home, ".config", LegacyName)
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "connections.json"), []byte("[]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MoveLegacyDir(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("not moved: %v", err)
	}
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := MoveLegacyDir(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("moved over an existing directory: %v", err)
	}
}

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
