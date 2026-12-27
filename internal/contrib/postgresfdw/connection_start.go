package postgresfdw

import (
	"context"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
)

// pendingStart is START TRANSACTION as RemoteConn.PendingAreq. It is sent to the
// servers of all asynchronous scans before the first answer is read (Begun).
// Nothing else is sent before that, so that a cached connection that turns out
// to be dead can still be made anew, as in GetConnection.
type pendingStart struct {
	entry *connEntry
	user  *optimizer.UserMapping
	sql   string
}

// startBegin sends START TRANSACTION.
func (e *connEntry) startBegin(ctx *executor.Context, user *optimizer.UserMapping) error {
	sql := startCommand(ctx)
	if err := e.conn.doSQLCommandBegin(sql); err != nil {
		return err
	}
	e.xactDepth = 1
	e.conn.PendingAreq = &pendingStart{entry: e, user: user, sql: sql}
	return nil
}

// end reads the answer. lost says that the connection was dead.
func (p *pendingStart) end(ctx context.Context) (lost bool, err error) {
	e := p.entry
	res, err := e.conn.lastResult(ctx)
	if err != nil {
		return false, err // cancelled; the abort reads the answer
	}
	e.conn.PendingAreq = nil
	if res != nil && res.Status == client.CommandOK {
		return false, nil
	}
	report := e.conn.ReportError(res, p.sql)
	e.xactDepth = 0
	if report.Code == "08006" && e.conn.Status() == client.StatusBad {
		return true, report
	}
	e.changingXactState = true
	return false, report
}

// Process implements PendingRequest.
func (p *pendingStart) Process(ctx *executor.Context) error {
	lost, err := p.end(stmtContext(ctx))
	if !lost {
		return err
	}
	// The scans that are begun keep their RemoteConn.
	e, conn := p.entry, p.entry.conn
	cc := conn.cache
	e.disconnect()
	if err := cc.makeNewConnection(ctx, e, p.user); err != nil {
		return err
	}
	conn.Conn = e.conn.Conn
	e.conn = conn
	return cc.beginRemoteXact(ctx, e)
}

// startLost is for the abort when a START TRANSACTION is pending. If the
// connection was dead, it closes it and returns true: nothing has to be aborted,
// and nobody has to know.
func (e *connEntry) startLost() bool {
	p, ok := e.conn.PendingAreq.(*pendingStart)
	if !ok {
		return false
	}
	lost := e.conn.ConsumeInput() != nil
	if !lost && !e.conn.IsBusy() {
		lost, _ = p.end(context.Background()) // the transaction has failed already
	}
	if lost {
		e.disconnect()
		e.xactDepth = 0
	}
	return lost
}
