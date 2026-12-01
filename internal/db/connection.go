package db

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"cubby/internal/sqltext"
	"cubby/internal/sshtunnel"
)

// By default the MySQL driver logs to stderr, over the TUI. Its errors still reach the
// caller.
func init() {
	mysqldriver.SetLogger(log.New(io.Discard, "", 0))
}

type Connection struct {
	Name, Kind, Host, Port, User, Database string
	Password, Options                      string // the password is saved in the keychain: see package store
	SSH                                    string // ssh destination to tunnel through, if any
	ReadOnly                               bool   // the server and the UI refuse writes
	Connected                              bool
	DB                                     *Session // open once connected
	Opened                                 *Session // on the database opened in the sidebar, if any
}

// Session is what the connection's statements run on: the database opened in the
// sidebar, if any, or else the one it connected to.
func (c Connection) Session() *Session {
	if c.Opened != nil {
		return c.Opened
	}
	return c.DB
}

// Close ends the connection's sessions.
func (c Connection) Close() {
	if c.Opened != nil {
		c.Opened.Close()
	}
	if c.DB != nil {
		c.DB.Close()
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

// ConnectionDSN builds the driver name and DSN. It encrypts when the server
// allows it, without verifying the certificate. Options can make that stricter.
func ConnectionDSN(c Connection) (driver, dsn string, err error) {
	addr := net.JoinHostPort(c.Host, c.Port)
	if sqltext.DialectFor(c.Kind) == sqltext.Postgres {
		q, err := mergeParams(url.Values{
			"sslmode": {"prefer"},
			// Simple protocol allows several statements in one run.
			"default_query_exec_mode": {"simple_protocol"},
		}, c.Options)
		if err != nil {
			return "", "", err
		}
		// Without a database the server picks the one named after the user, which
		// often does not exist. postgres nearly always does, and lets the sidebar
		// list the server's databases.
		database := c.Database
		if database == "" {
			database = "postgres"
		}
		u := url.URL{Scheme: "postgres", Host: addr, Path: "/" + database, RawQuery: q.Encode()}
		if c.User != "" && c.Password != "" {
			u.User = url.UserPassword(c.User, c.Password)
		} else if c.User != "" {
			u.User = url.User(c.User)
		}
		return "pgx", u.String(), nil
	}
	if _, err := url.ParseQuery(c.Options); err != nil {
		return "", "", fmt.Errorf("options: %w", err)
	}
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = c.User, c.Password, "tcp", addr, c.Database
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 15 * time.Second
	// Report matched rows, so a save can tell a missing row from an unchanged one.
	cfg.ClientFoundRows = true
	dsn = cfg.FormatDSN()
	if c.Options != "" {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + c.Options
	}
	return "mysql", dsn, nil
}

// OpenConnection prepares a session, so that statements such as BEGIN or SET still
// apply to the next statement. It does not connect yet.
func OpenConnection(c Connection) (*Session, error) {
	driver, dsn, err := ConnectionDSN(c)
	if err != nil {
		return nil, err
	}
	var tunnel *sshtunnel.Tunnel
	var db *sql.DB
	if c.SSH != "" {
		tunnel = &sshtunnel.Tunnel{Dest: c.SSH}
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
	s := NewSession(db)
	s.tunnel = tunnel
	s.Databases = BrowsesDatabases(c)
	if c.ReadOnly {
		s.guard = sqltext.DialectFor(c.Kind).ReadOnlySQL()
	}
	return s, nil
}

// BrowsesDatabases reports a connection whose sidebar lists the server's databases. A
// Postgres connection without a database lands in the one named after the user, and
// cannot read the others: unlike MySQL schemas, each needs a session of its own.
func BrowsesDatabases(c Connection) bool {
	return sqltext.DialectFor(c.Kind) == sqltext.Postgres && c.Database == ""
}

// OpenDatabase prepares a session on database name, with all else as in c, including
// the ssh tunnel and read-only. It does not connect yet.
func OpenDatabase(c Connection, name string) (*Session, error) {
	c.Database = name
	s, err := OpenConnection(c)
	if err != nil {
		return nil, err
	}
	s.Databases, s.Database = true, name
	return s, nil
}

func CheckConnection(ctx context.Context, c Connection) error {
	db, err := OpenConnection(c)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}
