package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"time"

	"cubby/internal/sqltext"
	"cubby/internal/sshtunnel"
)

// errSessionLost stops the statement that finds its session gone. Running it on a
// new connection would commit at once what the user meant to run in a transaction.
var errSessionLost = errors.New("connection was lost, so any open transaction and session settings are gone: try again")

// Session is the one server session of a connection. A database/sql pool checks a
// connection between statements, and pgx drops it during a transaction. Statements
// such as BEGIN and SET would then not apply to the next statement, so session
// holds on to one connection. Callers run one statement at a time and read its
// rows to the end before the next. QueryAside is the exception, on another connection.
type Session struct {
	DB     *sql.DB
	tunnel *sshtunnel.Tunnel // what connections go through, if anything

	mu       sync.Mutex
	conn     *sql.Conn
	checked  time.Time // when conn last proved alive; zero means check it again
	stateful bool      // conn may hold a transaction or settings
	inTx     bool      // the user's statements left a transaction open on conn

	schema    string // the schema chosen in the sidebar, if any
	useSchema string // the statement that makes it the default on a new conn
	guard     string // the statement that makes a new conn read-only, if the session is

	Databases bool   // the sidebar lists the server's databases: see BrowsesDatabases
	Database  string // the database this session was opened on from the sidebar, if any
}

func NewSession(db *sql.DB) *Session { return &Session{DB: db} }

// live returns the connection, replacing it if it died. Replacing one that may hold
// state fails once with errSessionLost, so that the user learns of the loss.
func (s *Session) live(ctx context.Context) (*sql.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		// A check per statement would double the round trips of loading a table.
		if time.Since(s.checked) < time.Second {
			return s.conn, nil
		}
		err := s.conn.PingContext(ctx)
		if err == nil {
			s.checked = time.Now()
			return s.conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Returning driver.ErrBadConn closes it, instead of pooling it for reuse.
		s.conn.Raw(func(any) error { return driver.ErrBadConn })
		s.conn.Close()
		s.conn = nil
		s.inTx = false
		if s.stateful {
			s.stateful = false
			return nil, errSessionLost
		}
	}
	if s.tunnel != nil {
		s.tunnel.Forget()
	}
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		if s.tunnel != nil {
			err = s.tunnel.Explain(err)
		}
		return nil, err
	}
	if s.guard != "" {
		// Without the guard, the connection must not run anything.
		if _, err := conn.ExecContext(ctx, s.guard); err != nil {
			conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("could not make the connection read-only: %w", err)
		}
	}
	if s.useSchema != "" {
		if _, err := conn.ExecContext(ctx, s.useSchema); err != nil {
			conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Keeping the statement would fail every later one, if the schema is gone.
			schema := s.schema
			s.schema, s.useSchema = "", ""
			return nil, fmt.Errorf("could not use schema %s again, so none is selected now: %w", schema, err)
		}
	}
	s.conn, s.checked = conn, time.Now()
	return conn, nil
}

// SelectSchema makes schema the default for the session's statements, including on
// a connection that replaces this one. MySQL cannot undo this, except on a new session.
func (s *Session) SelectSchema(ctx context.Context, d sqltext.Dialect, schema string) error {
	stmt := d.UseSchemaSQL(schema)
	if _, err := s.ExecContext(ctx, stmt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schema, s.useSchema = schema, stmt
	return nil
}

func (s *Session) SelectedSchema() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.schema
}

// forgetSchema drops the selection, because a statement replaced the default schema.
func (s *Session) forgetSchema() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schema, s.useSchema = "", ""
}

// Recheck makes the next statement check the connection first.
func (s *Session) Recheck() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checked = time.Time{}
}

func (s *Session) markStateful() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stateful = true
}

// NoteTx records what a statement that succeeded did to the session's transaction.
func (s *Session) NoteTx(d sqltext.Dialect, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inTx = d.TxOpenAfter(text, s.inTx)
}

func (s *Session) InTransaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inTx
}

func (s *Session) PingContext(ctx context.Context) error {
	s.Recheck()
	_, err := s.live(ctx)
	return err
}

func (s *Session) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	conn, err := s.live(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		s.Recheck()
	}
	return rows, err
}

// QueryAside reads on a connection of its own, so it can overlap a statement of the
// session and stays out of any open transaction. It does not see session settings,
// or tables that the session has not committed.
func (s *Session) QueryAside(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.DB.QueryContext(ctx, query, args...)
}

func (s *Session) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	conn, err := s.live(ctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		s.Recheck()
	}
	return res, err
}

func (s *Session) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	conn, err := s.live(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		s.Recheck()
	}
	return tx, err
}

// Close ends the session. It waits for a running statement, so cancel that first.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
	return s.DB.Close()
}

// LoseConnection closes the connection as if the server had ended it. Tests use it.
func (s *Session) LoseConnection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conn.Close()
}
