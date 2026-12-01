package sshtunnel

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	tunnel := &Tunnel{Dest: "bastion"}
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
	c, err := (&Tunnel{Dest: "bastion"}).dial("db:1")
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
	c, err := (&Tunnel{Dest: "-oProxyCommand=evil"}).dial("db:1")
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
	c, err := (&Tunnel{Dest: "bastion"}).dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c.Close()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("close took %s", d)
	}
}

// Once the server answers, the tunnel works: the driver's error is the real one, such
// as a wrong password, and whatever ssh printed is beside the point.
func TestServerErrorIsNotBlamedOnSSH(t *testing.T) {
	fakeSSH(t, "echo 'some notice' >&2; printf x")
	tunnel := &Tunnel{Dest: "bastion"}
	c, err := tunnel.dial("db:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	c.Close()
	wrong := errors.New("wrong password")
	if got := tunnel.Explain(wrong); got != wrong {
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

// An ssh that a dead cubby left behind would hold its session open indefinitely.
func TestSSHDiesWithCubby(t *testing.T) {
	const helper = "CUBBY_TEST_TUNNEL_HELPER"
	if os.Getenv(helper) != "" {
		pidFile := os.Getenv(helper)
		if _, err := (&Tunnel{Dest: "bastion"}).dial("db:1"); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 500; i++ {
			if data, _ := os.ReadFile(pidFile); strings.HasSuffix(string(data), "\n") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// A crash: nothing gets closed.
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	// Ignoring stdin stands in for an ssh waiting on its flow-control window.
	fakeSSH(t, "echo $$ > '"+pidFile+"'; exec sleep 60")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSSHDiesWithCubby$")
	cmd.Env = append(os.Environ(), helper+"="+pidFile)
	cmd.Run()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("ssh outlived cubby")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOldFailureIsNotBlamedOnTheNextAttempt(t *testing.T) {
	tunnel := &Tunnel{Dest: "bastion", failure: "from a background cancel request"}
	tunnel.Forget()
	wrong := os.ErrInvalid
	if got := tunnel.Explain(wrong); got != wrong {
		t.Fatalf("got %v", got)
	}
}
