package tui

import (
	"context"
	"cubby/internal/sqltext"
	"cubby/internal/sshtunnel"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// By default the MySQL driver logs to stderr, over the TUI. Its errors still reach the
// caller.
func init() {
	mysqldriver.SetLogger(log.New(io.Discard, "", 0))
}

type connection struct {
	name, kind, host, port, user, database string
	password, options                      string // the password is saved in the keychain: see store.go
	ssh                                    string // ssh destination to tunnel through, if any
	readOnly                               bool   // the server and the UI refuse writes
	connected                              bool
	db                                     *session // open once connected
	opened                                 *session // on the database opened in the sidebar, if any
}

// session is what the connection's statements run on: the database opened in the
// sidebar, if any, or else the one it connected to.
func (c connection) session() *session {
	if c.opened != nil {
		return c.opened
	}
	return c.db
}

// close ends the connection's sessions.
func (c connection) close() {
	if c.opened != nil {
		c.opened.Close()
	}
	if c.db != nil {
		c.db.Close()
	}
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
	if sqltext.DialectFor(c.kind) == sqltext.Postgres {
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
	var tunnel *sshtunnel.Tunnel
	var db *sql.DB
	if c.ssh != "" {
		tunnel = &sshtunnel.Tunnel{Dest: c.ssh}
		db, err = tunnel.Open(driver, dsn)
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
		s.guard = sqltext.DialectFor(c.kind).ReadOnlySQL()
	}
	return s, nil
}

// browsesDatabases reports a connection whose sidebar lists the server's databases. A
// Postgres connection without a database lands in the one named after the user, and
// cannot read the others: unlike MySQL schemas, each needs a session of its own.
func browsesDatabases(c connection) bool {
	return sqltext.DialectFor(c.kind) == sqltext.Postgres && c.database == ""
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
