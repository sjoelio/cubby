package sqltext

import (
	"slices"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	for _, c := range []struct {
		name string
		d    Dialect
		sql  string
		want []string
	}{
		{"two reads", Postgres, "select * from users; select * from licenses;", []string{"select * from users", "select * from licenses"}},
		{"transaction", MySQL, "start transaction; delete from users; rollback;", []string{"start transaction", "delete from users", "rollback"}},
		{"no semicolon at the end", MySQL, "select 1;\nselect 2", []string{"select 1", "select 2"}},
		{"only semicolons", MySQL, " ; ;; ", nil},
		{"empty statements", MySQL, ";select 1;;select 2;", []string{"select 1", "select 2"}},
		{"only a comment", Postgres, "-- nothing here", nil},
		{"trailing comment", Postgres, "select 1; -- done", []string{"select 1"}},
		{"leading comment stays", Postgres, "-- why\nselect 1; select 2", []string{"-- why\nselect 1", "select 2"}},
		{"in a string", Postgres, "select 'a;b'; select 2", []string{"select 'a;b'", "select 2"}},
		{"doubled quote", Postgres, "select 'it''s;'; select 2", []string{"select 'it''s;'", "select 2"}},
		{"backslash in a Postgres string", Postgres, `select 'a\'; select 2`, []string{`select 'a\'`, "select 2"}},
		{"backslash in a MySQL string", MySQL, `select 'a\';b'; select 2`, []string{`select 'a\';b'`, "select 2"}},
		{"Postgres escape string", Postgres, `select E'a\';b'; select 2`, []string{`select E'a\';b'`, "select 2"}},
		{"quoted identifier", Postgres, `select "a;b"; select 2`, []string{`select "a;b"`, "select 2"}},
		{"MySQL identifier", MySQL, "select `a;b`; select 2", []string{"select `a;b`", "select 2"}},
		{"line comment", MySQL, "select 1 -- a;b\n; select 2", []string{"select 1 -- a;b", "select 2"}},
		{"MySQL hash comment", MySQL, "select 1 # a;b\n; select 2", []string{"select 1 # a;b", "select 2"}},
		{"nested Postgres comment", Postgres, "select 1 /* a /* ; */ ; */; select 2", []string{"select 1 /* a /* ; */ ; */", "select 2"}},
		{"dollar quotes", Postgres, "do $x$ begin perform 1; end $x$; select 2", []string{"do $x$ begin perform 1; end $x$", "select 2"}},
		{"parentheses", Postgres, "create rule r as on insert to t do also (select 1; select 2); select 3", []string{"create rule r as on insert to t do also (select 1; select 2)", "select 3"}},
		{"unterminated string stays together", Postgres, "select 'a; select 2", []string{"select 'a; select 2"}},
		{"unterminated string after a statement", Postgres, "select 1; 'a; b", []string{"select 1", "'a; b"}},
		{"unterminated identifier", Postgres, `select 1; "a; b`, []string{"select 1", `"a; b`}},
		{"executable comment runs", MySQL, "/*!40101 SET NAMES utf8 */; select 2", []string{"/*!40101 SET NAMES utf8 */", "select 2"}},
		{"MySQL procedure", MySQL, "create procedure p() begin select 1; select 2; end; select 3", []string{"create procedure p() begin select 1; select 2; end", "select 3"}},
		{"MySQL definer", MySQL, "create definer=a@b procedure p() begin select 1; end; select 3", []string{"create definer=a@b procedure p() begin select 1; end", "select 3"}},
		{"MySQL nested blocks", MySQL,
			"create procedure p() begin if a then select 1; end if; while b do begin select 2; end; end while; case c when 1 then select 3; end case; set x = case when 1 then 2 end; end; select 4",
			[]string{"create procedure p() begin if a then select 1; end if; while b do begin select 2; end; end while; case c when 1 then select 3; end case; set x = case when 1 then 2 end; end", "select 4"}},
		{"MySQL trigger", MySQL, "create trigger t before insert on x for each row begin set new.a = 1; set new.b = 2; end; select 1", []string{"create trigger t before insert on x for each row begin set new.a = 1; set new.b = 2; end", "select 1"}},
		{"Postgres BEGIN ATOMIC", Postgres, "create function f() returns int language sql begin atomic select 1; select 2; end; select 3", []string{"create function f() returns int language sql begin atomic select 1; select 2; end", "select 3"}},
		{"BEGIN alone is a transaction", Postgres, "begin; delete from t; end;", []string{"begin", "delete from t", "end"}},
		{"a table called event", MySQL, "create table event (begin int); select 1", []string{"create table event (begin int)", "select 1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, s := range c.d.SplitStatements(c.sql) {
				got = append(got, s.Text)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestLabelIsOneLineWithoutLeadingComment(t *testing.T) {
	got := Postgres.SplitStatements("-- why\nselect a,\n  b\tfrom t; select 2")[0].Label
	if got != "select a, b from t" {
		t.Fatalf("label = %q", got)
	}
}
