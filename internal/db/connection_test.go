package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cubby/internal/sqltext"
)

// A driver sees only that the connection ended, so the reason must come from ssh. The
// host does not resolve here: Postgres would fail on that first if it looked it up.
func TestConnectReportsWhySSHFailed(t *testing.T) {
	for _, kind := range []string{"MySQL", "Postgres"} {
		t.Run(kind, func(t *testing.T) {
			args := fakeSSH(t, "echo 'Permission denied (publickey).' >&2; exit 255")
			db, err := OpenConnection(Connection{Kind: kind, Host: "db.invalid", Port: "1234", User: "me", SSH: "bastion"})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err = db.PingContext(ctx)
			if err == nil || !strings.HasPrefix(err.Error(), "ssh: Permission denied (publickey).") {
				t.Fatalf("error: %v", err)
			}
			if got := strings.Join(readArgs(t, args), " "); !strings.Contains(got, "-W db.invalid:1234 -- bastion") || !strings.Contains(got, "BatchMode=yes") {
				t.Fatalf("args %s", got)
			}
		})
	}
}

// Both drivers that ConnectionDSN names must be registered, which takes an import
// that nothing else refers to.
func TestDriversRegistered(t *testing.T) {
	for _, kind := range []string{"MySQL", "Postgres"} {
		driver, _, err := ConnectionDSN(Connection{Kind: kind, Host: "localhost", Port: "1"})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if !slices.Contains(sql.Drivers(), driver) {
			t.Errorf("%s: driver %q is not registered", kind, driver)
		}
	}
}

// fakeSSH puts a shell script named ssh first on PATH and returns the file where it
// records its arguments, one per line.
func fakeSSH(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	body := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\" >> '" + args + "'; done\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return args
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// A database's session keeps everything of the connection but the database.
func TestOpenDatabaseChangesOnlyTheDatabase(t *testing.T) {
	c := Connection{Kind: "Postgres", Host: "db", Port: "5433", User: "me", Password: "pw", Options: "sslmode=disable", SSH: "jump", ReadOnly: true}
	s, err := OpenDatabase(c, "my db?")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Databases || s.Database != "my db?" {
		t.Fatalf("databases=%v database=%q", s.Databases, s.Database)
	}
	if s.tunnel == nil || s.tunnel.Dest != "jump" {
		t.Fatalf("tunnel = %+v", s.tunnel)
	}
	if s.guard != sqltext.Postgres.ReadOnlySQL() {
		t.Fatalf("guard = %q", s.guard)
	}
	named := c
	named.Database = "my db?"
	_, dsn, err := ConnectionDSN(named)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/my%20db%3F", "db:5433", "me:pw@", "sslmode=disable"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("dsn %q lacks %q", dsn, want)
		}
	}
	// Without a database, connect to postgres, not the one named after the user.
	if _, dsn, err = ConnectionDSN(c); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "db:5433/postgres?") {
		t.Errorf("dsn %q does not name postgres", dsn)
	}
}

func TestConnectionDSN(t *testing.T) {
	secret := `p@ss:w/rd?&#%`
	cases := []struct {
		c      Connection
		driver string
		has    []string
	}{
		{
			Connection{Kind: "Postgres", Host: "db", Port: "5432", User: "me", Password: secret, Database: "shop"},
			"pgx",
			[]string{"sslmode=prefer", "simple_protocol", "db:5432", "/shop"},
		},
		{
			Connection{Kind: "Postgres", Host: "::1", Port: "5432", Options: "sslmode=verify-full&sslrootcert=/ca.pem"},
			"pgx",
			[]string{"sslmode=verify-full", "[::1]:5432", "sslrootcert=%2Fca.pem"},
		},
		{
			Connection{Kind: "MySQL", Host: "db", Port: "3306", User: "me", Password: secret, Database: "shop", Options: "tls=true"},
			"mysql",
			[]string{"tcp(db:3306)/shop", "clientFoundRows=true", "tls=preferred", "tls=true"},
		},
	}
	for _, c := range cases {
		driver, dsn, err := ConnectionDSN(c.c)
		if err != nil {
			t.Fatalf("%s: %v", c.c.Kind, err)
		}
		if driver != c.driver {
			t.Errorf("%s driver = %s", c.c.Kind, driver)
		}
		for _, want := range c.has {
			if !strings.Contains(dsn, want) {
				t.Errorf("%s dsn %q lacks %q", c.c.Kind, dsn, want)
			}
		}
	}
	if _, _, err := ConnectionDSN(Connection{Kind: "Postgres", Options: "a=%zz"}); err == nil {
		t.Error("bad options were accepted")
	}
}

func TestOnlyPostgresWithoutADatabaseBrowsesDatabases(t *testing.T) {
	cases := []struct {
		c    Connection
		want bool
	}{
		{Connection{Kind: "Postgres"}, true},
		{Connection{Kind: "Postgres", Database: "shop"}, false},
		{Connection{Kind: "MySQL"}, false},
		{Connection{Kind: "MySQL", Database: "shop"}, false},
	}
	for _, tc := range cases {
		if got := BrowsesDatabases(tc.c); got != tc.want {
			t.Errorf("%s %q: got %v", tc.c.Kind, tc.c.Database, got)
		}
		s, err := OpenConnection(tc.c)
		if err != nil {
			t.Fatal(err)
		}
		if s.Databases != tc.want || s.Database != "" {
			t.Errorf("%s %q: session databases=%v database=%q", tc.c.Kind, tc.c.Database, s.Databases, s.Database)
		}
		s.Close()
	}
}
