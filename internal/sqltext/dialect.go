// Package sqltext reads and writes SQL text for each supported server: quoting,
// literals, catalog queries, lexing, splitting scripts into statements, and finding
// the tables a statement reads.
package sqltext

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Dialect holds what differs between database servers.
type Dialect int

const (
	MySQL Dialect = iota
	Postgres
)

func DialectFor(kind string) Dialect {
	if kind == "Postgres" {
		return Postgres
	}
	return MySQL
}

func (d Dialect) Quote(s string) string {
	if d == MySQL {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Placeholder is the bind parameter for the nth argument, counted from 1.
func (d Dialect) Placeholder(n int) string {
	if d == Postgres {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

func (d Dialect) InsertDefaults(table string) string {
	if d == MySQL {
		return "INSERT INTO " + table + " () VALUES ()"
	}
	return "INSERT INTO " + table + " DEFAULT VALUES"
}

// SelectLimited reads at most limit rows.
func (d Dialect) SelectLimited(columns, table, orderBy string, limit int) string {
	order := ""
	if orderBy != "" {
		order = " ORDER BY " + orderBy
	}
	return fmt.Sprintf("SELECT %s FROM %s%s LIMIT %d", columns, table, order, limit)
}

// strip blanks string literals, quoted identifiers and comments.
func (d Dialect) strip(s string) string {
	var b strings.Builder
	skipTo := func(i int, closer byte) int {
		for i++; i < len(s); i++ {
			if s[i] == closer {
				if i+1 < len(s) && s[i+1] == closer {
					i++
					continue
				}
				break
			}
		}
		return i
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'' || c == '"' || (c == '`' && d == MySQL):
			i = skipTo(i, c)
			b.WriteByte(' ')
		case d.startsLineComment(s[i:]):
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			// Block comments nest on Postgres, but not on MySQL.
			depth := 1
			for i += 2; i < len(s) && depth > 0; i++ {
				switch {
				case d == Postgres && strings.HasPrefix(s[i:], "/*"):
					depth++
					i++
				case strings.HasPrefix(s[i:], "*/"):
					depth--
					i++
				}
			}
			i--
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// startsLineComment reports whether s starts with a comment that runs to the end of the
// line. On MySQL, "--" needs a space or control character after it: 5--1 is arithmetic.
func (d Dialect) startsLineComment(s string) bool {
	if d == MySQL {
		return s[0] == '#' || (strings.HasPrefix(s, "--") && (len(s) == 2 || s[2] <= ' '))
	}
	return strings.HasPrefix(s, "--")
}

var (
	writeInCTERe   = regexp.MustCompile(`\b(INSERT|UPDATE|DELETE|MERGE|TRUNCATE|DROP|ALTER|CREATE|INTO|EXECUTE)\b`)
	selectWriteRe  = regexp.MustCompile(`\b(INTO|FOR\s+(NO\s+KEY\s+)?UPDATE)\b`)
	firstWordRe    = regexp.MustCompile(`^[A-Z]+`)
	dollarQuoteRe  = regexp.MustCompile(`\$\w*\$`)
	sessionStateRe = regexp.MustCompile(`(?:^|;)\s*(?:BEGIN|START|SET|USE|SAVEPOINT|LOCK)\b`)
	txStatementRe  = regexp.MustCompile(`^\s*(BEGIN|START\s+TRANSACTION|COMMIT|END|ROLLBACK|ABORT)\b(.*)$`)
	txChainRe      = regexp.MustCompile(`\bAND\s+CHAIN\b`)
	txToSavepoint  = regexp.MustCompile(`^\s*TO\b|^\s*(WORK|TRANSACTION)\s+TO\b`)
)

// opaqueSyntax reports text that strip cannot read reliably, such as backslash
// escapes. It could hide a second statement, so such text needs confirmation.
func (d Dialect) opaqueSyntax(text string) bool {
	if d == Postgres {
		return strings.Contains(text, `\`) || dollarQuoteRe.MatchString(text)
	}
	return strings.Contains(text, `\`) || d.hasExecutableComment(text)
}

// hasExecutableComment reports a comment that the server runs. MariaDB runs what is
// inside /*M! ... */ too.
func (d Dialect) hasExecutableComment(text string) bool {
	return d == MySQL && (strings.Contains(text, "/*!") || strings.Contains(strings.ToUpper(text), "/*M!"))
}

func (d Dialect) normalized(text string) string {
	t := strings.TrimSpace(strings.ToUpper(d.strip(text)))
	return strings.TrimRight(t, "; \t\r\n")
}

// IsReadOnly decides whether a statement runs without confirmation. Anything it
// cannot classify counts as a write, so the user is asked first. It reads the
// text only: a SELECT that calls a function with side effects still counts as a
// read.
func (d Dialect) IsReadOnly(text string) bool {
	if d.opaqueSyntax(text) {
		return false
	}
	t := d.normalized(text)
	if strings.Contains(t, ";") {
		return false
	}
	switch firstWordRe.FindString(t) {
	case "SELECT":
		return !selectWriteRe.MatchString(t)
	case "VALUES":
		return true
	case "EXPLAIN", "WITH":
		// EXPLAIN ANALYZE runs the statement on Postgres.
		return !writeInCTERe.MatchString(t)
	case "SHOW":
		return true
	case "DESCRIBE", "DESC":
		return d == MySQL
	}
	return false
}

// ReadOnlySQL makes the server refuse writes in a session's later transactions, which
// include statements that run outside one.
func (d Dialect) ReadOnlySQL() string {
	if d == Postgres {
		return "SET default_transaction_read_only = on"
	}
	return "SET SESSION TRANSACTION READ ONLY"
}

// ReturnsRows reports whether a confirmed statement should still show a grid.
func (d Dialect) ReturnsRows(text string) bool {
	t := d.normalized(text)
	if strings.Contains(t, ";") {
		return false
	}
	switch firstWordRe.FindString(t) {
	case "SELECT", "VALUES", "SHOW", "DESCRIBE", "DESC":
		return true
	case "EXPLAIN", "WITH":
		return !writeInCTERe.MatchString(t)
	}
	return false
}

// KeepsState reports a statement that can leave a transaction or settings on the
// session.
func (d Dialect) KeepsState(text string) bool {
	return d.opaqueSyntax(text) || sessionStateRe.MatchString(d.normalized(text))
}

// TxOpenAfter reports whether a transaction is open after text ran, given whether one
// was before. It reads the text only: on MySQL, a statement such as CREATE TABLE commits
// without saying so, and this still reports the transaction as open.
func (d Dialect) TxOpenAfter(text string, open bool) bool {
	for _, stmt := range strings.Split(d.normalized(text), ";") {
		m := txStatementRe.FindStringSubmatch(stmt)
		switch {
		case m == nil:
		case m[1] == "ROLLBACK" && txToSavepoint.MatchString(m[2]):
		case m[1] == "BEGIN" || strings.HasPrefix(m[1], "START"):
			open = true
		default:
			open = txChainRe.MatchString(m[2])
		}
	}
	return open
}

// IsTxControl reports a statement that only starts or ends a transaction.
func (d Dialect) IsTxControl(text string) bool {
	return txStatementRe.MatchString(d.normalized(text))
}

// ListTablesSQL returns schema, name, and 1 for the session's default schema.
func (d Dialect) ListTablesSQL() string {
	if d == Postgres {
		return `SELECT TABLE_SCHEMA, TABLE_NAME, CASE WHEN TABLE_SCHEMA = current_schema() THEN 1 ELSE 0 END
			FROM INFORMATION_SCHEMA.TABLES
			WHERE TABLE_TYPE = 'BASE TABLE' AND TABLE_SCHEMA NOT IN ('pg_catalog', 'information_schema')
			ORDER BY 3 DESC, 1, 2`
	}
	return `SELECT TABLE_SCHEMA, TABLE_NAME, CASE WHEN TABLE_SCHEMA = DATABASE() THEN 1 ELSE 0 END
		FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'
		AND TABLE_SCHEMA = DATABASE()
		ORDER BY 3 DESC, 1, 2`
}

// currentSchema is the SQL function that names the session's default schema.
func (d Dialect) currentSchema() string {
	if d == Postgres {
		return "current_schema()"
	}
	return "DATABASE()"
}

// DefaultSchemaSQL returns the session's default schema, or an empty string without one.
func (d Dialect) DefaultSchemaSQL() string {
	return "SELECT COALESCE(" + d.currentSchema() + ", '')"
}

// UseSchemaSQL makes schema the session's default schema.
func (d Dialect) UseSchemaSQL(schema string) string {
	if d == Postgres {
		return "SET search_path TO " + d.Quote(schema)
	}
	return "USE " + d.Quote(schema)
}

// ListSchemasSQL returns the name of each user schema. On Postgres it reads
// pg_namespace, because INFORMATION_SCHEMA.SCHEMATA hides schemas the user does not own.
func (d Dialect) ListSchemasSQL() string {
	if d == Postgres {
		return `SELECT nspname FROM pg_namespace
			WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'
			ORDER BY 1`
	}
	return `SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA
		WHERE SCHEMA_NAME NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		ORDER BY 1`
}

// ListDatabasesSQL returns the name of each Postgres database that accepts connections,
// leaving out the templates that new databases are copied from.
const ListDatabasesSQL = `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1`

// CreateSchemaSQL, DropSchemaSQL and RenameSchemaSQL are the same on both servers where
// they exist: MySQL takes SCHEMA as a synonym for DATABASE.
func (d Dialect) CreateSchemaSQL(name string) string {
	return "CREATE SCHEMA " + d.Quote(name)
}

func (d Dialect) DropSchemaSQL(name string) string {
	return "DROP SCHEMA " + d.Quote(name)
}

func (d Dialect) RenameSchemaSQL(from, to string) string {
	return "ALTER SCHEMA " + d.Quote(from) + " RENAME TO " + d.Quote(to)
}

// CanRenameSchema is false on MySQL, which has no statement for it.
func (d Dialect) CanRenameSchema() bool { return d == Postgres }

// SchemaTablesSQL returns the same columns as ListTablesSQL for one schema.
func (d Dialect) SchemaTablesSQL() string {
	return fmt.Sprintf(`SELECT TABLE_SCHEMA, TABLE_NAME, CASE WHEN TABLE_SCHEMA = %s THEN 1 ELSE 0 END
		FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE' AND TABLE_SCHEMA = %s
		ORDER BY 2`, d.currentSchema(), d.Placeholder(1))
}

// ColumnsSQL returns name, type, YES or NO for nullable, default, 1 if the server fills
// the column in itself, as for a generated or auto-numbered column, else 0, and 1 if the
// column is generated, so that an insert must leave it out, else 0.
func (d Dialect) ColumnsSQL() string {
	generated := `GENERATION_EXPRESSION <> ''`
	serverFilled := generated + ` OR EXTRA LIKE '%auto_increment%'`
	if d == Postgres {
		generated = `IS_GENERATED = 'ALWAYS'`
		serverFilled = generated + ` OR IS_IDENTITY = 'YES'`
	}
	return fmt.Sprintf(`SELECT COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
			CASE WHEN %s THEN 1 ELSE 0 END,
			CASE WHEN %s THEN 1 ELSE 0 END
		FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s
		ORDER BY ORDINAL_POSITION`, serverFilled, generated, d.Placeholder(1), d.Placeholder(2))
}

// IsBinaryType reports whether a column of this type, as ColumnsSQL names it, holds bytes.
func (d Dialect) IsBinaryType(name string) bool {
	if d == Postgres {
		return name == "bytea"
	}
	return slices.Contains([]string{"binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "bit"}, name)
}

// postgresDriverTypes maps the names the Postgres driver gives types to those of ColumnsSQL.
var postgresDriverTypes = map[string]string{
	"int2": "smallint", "int4": "integer", "int8": "bigint",
	"float4": "real", "float8": "double precision", "bool": "boolean",
}

// ResultTypes names the type of each column of a result, as ColumnsSQL would. A type that
// has no such name keeps the driver's, which literal treats like any other text.
func (d Dialect) ResultTypes(rows *sql.Rows) []string {
	columns, err := rows.ColumnTypes()
	if err != nil {
		return nil
	}
	types := make([]string, len(columns))
	for i, c := range columns {
		name := strings.ToLower(c.DatabaseTypeName())
		if d == Postgres {
			if known, ok := postgresDriverTypes[name]; ok {
				name = known
			}
		} else {
			name = strings.TrimPrefix(name, "unsigned ")
		}
		types[i] = name
	}
	return types
}

// isNumericType reports whether a column of this type, as ColumnsSQL names it, holds numbers.
func (d Dialect) isNumericType(name string) bool {
	if d == Postgres {
		return slices.Contains([]string{"smallint", "integer", "bigint", "numeric", "real", "double precision"}, name)
	}
	return slices.Contains([]string{"tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double"}, name)
}

var (
	binaryCellRe = regexp.MustCompile(`^0x(?:[0-9a-f]{2})+$`)
	// MySQL reads a backslash in a string as an escape, unless sql_mode has NO_BACKSLASH_ESCAPES.
	mysqlStringEscaper = strings.NewReplacer(`\`, `\\`, `'`, `''`, "\x00", `\0`)
)

// Literal writes a cell as SQL that stores the same value in a column of the given type,
// as ColumnsSQL names it. Without a known type a value is quoted, which both servers
// convert to the column's type: an unquoted 007 would lose its zeros in a text column.
// A cell that holds the text NULL cannot be told from NULL: see formatValue.
func (d Dialect) Literal(v, typ string) string {
	switch {
	case v == "NULL":
		return v
	case d.IsBinaryType(typ):
		return d.binaryLiteral(v)
	case d.isNumericType(typ) && IsNumber(v):
		return v
	case d == Postgres && typ == "boolean" && (v == "true" || v == "false"):
		return v
	case d == MySQL:
		return "'" + mysqlStringEscaper.Replace(v) + "'"
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// binaryLiteral writes a binary cell, which formatValue shows as text when it is valid
// UTF-8 and otherwise as 0x and hex digits.
func (d Dialect) binaryLiteral(v string) string {
	digits := hex.EncodeToString([]byte(v))
	if binaryCellRe.MatchString(v) {
		digits = v[2:]
	}
	switch {
	case d == Postgres:
		return `'\x` + digits + `'`
	case digits == "":
		return "''"
	}
	return "0x" + digits
}

const OriginPrimary = "PRIMARY KEY"

// IndexesSQL returns name, columns joined by ", ", true or false for unique, and
// origin.
func (d Dialect) IndexesSQL() string {
	if d == Postgres {
		return `SELECT i.relname,
				(SELECT string_agg(a.attname::text, ', ' ORDER BY k.ord)
				 FROM unnest(ix.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				 JOIN pg_attribute a ON a.attrelid = ix.indrelid AND a.attnum = k.attnum),
				CASE WHEN ix.indisunique THEN 'true' ELSE 'false' END,
				CASE WHEN ix.indisprimary THEN 'PRIMARY KEY'
					WHEN EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid = ix.indexrelid AND c.contype = 'u')
					THEN 'UNIQUE constraint' ELSE 'CREATE INDEX' END
			FROM pg_index ix
			JOIN pg_class i ON i.oid = ix.indexrelid
			JOIN pg_class t ON t.oid = ix.indrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace
			WHERE n.nspname = $1 AND t.relname = $2 ORDER BY i.relname`
	}
	return `SELECT INDEX_NAME, GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX SEPARATOR ', '),
				CASE WHEN MIN(NON_UNIQUE) = 0 THEN 'true' ELSE 'false' END,
				CASE WHEN INDEX_NAME = 'PRIMARY' THEN 'PRIMARY KEY'
					WHEN MIN(NON_UNIQUE) = 0 THEN 'UNIQUE constraint' ELSE 'CREATE INDEX' END
			FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
			GROUP BY INDEX_NAME ORDER BY INDEX_NAME`
}

// ForeignKeysSQL returns the foreign keys from or to a table, given its schema and name
// twice. Each row is one column of a key: constraint, schema, table, column, referenced
// schema, referenced table and referenced column, with a key's columns in order.
func (d Dialect) ForeignKeysSQL() string {
	if d == Postgres {
		// A partition's copy of its parent's key has a conparentid, and would repeat it.
		return `SELECT c.conname, sn.nspname, s.relname, sa.attname, rn.nspname, r.relname, ra.attname
			FROM pg_constraint c
			JOIN pg_class s ON s.oid = c.conrelid
			JOIN pg_namespace sn ON sn.oid = s.relnamespace
			JOIN pg_class r ON r.oid = c.confrelid
			JOIN pg_namespace rn ON rn.oid = r.relnamespace
			CROSS JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS k(col, refcol, ord)
			JOIN pg_attribute sa ON sa.attrelid = c.conrelid AND sa.attnum = k.col
			JOIN pg_attribute ra ON ra.attrelid = c.confrelid AND ra.attnum = k.refcol
			WHERE c.contype = 'f' AND c.conparentid = 0
				AND ((sn.nspname = $1 AND s.relname = $2) OR (rn.nspname = $3 AND r.relname = $4))
			ORDER BY 2, 3, 1, k.ord`
	}
	return `SELECT CONSTRAINT_NAME, TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME,
			REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
		FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
		WHERE REFERENCED_TABLE_NAME IS NOT NULL
			AND ((TABLE_SCHEMA = ? AND TABLE_NAME = ?) OR (REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME = ?))
		ORDER BY 2, 3, 1, ORDINAL_POSITION`
}

// ConstraintsSQL returns name, type and definition.
func (d Dialect) ConstraintsSQL() string {
	if d == Postgres {
		return `SELECT c.conname,
				CASE c.contype WHEN 'p' THEN 'PRIMARY KEY' WHEN 'u' THEN 'UNIQUE' WHEN 'f' THEN 'FOREIGN KEY'
					WHEN 'c' THEN 'CHECK' ELSE c.contype::text END,
				pg_get_constraintdef(c.oid)
			FROM pg_constraint c
			JOIN pg_class t ON t.oid = c.conrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace
			WHERE n.nspname = $1 AND t.relname = $2 ORDER BY 2, 1`
	}
	// A CHECK constraint has no key columns, so it needs the outer join and has no
	// definition here: MySQL before 8.0.16 lacks the table that holds its clause.
	return `SELECT tc.CONSTRAINT_NAME, tc.CONSTRAINT_TYPE,
				COALESCE(CONCAT('(', GROUP_CONCAT(k.COLUMN_NAME ORDER BY k.ORDINAL_POSITION SEPARATOR ', '), ')',
					COALESCE(CONCAT(' REFERENCES ', MAX(k.REFERENCED_TABLE_NAME), ' (',
						GROUP_CONCAT(k.REFERENCED_COLUMN_NAME ORDER BY k.ORDINAL_POSITION SEPARATOR ', '), ')'), '')), '')
			FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS tc
			LEFT JOIN INFORMATION_SCHEMA.KEY_COLUMN_USAGE k ON k.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA
				AND k.CONSTRAINT_NAME = tc.CONSTRAINT_NAME AND k.TABLE_NAME = tc.TABLE_NAME
			WHERE tc.TABLE_SCHEMA = ? AND tc.TABLE_NAME = ?
			GROUP BY tc.CONSTRAINT_NAME, tc.CONSTRAINT_TYPE ORDER BY 2, 1`
}

var numberRe = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

// IsNumber reports text that reads as a plain decimal number.
func IsNumber(s string) bool { return numberRe.MatchString(s) }
