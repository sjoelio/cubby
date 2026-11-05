package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestTunnelCarriesBytesAndKnowsTheServerAddress(t *testing.T) {
	fakeSSH(t, "exec cat")
	tunnel := &sshTunnel{dest: "bastion"}
	c, err := tunnel.dial("db.internal:5432")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := c.Read(got); err != nil || string(got) != "ping" {
		t.Fatalf("read %q, %v", got, err)
	}
	// pgx dials this address to cancel a query.
	if a := c.RemoteAddr(); a.Network() != "tcp" || a.String() != "db.internal:5432" {
		t.Fatalf("remote %s %s", a.Network(), a)
	}
}

func TestTunnelReadHonoursDeadline(t *testing.T) {
	fakeSSH(t, "exec cat")
	c, err := (&sshTunnel{dest: "bastion"}).dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read: %v", err)
	}
}

func TestTunnelDestinationCannotBeAnOption(t *testing.T) {
	args := fakeSSH(t, "exec cat")
	c, err := (&sshTunnel{dest: "-oProxyCommand=evil"}).dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	got := readArgs(t, args)
	n := len(got)
	if n < 2 || got[n-2] != "--" || got[n-1] != "-oProxyCommand=evil" {
		t.Fatalf("args %v", got)
	}
}

func TestTunnelCloseEndsAnSSHThatIgnoresStdin(t *testing.T) {
	fakeSSH(t, "exec sleep 60")
	c, err := (&sshTunnel{dest: "bastion"}).dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c.Close()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("close took %s", d)
	}
}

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

// Once the server answers, the tunnel works: the driver's error is the real one, such
// as a wrong password, and whatever ssh printed is beside the point.
func TestServerErrorIsNotBlamedOnSSH(t *testing.T) {
	fakeSSH(t, "echo 'some notice' >&2; printf x")
	tunnel := &sshTunnel{dest: "bastion"}
	c, err := tunnel.dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	c.Close()
	wrong := errors.New("wrong password")
	if got := tunnel.explain(wrong); got != wrong {
		t.Fatalf("error: %v", got)
	}
}

func TestSSHReasonKeepsTheLastLines(t *testing.T) {
	for printed, want := range map[string]string{
		"": "",
		"ssh: connect to host h: Connection refused\n":                                                        "connect to host h: Connection refused",
		"Welcome\nto this host\r\nchannel 0: open failed: connect failed: refused\nstdio forwarding failed\n": "channel 0: open failed: connect failed: refused stdio forwarding failed",
	} {
		if got := sshReason(printed); got != want {
			t.Fatalf("%q: got %q", printed, got)
		}
	}
}

func TestFormSavesSSH(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.json")
	m := newModel()
	m.restoreConns(path)
	m.openForm()
	m.form[inName].SetValue("first")
	m.form[inSSH].SetValue(" me@bastion ")
	press(m, "ctrl+s")
	if m.screen != screenMain {
		t.Fatalf("form stayed open: %q", m.formMsg)
	}
	reopened := newModel()
	reopened.restoreConns(path)
	if len(reopened.conns) != 1 || reopened.conns[0].ssh != "me@bastion" {
		t.Fatalf("conns %+v", reopened.conns)
	}
}

func TestFormReachesAndShowsSSH(t *testing.T) {
	m := sized(t, 120, 30)
	press(m, "n")
	for range formLabels {
		press(m, "tab")
	}
	press(m, "b")
	if m.form[inSSH].Value() != "b" {
		t.Fatalf("ssh %q, opts %q", m.form[inSSH].Value(), m.form[inOpts].Value())
	}
	if !strings.Contains(m.View(), "SSH") {
		t.Fatalf("form:\n%s", m.View())
	}
}
