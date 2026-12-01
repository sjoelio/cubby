package tui

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A driver sees only that the connection ended, so the reason must come from ssh. The
// host does not resolve here: Postgres would fail on that first if it looked it up.
func TestConnectReportsWhySSHFailed(t *testing.T) {
	for _, kind := range connTypes {
		t.Run(kind, func(t *testing.T) {
			args := fakeSSH(t, "echo 'Permission denied (publickey).' >&2; exit 255")
			db, err := openConnection(connection{kind: kind, host: "db.invalid", port: "1234", user: "me", ssh: "bastion"})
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

// Both drivers that connectionDSN names must be registered, which takes an import
// that nothing else refers to.
func TestDriversRegistered(t *testing.T) {
	for _, kind := range connTypes {
		driver, _, err := connectionDSN(connection{kind: kind, host: "localhost", port: "1"})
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
