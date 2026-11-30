package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClassifyingSQLFollowsEachServersLexer(t *testing.T) {
	for _, c := range []struct {
		d    dialect
		sql  string
		read bool
	}{
		// 5--1 is arithmetic on MySQL, so what follows is not a comment.
		{dMySQL, "SELECT 1--1 INTO OUTFILE '/tmp/x'", false},
		{dMySQL, "SELECT 1 -- INTO OUTFILE", true},
		{dMySQL, "SELECT 1 --", true},
		// Postgres comments nest: the string below starts after the comment ended.
		{dPostgres, "SELECT 1 /* /* */ ' */ ; DROP TABLE x; --'", false},
		{dPostgres, "SELECT 1 /* a /* b */ c */", true},
		{dMySQL, "SELECT 1 /* /* */", true},
		// A backtick quotes nothing on Postgres.
		{dPostgres, "SELECT 1 ` ; DROP TABLE x; --`", false},
		{dMySQL, "SELECT `a;b` FROM t", true},
		// A carriage return ends a Postgres line comment.
		{dPostgres, "SELECT 1 -- x\r; DROP TABLE y", false},
		{dMySQL, "SELECT 1 /*M! INTO OUTFILE '/tmp/x' */", false},
		{dPostgres, "SELECT * FROM t FOR NO KEY UPDATE", false},
		{dPostgres, "EXPLAIN ANALYZE EXECUTE wipe", false},
	} {
		if got := c.d.isReadOnly(c.sql); got != c.read {
			t.Errorf("%d %q: read-only %v", c.d, c.sql, got)
		}
	}
}

func TestTxOpenAfter(t *testing.T) {
	for _, c := range []struct {
		sql      string
		was, now bool
	}{
		{"BEGIN", false, true},
		{"start transaction", false, true},
		{"SELECT 1", true, true},
		{"SELECT 1", false, false},
		{"COMMIT", true, false},
		{"rollback;", true, false},
		{"END", true, false},
		{"ROLLBACK TO SAVEPOINT a", true, true},
		{"ROLLBACK TO a", true, true},
		{"ROLLBACK WORK TO a", true, true},
		{"COMMIT AND CHAIN", true, true},
		{"COMMIT AND NO CHAIN", true, false},
		{"BEGIN; UPDATE t SET a = 1; COMMIT", false, false},
		{"COMMIT; BEGIN", true, true},
		{"-- BEGIN\nSELECT 1", false, false},
	} {
		if got := dPostgres.txOpenAfter(c.sql, c.was); got != c.now {
			t.Errorf("%q from %v: got %v", c.sql, c.was, got)
		}
	}
}

func TestFormatFloat(t *testing.T) {
	for v, want := range map[any]string{
		float64(1000000):     "1000000",
		float64(0):           "0",
		float64(1.5):         "1.5",
		float64(-0.25):       "-0.25",
		float32(0.1):         "0.1",
		float64(1e300):       "1e+300",
		float64(1.5e-9):      "1.5e-09",
		float64(123456789.5): "123456789.5",
	} {
		if got := formatValue(v); got != want {
			t.Errorf("%v: got %q, want %q", v, got, want)
		}
	}
}

func TestRowsWithoutColumnsDoNotCrashTheGrid(t *testing.T) {
	m := offline(t, 120, 30)
	m.cancel = func() {}
	m.querySeq = 7
	m.setTab(resultsTab)
	m.finishQuery(queryDoneMsg{id: 7, results: []queryResult{{headers: []string{}, rows: [][]string{{}, {}}}}})
	if s := m.View(); !strings.Contains(s, "2 row(s)") {
		t.Fatalf("view:\n%s", s)
	}
}

func TestServerTextCannotReachTheTerminal(t *testing.T) {
	const bad = "x\x1b[31m\ny"
	m := offline(t, 120, 30)
	m.resultGrid = grid{headers: []string{bad}, rows: [][]string{{"1"}}}
	m.setTab(resultsTab)
	if s := m.viewGrid(); strings.Contains(s, "\x1b[31m\n") || strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("header reached the terminal: %q", s)
	}
	tb := m.table()
	tb.columns = []string{bad, "v"}
	tb.pk = 0
	tb.rows = []row{{cells: []string{bad, "new"}, orig: []string{bad, "old"}}}
	m.setTab(0)
	if s := m.viewGrid(); strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("primary key reached the terminal: %q", s)
	}
	press(m, "ctrl+s")
	if m.screen != screenSave {
		t.Fatalf("save did not open: %s", m.flash)
	}
	if s := m.viewSave(); strings.Contains(s, "x\x1b[31m") {
		t.Fatalf("preview reached the terminal: %q", s)
	}
}

func TestGridCannotBeEditedWhileAQueryRuns(t *testing.T) {
	m := offline(t, 120, 30)
	tb := m.table()
	m.setTab(0)
	m.focus = focusGrid
	rows := len(tb.rows)
	m.running, m.cancel = true, func() {}
	for _, key := range []string{"e", "n", "x"} {
		press(m, key)
		if m.editing || len(tb.rows) != rows || m.hasPending() {
			t.Fatalf("%s changed the grid: editing=%v rows=%d", key, m.editing, len(tb.rows))
		}
		if !strings.Contains(m.flash, "query is running") {
			t.Fatalf("%s: flash %q", key, m.flash)
		}
	}
}

// An ssh that a dead cubby left behind would hold its session open indefinitely.
func TestSSHDiesWithCubby(t *testing.T) {
	const helper = "CUBBY_TEST_TUNNEL_HELPER"
	if os.Getenv(helper) != "" {
		pidFile := os.Getenv(helper)
		if _, err := (&sshTunnel{dest: "bastion"}).dial("db:1"); err != nil {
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
	tunnel := &sshTunnel{dest: "bastion", failure: "from a background cancel request"}
	tunnel.forget()
	wrong := os.ErrInvalid
	if got := tunnel.explain(wrong); got != wrong {
		t.Fatalf("got %v", got)
	}
}
