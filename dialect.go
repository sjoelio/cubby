package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// By default the MySQL driver logs to stderr, over the TUI. Its errors still reach the
// caller.
func init() {
	mysqldriver.SetLogger(log.New(io.Discard, "", 0))
}

// dialect holds what differs between database servers.
type dialect int

const (
	dMySQL dialect = iota
	dPostgres
)

func dialectFor(kind string) dialect {
	if kind == "Postgres" {
		return dPostgres
	}
	return dMySQL
}

func (d dialect) quote(s string) string {
	if d == dMySQL {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// placeholder is the bind parameter for the nth argument, counted from 1.
func (d dialect) placeholder(n int) string {
	if d == dPostgres {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

func (d dialect) insertDefaults(table string) string {
	if d == dMySQL {
		return "INSERT INTO " + table + " () VALUES ()"
	}
	return "INSERT INTO " + table + " DEFAULT VALUES"
}

// selectLimited reads at most limit rows.
func (d dialect) selectLimited(columns, table, orderBy string, limit int) string {
	order := ""
	if orderBy != "" {
		order = " ORDER BY " + orderBy
	}
	return fmt.Sprintf("SELECT %s FROM %s%s LIMIT %d", columns, table, order, limit)
}

// strip blanks string literals, quoted identifiers and comments.
func (d dialect) strip(s string) string {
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
		case c == '\'' || c == '"' || (c == '`' && d == dMySQL):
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
				case d == dPostgres && strings.HasPrefix(s[i:], "/*"):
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
func (d dialect) startsLineComment(s string) bool {
	if d == dMySQL {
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
func (d dialect) opaqueSyntax(text string) bool {
	if d == dPostgres {
		return strings.Contains(text, `\`) || dollarQuoteRe.MatchString(text)
	}
	return strings.Contains(text, `\`) || d.hasExecutableComment(text)
}

// hasExecutableComment reports a comment that the server runs. MariaDB runs what is
// inside /*M! ... */ too.
func (d dialect) hasExecutableComment(text string) bool {
	return d == dMySQL && (strings.Contains(text, "/*!") || strings.Contains(strings.ToUpper(text), "/*M!"))
}

func (d dialect) normalized(text string) string {
	t := strings.TrimSpace(strings.ToUpper(d.strip(text)))
	return strings.TrimRight(t, "; \t\r\n")
}

// isReadOnly decides whether a statement runs without confirmation. Anything it
// cannot classify counts as a write, so the user is asked first. It reads the
// text only: a SELECT that calls a function with side effects still counts as a
// read.
func (d dialect) isReadOnly(text string) bool {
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
		return d == dMySQL
	}
	return false
}

// readOnlySQL makes the server refuse writes in a session's later transactions, which
// include statements that run outside one.
func (d dialect) readOnlySQL() string {
	if d == dPostgres {
		return "SET default_transaction_read_only = on"
	}
	return "SET SESSION TRANSACTION READ ONLY"
}

// returnsRows reports whether a confirmed statement should still show a grid.
func (d dialect) returnsRows(text string) bool {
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

// keepsState reports a statement that can leave a transaction or settings on the
// session.
func (d dialect) keepsState(text string) bool {
	return d.opaqueSyntax(text) || sessionStateRe.MatchString(d.normalized(text))
}

// txOpenAfter reports whether a transaction is open after text ran, given whether one
// was before. It reads the text only: on MySQL, a statement such as CREATE TABLE commits
// without saying so, and this still reports the transaction as open.
func (d dialect) txOpenAfter(text string, open bool) bool {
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

// isTxControl reports a statement that only starts or ends a transaction.
func (d dialect) isTxControl(text string) bool {
	return txStatementRe.MatchString(d.normalized(text))
}

// mergeParams applies user options over defaults, ignoring the case of the keys.
func mergeParams(defaults url.Values, options string) (url.Values, error) {
	user, err := url.ParseQuery(options)
	if err != nil {
		return nil, fmt.Errorf("options: %w", err)
	}
	for k, v := range user {
		for dk := range defaults {
			if strings.EqualFold(dk, k) {
				delete(defaults, dk)
			}
		}
		defaults[k] = v
	}
	return defaults, nil
}

// connectionDSN builds the driver name and DSN. It encrypts when the server
// allows it, without verifying the certificate. Options can make that stricter.
func connectionDSN(c connection) (driver, dsn string, err error) {
	addr := net.JoinHostPort(c.host, c.port)
	if dialectFor(c.kind) == dPostgres {
		q, err := mergeParams(url.Values{
			"sslmode": {"prefer"},
			// Simple protocol allows several statements in one run.
			"default_query_exec_mode": {"simple_protocol"},
		}, c.options)
		if err != nil {
			return "", "", err
		}
		// Without a database the server picks the one named after the user, which
		// often does not exist. postgres nearly always does, and lets the sidebar
		// list the server's databases.
		database := c.database
		if database == "" {
			database = "postgres"
		}
		u := url.URL{Scheme: "postgres", Host: addr, Path: "/" + database, RawQuery: q.Encode()}
		if c.user != "" && c.password != "" {
			u.User = url.UserPassword(c.user, c.password)
		} else if c.user != "" {
			u.User = url.User(c.user)
		}
		return "pgx", u.String(), nil
	}
	if _, err := url.ParseQuery(c.options); err != nil {
		return "", "", fmt.Errorf("options: %w", err)
	}
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = c.user, c.password, "tcp", addr, c.database
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 15 * time.Second
	// Report matched rows, so a save can tell a missing row from an unchanged one.
	cfg.ClientFoundRows = true
	dsn = cfg.FormatDSN()
	if c.options != "" {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + c.options
	}
	return "mysql", dsn, nil
}

// openConnection prepares a session, so that statements such as BEGIN or SET still
// apply to the next statement. It does not connect yet.
func openConnection(c connection) (*session, error) {
	driver, dsn, err := connectionDSN(c)
	if err != nil {
		return nil, err
	}
	var tunnel *sshTunnel
	var db *sql.DB
	if c.ssh != "" {
		tunnel = &sshTunnel{dest: c.ssh}
		db, err = tunnel.open(driver, dsn)
	} else {
		db, err = sql.Open(driver, dsn)
	}
	if err != nil {
		return nil, err
	}
	// One connection for the session, and one for reads beside it. The second closes
	// soon after use, so that it holds no server slot or ssh process while idle.
	db.SetMaxOpenConns(2)
	db.SetConnMaxIdleTime(30 * time.Second)
	s := newSession(db)
	s.tunnel = tunnel
	s.databases = browsesDatabases(c)
	if c.readOnly {
		s.guard = dialectFor(c.kind).readOnlySQL()
	}
	return s, nil
}

// browsesDatabases reports a connection whose sidebar lists the server's databases. A
// Postgres connection without a database lands in the one named after the user, and
// cannot read the others: unlike MySQL schemas, each needs a session of its own.
func browsesDatabases(c connection) bool {
	return dialectFor(c.kind) == dPostgres && c.database == ""
}

// openDatabase prepares a session on database name, with all else as in c, including
// the ssh tunnel and read-only. It does not connect yet.
func openDatabase(c connection, name string) (*session, error) {
	c.database = name
	s, err := openConnection(c)
	if err != nil {
		return nil, err
	}
	s.databases, s.database = true, name
	return s, nil
}

func testConnection(ctx context.Context, c connection) error {
	db, err := openConnection(c)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

// listTablesSQL returns schema, name, and 1 for the session's default schema.
func (d dialect) listTablesSQL() string {
	if d == dPostgres {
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
func (d dialect) currentSchema() string {
	if d == dPostgres {
		return "current_schema()"
	}
	return "DATABASE()"
}

// defaultSchemaSQL returns the session's default schema, or an empty string without one.
func (d dialect) defaultSchemaSQL() string {
	return "SELECT COALESCE(" + d.currentSchema() + ", '')"
}

// useSchemaSQL makes schema the session's default schema.
func (d dialect) useSchemaSQL(schema string) string {
	if d == dPostgres {
		return "SET search_path TO " + d.quote(schema)
	}
	return "USE " + d.quote(schema)
}

// listSchemasSQL returns the name of each user schema. On Postgres it reads
// pg_namespace, because INFORMATION_SCHEMA.SCHEMATA hides schemas the user does not own.
func (d dialect) listSchemasSQL() string {
	if d == dPostgres {
		return `SELECT nspname FROM pg_namespace
			WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'
			ORDER BY 1`
	}
	return `SELECT SCHEMA_NAME FROM INFORMATION_SCHEMA.SCHEMATA
		WHERE SCHEMA_NAME NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		ORDER BY 1`
}

// listDatabasesSQL returns the name of each Postgres database that accepts connections,
// leaving out the templates that new databases are copied from.
const listDatabasesSQL = `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1`

// createSchemaSQL, dropSchemaSQL and renameSchemaSQL are the same on both servers where
// they exist: MySQL takes SCHEMA as a synonym for DATABASE.
func (d dialect) createSchemaSQL(name string) string {
	return "CREATE SCHEMA " + d.quote(name)
}

func (d dialect) dropSchemaSQL(name string) string {
	return "DROP SCHEMA " + d.quote(name)
}

func (d dialect) renameSchemaSQL(from, to string) string {
	return "ALTER SCHEMA " + d.quote(from) + " RENAME TO " + d.quote(to)
}

// canRenameSchema is false on MySQL, which has no statement for it.
func (d dialect) canRenameSchema() bool { return d == dPostgres }

// schemaTablesSQL returns the same columns as listTablesSQL for one schema.
func (d dialect) schemaTablesSQL() string {
	return fmt.Sprintf(`SELECT TABLE_SCHEMA, TABLE_NAME, CASE WHEN TABLE_SCHEMA = %s THEN 1 ELSE 0 END
		FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE' AND TABLE_SCHEMA = %s
		ORDER BY 2`, d.currentSchema(), d.placeholder(1))
}

// columnsSQL returns name, type, YES or NO for nullable, default, 1 if the server fills
// the column in itself, as for a generated or auto-numbered column, else 0, and 1 if the
// column is generated, so that an insert must leave it out, else 0.
func (d dialect) columnsSQL() string {
	generated := `GENERATION_EXPRESSION <> ''`
	serverFilled := generated + ` OR EXTRA LIKE '%auto_increment%'`
	if d == dPostgres {
		generated = `IS_GENERATED = 'ALWAYS'`
		serverFilled = generated + ` OR IS_IDENTITY = 'YES'`
	}
	return fmt.Sprintf(`SELECT COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
			CASE WHEN %s THEN 1 ELSE 0 END,
			CASE WHEN %s THEN 1 ELSE 0 END
		FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s
		ORDER BY ORDINAL_POSITION`, serverFilled, generated, d.placeholder(1), d.placeholder(2))
}

// isBinaryType reports whether a column of this type, as columnsSQL names it, holds bytes.
func (d dialect) isBinaryType(name string) bool {
	if d == dPostgres {
		return name == "bytea"
	}
	return slices.Contains([]string{"binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "bit"}, name)
}

// postgresDriverTypes maps the names the Postgres driver gives types to those of columnsSQL.
var postgresDriverTypes = map[string]string{
	"int2": "smallint", "int4": "integer", "int8": "bigint",
	"float4": "real", "float8": "double precision", "bool": "boolean",
}

// resultTypes names the type of each column of a result, as columnsSQL would. A type that
// has no such name keeps the driver's, which literal treats like any other text.
func (d dialect) resultTypes(rows *sql.Rows) []string {
	columns, err := rows.ColumnTypes()
	if err != nil {
		return nil
	}
	types := make([]string, len(columns))
	for i, c := range columns {
		name := strings.ToLower(c.DatabaseTypeName())
		if d == dPostgres {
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

// isNumericType reports whether a column of this type, as columnsSQL names it, holds numbers.
func (d dialect) isNumericType(name string) bool {
	if d == dPostgres {
		return slices.Contains([]string{"smallint", "integer", "bigint", "numeric", "real", "double precision"}, name)
	}
	return slices.Contains([]string{"tinyint", "smallint", "mediumint", "int", "bigint", "decimal", "float", "double"}, name)
}

var (
	binaryCellRe = regexp.MustCompile(`^0x(?:[0-9a-f]{2})+$`)
	// MySQL reads a backslash in a string as an escape, unless sql_mode has NO_BACKSLASH_ESCAPES.
	mysqlStringEscaper = strings.NewReplacer(`\`, `\\`, `'`, `''`, "\x00", `\0`)
)

// literal writes a cell as SQL that stores the same value in a column of the given type,
// as columnsSQL names it. Without a known type a value is quoted, which both servers
// convert to the column's type: an unquoted 007 would lose its zeros in a text column.
// A cell that holds the text NULL cannot be told from NULL: see formatValue.
func (d dialect) literal(v, typ string) string {
	switch {
	case v == "NULL":
		return v
	case d.isBinaryType(typ):
		return d.binaryLiteral(v)
	case d.isNumericType(typ) && numberRe.MatchString(v):
		return v
	case d == dPostgres && typ == "boolean" && (v == "true" || v == "false"):
		return v
	case d == dMySQL:
		return "'" + mysqlStringEscaper.Replace(v) + "'"
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// binaryLiteral writes a binary cell, which formatValue shows as text when it is valid
// UTF-8 and otherwise as 0x and hex digits.
func (d dialect) binaryLiteral(v string) string {
	digits := hex.EncodeToString([]byte(v))
	if binaryCellRe.MatchString(v) {
		digits = v[2:]
	}
	switch {
	case d == dPostgres:
		return `'\x` + digits + `'`
	case digits == "":
		return "''"
	}
	return "0x" + digits
}

const (
	// A Postgres protocol message holds at most 1 GiB, whatever the server's settings.
	postgresMaxMessage = 1 << 30
	// Used when a MySQL server does not say: no default for max_allowed_packet is lower.
	mysqlFallbackPacket = 1 << 20
	// Room for what a server counts besides the statement's text.
	statementMargin = 1 << 10
)

// maxStatementBytes is how long a statement this server accepts can be. Copied rows are
// literals, not bind parameters, so length is the only limit on how many fit.
func maxStatementBytes(ctx context.Context, db *session, d dialect) int {
	if d == dPostgres {
		return postgresMaxMessage - statementMargin
	}
	packet := mysqlFallbackPacket
	if rows, err := db.QueryAside(ctx, "SELECT @@max_allowed_packet"); err == nil {
		if _, data, _, err := readRows(rows, 0, nil); err == nil && len(data) == 1 {
			if n, err := strconv.Atoi(data[0][0]); err == nil {
				packet = n
			}
		}
	}
	return packet - statementMargin
}

const originPrimary = "PRIMARY KEY"

// indexesSQL returns name, columns joined by ", ", true or false for unique, and
// origin.
func (d dialect) indexesSQL() string {
	if d == dPostgres {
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

// foreignKeysSQL returns the foreign keys from or to a table, given its schema and name
// twice. Each row is one column of a key: constraint, schema, table, column, referenced
// schema, referenced table and referenced column, with a key's columns in order.
func (d dialect) foreignKeysSQL() string {
	if d == dPostgres {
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

// constraintsSQL returns name, type and definition.
func (d dialect) constraintsSQL() string {
	if d == dPostgres {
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
