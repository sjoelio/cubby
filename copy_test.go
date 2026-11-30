package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// captureClipboard returns where the model's next copies end up.
func captureClipboard(m *model) *string {
	got := new(string)
	m.clipboard = func(s string) error {
		*got = s
		return nil
	}
	return got
}

// smallTable shows a small table with awkward values, with the cursor on its first row.
func smallTable(m *model) {
	t := fixtureTable("people", []string{"id", "name"}, 3, func(i int) []string {
		return []string{fmt.Sprint(i + 1), []string{"Ann", "Bo|b", "C\tx"}[i]}
	})
	m.tables, m.tableIdx = []*dbTable{t}, 0
	m.setTab(0)
}

func TestCopyWithoutMarksTakesTheCursorRow(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	press(m, "j", "y")
	if m.screen != screenCopy || !strings.Contains(m.View(), "Copy 1 row from people") {
		t.Fatalf("screen=%d view:\n%s", m.screen, m.View())
	}
	press(m, "r")
	if m.screen != screenMain || *got != "2\tBo|b" {
		t.Fatalf("screen=%d clipboard=%q", m.screen, *got)
	}
	if m.failed || m.flash != "Copied 1 row as raw text" {
		t.Fatalf("flash=%q", m.flash)
	}
}

func TestMarkedRowsAreCopiedInGridOrder(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	// Space moves down, so the third row is marked before the first.
	press(m, "j", "j", " ", "g", " ")
	if m.rowCursor != 1 {
		t.Fatalf("space left the cursor on %d", m.rowCursor)
	}
	view := m.View()
	if !strings.Contains(view, "2 marked") || strings.Count(view, "●") != 3 { // the third is the connection's dot
		t.Fatalf("view:\n%s", view)
	}
	press(m, "y", "r")
	if *got != "1\tAnn\n3\tC\tx" {
		t.Fatalf("clipboard=%q", *got)
	}

	press(m, "g", " ") // unmark the first
	press(m, "y", "r")
	if *got != "3\tC\tx" {
		t.Fatalf("clipboard=%q", *got)
	}
}

func TestMarkAllTogglesAndEscClears(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	press(m, "a")
	if n := m.markedCount(3); n != 3 {
		t.Fatalf("marked %d", n)
	}
	press(m, "a")
	if n := m.markedCount(3); n != 0 {
		t.Fatalf("marked %d", n)
	}
	press(m, "a", "esc")
	if n := m.markedCount(3); n != 0 {
		t.Fatalf("marked %d", n)
	}
}

func TestMarksStayWithRowsWhenRowsMove(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	tb := m.table()
	tb.pk = 0
	press(m, "j", " ") // mark the second row, then the cursor is on the third
	press(m, "g", "d") // a copy of the first row goes between them
	press(m, "y", "r")
	if *got != "2\tBo|b" {
		t.Fatalf("clipboard=%q", *got)
	}
	// Another tab has its own marks, and the Data tab keeps its own.
	press(m, "2")
	if m.markedCount(len(m.gridData().rows)) != 0 {
		t.Fatal("marks leaked to another tab")
	}
	press(m, "1")
	if m.markedCount(len(tb.rows)) != 1 {
		t.Fatal("marks lost on the way back")
	}
}

func TestCopyFormats(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	press(m, "a", "y", "t")
	want := strings.Join([]string{
		"| id  | name  |",
		"| --- | ----- |",
		"| 1   | Ann   |",
		`| 2   | Bo\|b |`,
		"| 3   | C x   |",
	}, "\n")
	if *got != want {
		t.Fatalf("table:\n%s\nwant:\n%s", *got, want)
	}
	press(m, "y", "s")
	want = strings.Join([]string{
		`INSERT INTO "people" ("id", "name") VALUES`,
		`('1', 'Ann'),`,
		`('2', 'Bo|b'),`,
		`('3', 'C	x');`,
	}, "\n")
	if *got != want {
		t.Fatalf("sql:\n%s\nwant:\n%s", *got, want)
	}
}

func TestInsertUsesTypesAndLeavesOutGeneratedColumns(t *testing.T) {
	m := offline(t, 120, 30)
	tb := fixtureTable("t", []string{"id", "zip", "ok", "total", "raw"}, 1, func(int) []string {
		return []string{"1", "007", "true", "NULL", "0xff00"}
	})
	tb.types = []string{"integer", "text", "boolean", "numeric", "bytea"}
	tb.schema, tb.qualified = "other", true
	m.tables, m.tableIdx = []*dbTable{tb}, 0
	m.setTab(0)
	got := captureClipboard(m)
	press(m, "y", "s")
	want := `INSERT INTO "other"."t" ("id", "zip", "ok", "total", "raw") VALUES` + "\n" + `(1, '007', true, NULL, '\xff00');`
	if *got != want {
		t.Fatalf("got  %s\nwant %s", *got, want)
	}
	tb.generated = map[int]bool{1: true, 4: true}
	press(m, "y", "s")
	want = `INSERT INTO "other"."t" ("id", "ok", "total") VALUES` + "\n" + `(1, true, NULL);`
	if *got != want {
		t.Fatalf("got  %s\nwant %s", *got, want)
	}
}

func TestInsertsSplitAtTheLimit(t *testing.T) {
	job := &copyJob{d: dPostgres, table: `"t"`, headers: []string{"v"}}
	for _, v := range []string{"aaaa", "bbbb", "cccc", strings.Repeat("x", 100), "dddd"} {
		job.rows = append(job.rows, []string{v})
	}
	const limit = 60
	text, n := job.renderInserts(limit)
	stmts := strings.Split(text, ";\n")
	if n != 3 || len(stmts) != 3 {
		t.Fatalf("%d statements:\n%s", n, text)
	}
	// Only the row too long for any statement goes over, and it goes alone.
	for i, s := range stmts {
		if len(s)+1 > limit && !strings.Contains(s, "xxx") {
			t.Fatalf("statement %d is %d bytes:\n%s", i, len(s)+1, s)
		}
	}
	if !strings.Contains(stmts[1], "xxx") || strings.Contains(stmts[1], "cccc") || strings.Contains(stmts[1], "dddd") {
		t.Fatalf("the long row is not alone:\n%s", stmts[1])
	}
	for _, v := range []string{"aaaa", "bbbb", "cccc", "dddd"} {
		if strings.Count(text, v) != 1 {
			t.Fatalf("%s appears %d times:\n%s", v, strings.Count(text, v), text)
		}
	}
	if !strings.HasSuffix(text, ");") {
		t.Fatalf("no closing semicolon:\n%s", text)
	}
}

func TestLiteralCannotBreakOutOfAString(t *testing.T) {
	for _, c := range []struct {
		d       dialect
		v, typ  string
		literal string
	}{
		{dMySQL, `a'b`, "varchar", `'a''b'`},
		// Without the doubled backslash, MySQL would read \' as a quote inside the string.
		{dMySQL, `\'; DROP TABLE x; -- `, "varchar", `'\\''; DROP TABLE x; -- '`},
		{dMySQL, "a\x00b", "varchar", `'a\0b'`},
		{dPostgres, `\'; DROP TABLE x; -- `, "text", `'\''; DROP TABLE x; -- '`},
		{dMySQL, "1; DROP TABLE x", "int", `'1; DROP TABLE x'`},
		{dPostgres, "NaN", "real", `'NaN'`},
		{dPostgres, "1", "", `'1'`},
		{dMySQL, "abc", "blob", "0x616263"},
		{dMySQL, "", "blob", "''"},
		{dMySQL, "0xff", "blob", "0xff"},
		{dPostgres, "abc", "bytea", `'\x616263'`},
	} {
		if got := c.d.literal(c.v, c.typ); got != c.literal {
			t.Errorf("literal(%q, %q) = %s, want %s", c.v, c.typ, got, c.literal)
		}
	}
}

func TestCopyModalKeys(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	got := captureClipboard(m)
	press(m, "y", "esc")
	if m.screen != screenMain || m.copying != nil || *got != "" {
		t.Fatalf("esc: screen=%d clipboard=%q", m.screen, *got)
	}
	// Arrows wrap around, and the last format used comes first next time.
	press(m, "y", "up", "up", "enter")
	if !strings.HasPrefix(*got, "INSERT") {
		t.Fatalf("clipboard=%q", *got)
	}
	*got = ""
	press(m, "y", "y")
	if !strings.HasPrefix(*got, "INSERT") {
		t.Fatalf("clipboard=%q", *got)
	}
	// Keys of other screens do nothing here.
	press(m, "y", "x", "q", "d")
	if m.screen != screenCopy || m.table().rows[0].deleted {
		t.Fatalf("screen=%d", m.screen)
	}
}

func TestCopyReportsAClipboardFailure(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	m.clipboard = func(string) error { return errors.New("no clipboard here") }
	press(m, "y", "r")
	if !m.failed || !strings.Contains(m.flash, "no clipboard here") {
		t.Fatalf("flash=%q failed=%v", m.flash, m.failed)
	}
}

func TestCopyOnOtherTabs(t *testing.T) {
	m := offline(t, 120, 30)
	got := captureClipboard(m)

	// A table's metadata is no place to insert into.
	press(m, "2", "y")
	if v := m.View(); strings.Contains(v, "SQL insert") || !strings.Contains(v, "from users Structure") {
		t.Fatalf("view:\n%s", v)
	}
	press(m, "s")
	if m.screen != screenCopy {
		t.Fatal("s copied SQL from the Structure tab")
	}
	press(m, "r")
	if *got != "id\tinteger" {
		t.Fatalf("clipboard=%q", *got)
	}

	// A result names no table.
	m.resultGrid = grid{headers: []string{"n", "s"}, rows: [][]string{{"1", "a"}, {"2", "b"}}, capped: true}
	press(m, "5", "a", "y", "down", "down")
	v := m.View()
	if !strings.Contains(v, "Replace table_name") || !strings.Contains(v, "Only the 2 rows loaded") {
		t.Fatalf("view:\n%s", v)
	}
	press(m, "enter")
	if !strings.HasPrefix(*got, `INSERT INTO table_name ("n", "s") VALUES`+"\n"+`('1', 'a'),`) {
		t.Fatalf("clipboard=%q", *got)
	}

	// A new result starts without marks.
	m.results = []scriptResult{{grid: grid{headers: []string{"n"}, rows: [][]string{{"9"}}}}}
	m.selectResult(0)
	if m.markedCount(1) != 0 {
		t.Fatal("marks survived a new result")
	}
	// Nothing to copy, and nothing to mark.
	m.resultGrid = grid{}
	m.clamp()
	press(m, " ", "a", "y")
	if m.screen != screenMain || m.flash != "No rows to copy" {
		t.Fatalf("screen=%d flash=%q", m.screen, m.flash)
	}
}

func TestCopyNotesACappedTableOnlyWhenAllRowsAreTaken(t *testing.T) {
	m := offline(t, 120, 30)
	smallTable(m)
	m.table().capped = true
	press(m, "y")
	if strings.Contains(m.View(), "more exist") {
		t.Fatal("one row of many does not need the note")
	}
	press(m, "esc", "a", "y")
	if !strings.Contains(m.View(), "Only the 3 rows loaded here") {
		t.Fatalf("view:\n%s", m.View())
	}
}

// Pasting what was copied must give back the same rows, on both servers.
func TestServersCopiedInsertsRestoreTheRows(t *testing.T) {
	for _, sc := range serverCases {
		t.Run(sc.kind, func(t *testing.T) {
			m := connected(t, connectionFromEnv(t, sc))
			got := captureClipboard(m)
			d := m.dialect()
			group := d.quote("group") // a reserved word
			binary, boolean, truth := "VARBINARY(20)", "BOOLEAN", "1"
			rawHex := "0xFF00"
			if sc.kind == "Postgres" {
				binary, truth, rawHex = "BYTEA", "true", `'\xFF00'`
			}
			mustRun(t, m, "DROP TABLE IF EXISTS cubby_copy",
				fmt.Sprintf(`CREATE TABLE cubby_copy (id INT PRIMARY KEY, zip VARCHAR(20), note TEXT, total DECIMAL(10, 2),
					ok %s, seen %s, raw %s, %s INT, doubled INT GENERATED ALWAYS AS (id * 2) STORED)`,
					boolean, sc.timestamp, binary, group),
				fmt.Sprintf(`INSERT INTO cubby_copy (id, zip, note, total, ok, seen, raw, %s) VALUES
					(1, '007', 'it''s', 12.50, %s, '2026-01-02 03:04:05', %s, -3),
					(2, 'true', NULL, NULL, NULL, NULL, NULL, NULL)`, group, truth, rawHex))
			defer mustRun(t, m, "DROP TABLE cubby_copy")
			// Straight to the server: the SQL box turns a tab into spaces, as it would a pasted one.
			direct := func(t *testing.T, text string, args ...any) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				for _, stmt := range d.splitStatements(text) {
					if _, err := m.db.ExecContext(ctx, stmt.text, args...); err != nil {
						t.Fatalf("%s: %v", stmt.text, err)
					}
				}
			}
			awkward := `back\slash \' -- ; "quoted"` + "\nnew line\ttab é"
			direct(t, "UPDATE cubby_copy SET note = "+d.placeholder(1)+" WHERE id = 2", awkward)

			// Read again, because the write above bypassed the app.
			tb := openNamed(t, m, "cubby_copy")
			reloaded, err := loadTable(context.Background(), m.db, tb)
			if err != nil {
				t.Fatal(err)
			}
			*tb = *reloaded
			want := slices.Clone(tb.rows)
			if want[1].cells[2] != awkward {
				t.Fatalf("note = %q", want[1].cells[2])
			}
			compare := func(t *testing.T) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				fresh, err := loadTable(ctx, m.db, tb)
				if err != nil {
					t.Fatal(err)
				}
				if len(fresh.rows) != len(want) {
					t.Fatalf("%d rows, want %d", len(fresh.rows), len(want))
				}
				for i := range want {
					if !slices.Equal(fresh.rows[i].cells, want[i].cells) {
						t.Fatalf("row %d:\n got %q\nwant %q", i, fresh.rows[i].cells, want[i].cells)
					}
				}
			}

			t.Run("from the Data tab", func(t *testing.T) {
				m.focus = focusGrid
				press(m, "a", "y", "s")
				if m.failed || !strings.Contains(*got, "\n") || strings.Contains(*got, "doubled") {
					t.Fatalf("flash=%q clipboard=%s", m.flash, *got)
				}
				if !strings.Contains(*got, "(1, '007', 'it''s', 12.50, ") {
					t.Fatalf("numbers should be bare and text quoted:\n%s", *got)
				}
				direct(t, "DELETE FROM cubby_copy")
				direct(t, *got)
				compare(t)
			})

			t.Run("from a result", func(t *testing.T) {
				columns := "id, zip, note, total, ok, seen, raw, " + group
				runSQL(t, m, "SELECT "+columns+" FROM cubby_copy ORDER BY id")
				m.focus = focusGrid
				press(m, "a", "y", "s")
				if !strings.Contains(*got, "(1, '007', 'it''s', 12.50, ") {
					t.Fatalf("quoting differs from the Data tab:\n%s", *got)
				}
				text := strings.ReplaceAll(*got, placeholderTable, "cubby_copy")
				direct(t, "DELETE FROM cubby_copy")
				direct(t, text)
				compare(t)
			})
		})
	}
}

// Every row goes in one statement unless the server's limit says otherwise.
func TestServersCopiedInsertBatches(t *testing.T) {
	for _, sc := range serverCases {
		t.Run(sc.kind, func(t *testing.T) {
			c := connectionFromEnv(t, sc)
			m := connected(t, c)
			got := captureClipboard(m)
			mustRun(t, m, "DROP TABLE IF EXISTS cubby_batch", "CREATE TABLE cubby_batch (id INT PRIMARY KEY, v TEXT)")
			defer func() { mustRun(t, m, "DROP TABLE cubby_batch") }()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			exec := func(m *model, text string) {
				t.Helper()
				if _, err := m.db.ExecContext(ctx, text); err != nil {
					t.Fatalf("%.200s: %v", text, err)
				}
			}
			count := func(m *model) string {
				t.Helper()
				return scalar(t, m, "SELECT COUNT(*) FROM cubby_batch")
			}

			var tuples []string
			for i := range maxRows {
				tuples = append(tuples, fmt.Sprintf("(%d, 'row %d')", i, i))
			}
			exec(m, "INSERT INTO cubby_batch VALUES "+strings.Join(tuples, ", "))
			mustRun(t, m, "UPDATE cubby_batch SET v = v") // a write reloads what the app holds
			openNamed(t, m, "cubby_batch")
			m.focus = focusGrid
			press(m, "a", "y", "s")
			if n := strings.Count(*got, "INSERT INTO"); n != 1 {
				t.Fatalf("%d statements for %d rows", n, maxRows)
			}
			exec(m, "DELETE FROM cubby_batch")
			exec(m, *got)
			if n := count(m); n != fmt.Sprint(maxRows) {
				t.Fatalf("%s rows after the paste", n)
			}

			if sc.kind != "MySQL" {
				return
			}
			// A server with a low limit gets more statements, and accepts each.
			before := scalar(t, m, "SELECT @@GLOBAL.max_allowed_packet")
			exec(m, "SET GLOBAL max_allowed_packet = 1048576")
			defer exec(m, "SET GLOBAL max_allowed_packet = "+before)
			exec(m, "DELETE FROM cubby_batch")
			exec(m, "ALTER TABLE cubby_batch MODIFY v MEDIUMTEXT") // TEXT holds 64 KiB here
			for i := range 5 {
				exec(m, fmt.Sprintf("INSERT INTO cubby_batch VALUES (%d, REPEAT('x', 400000))", i))
			}
			// The limit applies to new connections.
			low := connected(t, c)
			lowGot := captureClipboard(low)
			openNamed(t, low, "cubby_batch")
			low.focus = focusGrid
			press(low, "a", "y", "s")
			if low.failed || !strings.Contains(low.flash, "in 3 statements") {
				t.Fatalf("flash = %q", low.flash)
			}
			exec(low, "DELETE FROM cubby_batch")
			for _, stmt := range low.dialect().splitStatements(*lowGot) {
				exec(low, stmt.text)
			}
			if n := count(low); n != "5" {
				t.Fatalf("%s rows after the paste", n)
			}
		})
	}
}

// Every numeric type stays bare, on the Data tab and in a result.
func TestServersCopiedNumbersStayBare(t *testing.T) {
	types := map[string][]string{
		"Postgres": {"SMALLINT", "INTEGER", "BIGINT", "NUMERIC(10, 2)", "REAL", "DOUBLE PRECISION"},
		"MySQL": {"TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "INT UNSIGNED", "BIGINT UNSIGNED",
			"DECIMAL(10, 2)", "DECIMAL(10, 2) UNSIGNED", "FLOAT", "DOUBLE"},
	}
	for _, sc := range serverCases {
		t.Run(sc.kind, func(t *testing.T) {
			m := connected(t, connectionFromEnv(t, sc))
			got := captureClipboard(m)
			var columns, values, want []string
			for i, typ := range types[sc.kind] {
				columns = append(columns, fmt.Sprintf("c%d %s", i, typ))
				values = append(values, "5")
				want = append(want, "5")
				if strings.HasPrefix(typ, "NUMERIC") || strings.HasPrefix(typ, "DECIMAL") {
					want[i] = "5.00"
				}
			}
			mustRun(t, m, "DROP TABLE IF EXISTS cubby_numbers",
				"CREATE TABLE cubby_numbers ("+strings.Join(columns, ", ")+")",
				"INSERT INTO cubby_numbers VALUES ("+strings.Join(values, ", ")+")")
			defer mustRun(t, m, "DROP TABLE cubby_numbers")
			tuple := "(" + strings.Join(want, ", ") + ");"

			openNamed(t, m, "cubby_numbers")
			m.focus = focusGrid
			press(m, "y", "s")
			if !strings.HasSuffix(*got, tuple) {
				t.Fatalf("Data tab:\n%s\nwant %s", *got, tuple)
			}
			runSQL(t, m, "SELECT * FROM cubby_numbers")
			press(m, "y", "s")
			if !strings.HasSuffix(*got, tuple) {
				t.Fatalf("result:\n%s\nwant %s", *got, tuple)
			}
			runSQL(t, m, "SELECT COUNT(*) AS n, SUM(c1) AS s, 'x' AS t, '007' AS z FROM cubby_numbers")
			press(m, "y", "s")
			if !strings.Contains(*got, "(1, 5, 'x', '007');") {
				t.Fatalf("computed result:\n%s", *got)
			}
		})
	}
}
