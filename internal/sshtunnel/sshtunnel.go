// Package sshtunnel connects to database servers through the system's ssh client.
package sshtunnel

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Tunnel reaches a database server through the system's ssh client, so that
// ~/.ssh/config, the agent, known_hosts and jump hosts all apply. Each database
// connection runs its own "ssh -W", which opens no local port that another local user
// could reach. Host and port in the connection are as seen from the ssh server.
type Tunnel struct {
	Dest string

	mu      sync.Mutex
	failure string // why an ssh never reached the server, until Explain reports it
}

// Open prepares a database handle that dials through the tunnel. It does not connect yet.
func (t *Tunnel) Open(driver, dsn string) (*sql.DB, error) {
	dial := func(_ context.Context, _, addr string) (net.Conn, error) { return t.dial(addr) }
	if driver == "pgx" {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, err
		}
		cfg.DialFunc = dial
		// The host may have a name that only the ssh server can resolve.
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		return stdlib.OpenDB(*cfg), nil
	}
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg.DialFunc = dial
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

// dial starts ssh. It cannot wait for the tunnel: ssh gives no sign of it, and the
// Postgres server waits for the client to speak first. So a failure shows as a read
// error in the driver, which then closes the connection. The process must outlive the
// driver's dial context, so it ends only when that happens.
func (t *Tunnel) dial(addr string) (net.Conn, error) {
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer childIn.Close()
	out, childOut, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	defer childOut.Close()
	childLife, life, err := os.Pipe()
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	defer childLife.Close()

	errs := &tailWriter{}
	cmd := exec.Command("/bin/sh", "-c", sshWatched, "sh",
		// The terminal belongs to the TUI, so ssh must fail instead of prompting.
		"-o", "BatchMode=yes",
		// The reason a forward failed is logged at this level, whatever ssh_config says.
		"-o", "LogLevel=INFO",
		// Notice a dead network, which would otherwise look like a slow server.
		"-o", "ServerAliveInterval=15",
		"-W", addr,
		// Destination is user data: it must not be read as an ssh option.
		"--", t.Dest)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = childIn, childOut, errs
	cmd.ExtraFiles = []*os.File{childLife}
	// A background ControlPersist master can keep stderr open after ssh exits.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		life.Close()
		return nil, fmt.Errorf("ssh: %w", err)
	}
	return &sshConn{in: in, out: out, life: life, addr: tunnelAddr(addr), cmd: cmd, errs: errs, tunnel: t}, nil
}

// sshWatched runs ssh, and ends it when cubby dies, even from SIGKILL. Stdin reaching
// its end is not enough: while a server streams rows, ssh waits for its flow-control
// window to drain, which never happens once nothing reads its stdout. The subshell
// waits on a pipe that only cubby holds open. exec keeps the pid that it kills.
const sshWatched = `(read _ <&3; kill $$) </dev/null >/dev/null 2>&1 &
exec 3<&-
exec ssh "$@"`

// Forget drops a reason left from earlier, such as a background cancel request that
// failed, so that it is not blamed for the next connection attempt.
func (t *Tunnel) Forget() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failure = ""
}

// Explain adds what ssh printed to a failure to connect, because the driver only
// sees the connection end. dial must not clear the reason instead: when a connection
// fails, pgx dials again in the background to send a cancel request.
func (t *Tunnel) Explain(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failure == "" {
		return err
	}
	reason := t.failure
	t.failure = ""
	return fmt.Errorf("ssh: %s (%w)", reason, err)
}

// sshReason picks the reason from what ssh printed: its last lines, because a login
// banner or a warning can come first. ssh starts some of them with its own name.
func sshReason(printed string) string {
	lines := strings.Split(strings.TrimSpace(printed), "\n")
	lines = lines[max(len(lines)-2, 0):]
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(strings.TrimSpace(l), "ssh: ")
	}
	return strings.Join(lines, " ")
}

// tailWriter keeps the end of what ssh prints, so a long session cannot fill memory.
type tailWriter struct{ b []byte }

func (w *tailWriter) Write(p []byte) (int, error) {
	const keep = 1024
	w.b = append(w.b, p...)
	if len(w.b) > keep {
		w.b = w.b[len(w.b)-keep:]
	}
	return len(p), nil
}

// tunnelAddr is the server's address as the ssh server sees it. pgx dials RemoteAddr
// to cancel a query, so it must be the address that dial was given.
type tunnelAddr string

func (a tunnelAddr) Network() string { return "tcp" }
func (a tunnelAddr) String() string  { return string(a) }

// sshConn speaks to the database server over the stdin and stdout of ssh. Pipes
// support deadlines, which both drivers use to cancel work.
type sshConn struct {
	in, out *os.File
	life    *os.File // while open, the watcher in sshWatched keeps waiting
	addr    tunnelAddr
	cmd     *exec.Cmd
	errs    *tailWriter
	tunnel  *Tunnel
	spoke   atomic.Bool // the server sent something, so the tunnel works
	once    sync.Once
}

func (c *sshConn) Read(b []byte) (int, error) {
	n, err := c.out.Read(b)
	if n > 0 {
		c.spoke.Store(true)
	}
	if err == io.EOF {
		// ssh is gone. pgx closes the connection in the background, so learn why now,
		// before the driver hears of it and gives up.
		c.stop()
	}
	return n, err
}

func (c *sshConn) Write(b []byte) (int, error) { return c.in.Write(b) }
func (c *sshConn) LocalAddr() net.Addr         { return c.addr }
func (c *sshConn) RemoteAddr() net.Addr        { return c.addr }

func (c *sshConn) SetDeadline(t time.Time) error {
	if err := c.in.SetDeadline(t); err != nil {
		return err
	}
	return c.out.SetDeadline(t)
}

func (c *sshConn) SetReadDeadline(t time.Time) error  { return c.out.SetDeadline(t) }
func (c *sshConn) SetWriteDeadline(t time.Time) error { return c.in.SetDeadline(t) }

func (c *sshConn) Close() error {
	c.stop()
	c.out.Close()
	return nil
}

// stop ends ssh. Closing stdin lets it deliver what the driver wrote last, such as a
// goodbye to the server, but ssh may be stuck on a dead network, so it gets a second.
func (c *sshConn) stop() {
	c.once.Do(func() {
		c.in.Close()
		kill := time.AfterFunc(time.Second, func() { c.cmd.Process.Kill() })
		c.cmd.Wait()
		kill.Stop()
		c.life.Close()
		if reason := sshReason(string(c.errs.b)); reason != "" && !c.spoke.Load() {
			c.tunnel.mu.Lock()
			c.tunnel.failure = reason
			c.tunnel.mu.Unlock()
		}
	})
}
