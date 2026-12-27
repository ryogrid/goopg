package postgresfdw

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
)

// connector makes a new connection. All that needs the session is done before, so
// that connect can run in a goroutine of its own.
type connector struct {
	serverName  string
	params      []client.KV
	invalidated bool // the caller looked up the mapping before it changed

	// checkPassword is pgfdw_security_check.
	checkPassword func(usedPassword bool) error
}

// connect is the part of connect_pg_server that talks to the server. Without cc the
// session is not shown as waiting.
func (k *connector) connect(ctx context.Context, cc *connCache) (*client.Conn, error) {
	if cc == nil {
		cc = &connCache{}
	}
	done := cc.wait(weConnect)
	conn, err := client.ConnectPoll(ctx, k.params)
	done()
	ok := false
	defer func() { // also if it panics
		if !ok && conn != nil {
			conn.Close()
		}
	}()
	if err != nil {
		if isDone(err) {
			return nil, executor.StatementCanceled(err)
		}
		return nil, &executor.ExecError{Code: "08001", Message: fmt.Sprintf("could not connect to server \"%s\"", k.serverName), Detail: err.Error()}
	}
	if err = k.checkPassword(conn.UsedPassword()); err == nil {
		err = (&RemoteConn{Conn: conn, cache: cc}).configureRemoteSession(ctx)
	}
	if err != nil {
		return nil, err
	}
	ok = true
	return conn, nil
}

// pendingConnect is a new connection as RemoteConn.PendingAreq: a goroutine connects,
// configures the session and starts the remote transaction, while the session begins
// the scans, or asks for the estimates, of other servers. Until it is processed,
// RemoteConn.Conn is a closed connection.
type pendingConnect struct {
	entry  *connEntry
	user   *optimizer.UserMapping
	level  int // of the local transaction
	begin  []string
	cancel context.CancelFunc
	done   chan struct{}

	// Written by the goroutine before done is closed.
	conn     *client.Conn
	err      error
	begun    int  // how many commands of begin have succeeded
	stopped  bool // the context ended, that of the statement that began it
	panicked any

	mu      sync.Mutex
	dropped bool // nobody wants the connection any more
}

// startConnect makes the connection of e in the background.
func (cc *connCache) startConnect(ctx *executor.Context, e *connEntry, user *optimizer.UserMapping) (*RemoteConn, error) {
	k, err := cc.newConnector(ctx, e, user)
	if err != nil {
		return nil, err
	}
	p := &pendingConnect{entry: e, user: user, level: nestLevel(ctx), done: make(chan struct{})}
	for depth := 0; depth < p.level; depth++ {
		p.begin = append(p.begin, beginCommand(ctx, depth))
	}
	rc := &RemoteConn{Conn: &client.Conn{}, PendingAreq: p, cache: cc}
	rc.Conn.Close()
	// The entry counts as used by the transaction, as after START TRANSACTION.
	e.conn, e.xactDepth, e.invalidated = rc, p.level, k.invalidated

	c, cancel := context.WithCancel(stmtContext(ctx))
	p.cancel = cancel
	go p.run(c, k)
	return rc, nil
}

func (p *pendingConnect) run(ctx context.Context, k *connector) {
	var conn *client.Conn
	defer func() {
		p.panicked = recover() // for the session, which can report it
		p.stopped = ctx.Err() != nil
		p.mu.Lock()
		defer p.mu.Unlock()
		if conn != nil && p.dropped {
			conn.Close()
		} else {
			p.conn = conn
		}
		close(p.done)
	}()
	if conn, p.err = k.connect(ctx, nil); p.err != nil {
		return
	}
	rc := &RemoteConn{Conn: conn, cache: &connCache{}}
	for _, sql := range p.begin {
		if p.err = rc.doSQLCommand(ctx, sql); p.err != nil {
			return
		}
		p.begun++
	}
}

// drop gives the connection up. The goroutine closes it, or drop if it is made.
func (p *pendingConnect) drop() {
	p.cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropped = true
	if p.conn != nil {
		p.conn.Close()
		p.conn = nil
	}
}

// Process implements PendingRequest: it waits for the connection, on which the
// transaction is open then.
func (p *pendingConnect) Process(ctx *executor.Context) error {
	e, rc := p.entry, p.entry.conn
	if rc == nil || rc.PendingAreq != PendingRequest(p) {
		return internalError("a connection that was being made is gone")
	}
	wait := stmtContext(ctx)
	ended := rc.cache.wait(weConnect)
	select {
	case <-p.done:
	case <-wait.Done():
	}
	ended()
	if err := wait.Err(); err != nil {
		e.dropConnect(0)
		err = executor.StatementCanceled(err)
		rc.PendingAreq = failedConnect{err}
		return err
	}
	p.cancel()
	if p.panicked != nil {
		e.dropConnect(0)
		panic(p.panicked)
	}
	if p.err == nil {
		rc.Conn, rc.PendingAreq = p.conn, nil
		return nil
	}
	// As in GetConnection: once more if it broke before anything was done on it. Also
	// if it was given up by an earlier statement and not by this one.
	var ee *executor.ExecError
	broken := p.conn != nil && p.begun == 0 && errors.As(p.err, &ee) && ee.Code == "08006" && p.conn.Status() == client.StatusBad
	if broken || p.stopped {
		e.dropConnect(0)
		return rc.cache.reconnect(ctx, e, p.user, rc)
	}
	if p.conn != nil {
		// The transaction or a savepoint was refused: as in begin_remote_xact, nobody can
		// use the connection until the local transaction has ended.
		rc.Conn, e.xactDepth, e.changingXactState = p.conn, p.begun, true
	} else {
		e.dropConnect(0)
	}
	rc.PendingAreq = failedConnect{p.err}
	return p.err
}

// failedConnect tells all users of a RemoteConn why there is no connection.
type failedConnect struct{ err error }

// Process implements PendingRequest.
func (p failedConnect) Process(*executor.Context) error { return p.err }

// dropUnasked closes a connection that a transaction of level or deeper has made for an
// estimate only, after one of a relation before it had failed. Upstream had not made it.
func (e *connEntry) dropUnasked(level int) bool {
	if !e.unasked || e.xactDepth < level {
		return false
	}
	e.disconnect()
	e.xactDepth, e.unasked = 0, false
	return true
}

// dropConnect gives up a connection that is still being made, if a transaction of
// level or deeper has asked for it, and is false if there is none. Nothing was done
// on it, and upstream might not have made it.
func (e *connEntry) dropConnect(level int) bool {
	if e.conn == nil {
		return false
	}
	p, ok := e.conn.PendingAreq.(*pendingConnect)
	if !ok || p.level < level {
		return false
	}
	p.drop()
	e.conn.PendingAreq = nil
	e.conn, e.xactDepth = nil, 0
	return true
}

// reconnect makes the connection of e anew and starts the transaction. The scans that
// are begun keep their RemoteConn.
func (cc *connCache) reconnect(ctx *executor.Context, e *connEntry, user *optimizer.UserMapping, rc *RemoteConn) error {
	e.disconnect()
	if err := cc.makeNewConnection(ctx, e, user); err != nil {
		rc.PendingAreq = failedConnect{err}
		return err
	}
	rc.Conn, rc.PendingAreq = e.conn.Conn, nil
	e.conn = rc
	return cc.beginRemoteXact(ctx, e)
}
