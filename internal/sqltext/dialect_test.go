package sqltext

import (
	"strings"
	"testing"
)

func TestLiteralCannotBreakOutOfAString(t *testing.T) {
	for _, c := range []struct {
		d       Dialect
		v, typ  string
		literal string
	}{
		{MySQL, `a'b`, "varchar", `'a''b'`},
		// Without the doubled backslash, MySQL would read \' as a quote inside the string.
		{MySQL, `\'; DROP TABLE x; -- `, "varchar", `'\\''; DROP TABLE x; -- '`},
		{MySQL, "a\x00b", "varchar", `'a\0b'`},
		{Postgres, `\'; DROP TABLE x; -- `, "text", `'\''; DROP TABLE x; -- '`},
		{MySQL, "1; DROP TABLE x", "int", `'1; DROP TABLE x'`},
		{Postgres, "NaN", "real", `'NaN'`},
		{Postgres, "1", "", `'1'`},
		{MySQL, "abc", "blob", "0x616263"},
		{MySQL, "", "blob", "''"},
		{MySQL, "0xff", "blob", "0xff"},
		{Postgres, "abc", "bytea", `'\x616263'`},
	} {
		if got := c.d.Literal(c.v, c.typ); got != c.literal {
			t.Errorf("literal(%q, %q) = %s, want %s", c.v, c.typ, got, c.literal)
		}
	}
}

func TestListDatabasesSQL(t *testing.T) {
	for _, want := range []string{"FROM pg_database", "datallowconn", "NOT datistemplate", "ORDER BY 1"} {
		if !strings.Contains(ListDatabasesSQL, want) {
			t.Errorf("listDatabasesSQL lacks %q: %s", want, ListDatabasesSQL)
		}
	}
}

func TestKeepsState(t *testing.T) {
	cases := []struct {
		d    Dialect
		text string
		want bool
	}{
		{Postgres, "BEGIN", true},
		{Postgres, "begin;", true},
		{MySQL, "START TRANSACTION", true},
		{MySQL, "USE shop", true},
		{MySQL, "SELECT 1; SET autocommit = 0", true},
		{Postgres, "SET search_path = x", true},
		{Postgres, `SELECT E'\''; BEGIN; --'`, true},
		{Postgres, "UPDATE t SET a = 1", false},
		{Postgres, "SELECT 'BEGIN'", false},
		{Postgres, "SELECT 1 -- BEGIN", false},
		{Postgres, "COMMIT", false},
	}
	for _, c := range cases {
		if got := c.d.KeepsState(c.text); got != c.want {
			t.Errorf("%d keepsState(%q) = %v", c.d, c.text, got)
		}
	}
}

func TestDialectReadOnly(t *testing.T) {
	cases := []struct {
		d    Dialect
		text string
		want bool
	}{
		{Postgres, "SELECT 1", true},
		{Postgres, "SHOW server_version", true},
		{MySQL, "SHOW TABLES", true},
		{MySQL, "DESCRIBE users", true},
		{Postgres, "DESCRIBE users", false},
		{MySQL, "PRAGMA table_info(users)", false},

		// These write, although they start like a read.
		{Postgres, "SELECT * INTO copy FROM users", false},
		{MySQL, "SELECT * FROM users INTO OUTFILE '/tmp/x'", false},
		{Postgres, "SELECT * FROM users FOR UPDATE", false},
		{Postgres, "EXPLAIN ANALYZE DELETE FROM users", false},
		{Postgres, "EXPLAIN SELECT 1", true},
		{Postgres, "WITH a AS (SELECT 1 x) MERGE INTO t USING a ON 1=0 WHEN NOT MATCHED THEN INSERT VALUES (1);", false},

		// A second statement hidden from a simple reader of strings.
		{Postgres, `SELECT E'\''; DROP TABLE users; --'`, false},
		{MySQL, `SELECT '\''; DROP TABLE users; -- '`, false},
		{Postgres, `SELECT $$'$$; DROP TABLE users; --'`, false},
		{Postgres, `SELECT $x$'$x$; DROP TABLE users; --'`, false},
		{MySQL, "SELECT 1 # '\n; DROP TABLE users; -- '", false},
		{MySQL, "SELECT 1 /*!50000 INTO OUTFILE '/tmp/x' */", false},

		// Quoted text is not code.
		{MySQL, "SELECT `into` FROM t", true},
		{Postgres, `SELECT "into" FROM t`, true},
		{Postgres, "SELECT 'a;b' FROM t", true},
	}
	for _, c := range cases {
		if got := c.d.IsReadOnly(c.text); got != c.want {
			t.Errorf("%d isReadOnly(%q) = %v", c.d, c.text, got)
		}
	}
}

func TestConfirmedStatementsStillShowRows(t *testing.T) {
	cases := map[string]bool{
		"SELECT * FROM t WHERE a LIKE 'x\\_%'": true,
		"SELECT 1; DELETE FROM t":              false,
		"WITH a AS (SELECT 1) DELETE FROM t":   false,
		"DELETE FROM t":                        false,
		"SELECT * FROM t FOR UPDATE":           true,
	}
	for text, want := range cases {
		if got := Postgres.ReturnsRows(text); got != want {
			t.Errorf("returnsRows(%q) = %v", text, got)
		}
	}
}

func TestIsReadOnly(t *testing.T) {
	cases := map[string]bool{
		"SELECT 1":                             true,
		"  select 1;  ":                        true,
		"-- note\nSELECT 1":                    true,
		"/* c */ SELECT ';' , 'DROP TABLE x'":  true,
		"WITH a AS (SELECT 1) SELECT * FROM a": true,
		"WITH a AS (SELECT replace('x','y','z')) SELECT * FROM a": true,
		"EXPLAIN SELECT 1":                       true,
		"DELETE FROM users":                      false,
		"SELECT 1; DELETE FROM users":            false,
		"WITH a AS (SELECT 1) DELETE FROM users": false,
		"PRAGMA table_info(users)":               false,
		"DROP TABLE users":                       false,
		"-- only a comment":                      false,
	}
	for q, want := range cases {
		for _, d := range []Dialect{MySQL, Postgres} {
			if got := d.IsReadOnly(q); got != want {
				t.Errorf("%d isReadOnly(%q) = %v", d, q, got)
			}
		}
	}
}

func TestClassifyingSQLFollowsEachServersLexer(t *testing.T) {
	for _, c := range []struct {
		d    Dialect
		sql  string
		read bool
	}{
		// 5--1 is arithmetic on MySQL, so what follows is not a comment.
		{MySQL, "SELECT 1--1 INTO OUTFILE '/tmp/x'", false},
		{MySQL, "SELECT 1 -- INTO OUTFILE", true},
		{MySQL, "SELECT 1 --", true},
		// Postgres comments nest: the string below starts after the comment ended.
		{Postgres, "SELECT 1 /* /* */ ' */ ; DROP TABLE x; --'", false},
		{Postgres, "SELECT 1 /* a /* b */ c */", true},
		{MySQL, "SELECT 1 /* /* */", true},
		// A backtick quotes nothing on Postgres.
		{Postgres, "SELECT 1 ` ; DROP TABLE x; --`", false},
		{MySQL, "SELECT `a;b` FROM t", true},
		// A carriage return ends a Postgres line comment.
		{Postgres, "SELECT 1 -- x\r; DROP TABLE y", false},
		{MySQL, "SELECT 1 /*M! INTO OUTFILE '/tmp/x' */", false},
		{Postgres, "SELECT * FROM t FOR NO KEY UPDATE", false},
		{Postgres, "EXPLAIN ANALYZE EXECUTE wipe", false},
	} {
		if got := c.d.IsReadOnly(c.sql); got != c.read {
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
		if got := Postgres.TxOpenAfter(c.sql, c.was); got != c.now {
			t.Errorf("%q from %v: got %v", c.sql, c.was, got)
		}
	}
}
