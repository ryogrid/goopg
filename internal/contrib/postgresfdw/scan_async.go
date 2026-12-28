package postgresfdw

import (
	"context"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
)

// Port of the asynchronous scans of postgres_fdw.c. The remote server works on
// the FETCH while the local one does something else. There is at most one FETCH
// in process on a connection, in RemoteConn.PendingAreq; whoever sends another
// command on the connection has to read its result first.
//
// Upstream waits for the answers to DECLARE CURSOR and CLOSE, for one scan after
// the other: with many partitions on servers that are some milliseconds away that
// takes longer than the scans. Here the first FETCH is sent behind the DECLARE, and
// the answers to all CLOSEs are read together when all scans of the Append are closed; for new
// connections see pendingConnect, for START TRANSACTION pendingStart. The servers get the same statements in the same
// order.

// pendingFetch is a request as RemoteConn.PendingAreq.
type pendingFetch struct {
	scan *scanState
	areq *executor.AsyncRequest // set by the first request
	// err is why the FETCH failed. Whoever has read its result may have dropped
	// the error, for example when closing a node that was read to its end.
	err error
	// declaring: the answer to DECLARE CURSOR comes before that to the FETCH.
	declaring bool
}

// pendingClose is a CLOSE as RemoteConn.PendingAreq.
type pendingClose struct {
	conn *RemoteConn
	sql  string
}

// Process implements PendingRequest.
func (p *pendingClose) Process(ctx *executor.Context) error { return p.end(stmtContext(ctx)) }

func (p *pendingClose) end(ctx context.Context) error {
	res, err := p.conn.lastResult(ctx)
	if err != nil {
		return err
	}
	p.conn.PendingAreq = nil
	if res == nil || res.Status != client.CommandOK {
		return p.conn.ReportError(res, p.sql)
	}
	return nil
}

// closeBegin sends the CLOSE of the scan's cursor.
func (s *scanState) closeBegin(sql string) error {
	if s.conn.SendQuery(sql) != nil {
		return s.conn.ReportError(nil, sql)
	}
	s.conn.removeCursor(&s.cursor)
	s.conn.PendingAreq = &pendingClose{conn: s.conn, sql: sql}
	return nil
}

// finishPending reads the answer to a CLOSE, or to an estimate that the planner did
// not need in the end, before COMMIT or RELEASE. An error fails those, since the remote
// transaction has failed.
func (c *RemoteConn) finishPending(ctx context.Context) error {
	switch p := c.PendingAreq.(type) {
	case *pendingClose:
		return p.end(ctx)
	case *pendingEstimate:
		return p.end(ctx)
	}
	return nil
}

// dropAnswered does the same before an abort, but only if the answer is here; it
// does not matter what it is.
func (c *RemoteConn) dropAnswered() {
	switch c.PendingAreq.(type) {
	case *pendingClose, *pendingEstimate:
		if c.ConsumeInput() == nil && !c.IsBusy() {
			_, _ = c.GetResultLast(context.Background())
			c.PendingAreq = nil
		}
	}
}

// forgetDeclare is for an abort: a cursor whose DECLARE was sent is lost with the
// subtransaction, no matter whether the answer has been read.
func (c *RemoteConn) forgetDeclare() {
	if p, ok := c.PendingAreq.(*pendingFetch); ok && p.declaring {
		p.scan.declared, p.declaring = true, false
	}
}

// SetAsync implements executor.ForeignAsyncScanState.
func (s *scanState) SetAsync() { s.pending = &pendingFetch{scan: s} }

// Begun implements executor.ForeignAsyncScanState.
func (s *scanState) Begun() error {
	switch p := s.conn.PendingAreq.(type) {
	case *pendingConnect, *pendingStart, failedConnect:
		return p.Process(s.ctx)
	}
	return nil
}

// Ended implements executor.ForeignAsyncScanState: a CLOSE that fails is an error of
// this statement, not of the next one that uses the connection or of a COMMIT.
func (s *scanState) Ended() error {
	if stmtContext(s.ctx).Err() != nil {
		return nil
	}
	if p, ok := s.conn.PendingAreq.(*pendingClose); ok {
		return p.Process(s.ctx)
	}
	return nil
}

// fetching reports that the FETCH in process on the connection is of this scan.
func (s *scanState) fetching() bool {
	return s.pending != nil && s.conn.PendingAreq == PendingRequest(s.pending)
}

// ForeignAsyncRequest is postgresForeignAsyncRequest.
func (s *scanState) ForeignAsyncRequest(areq *executor.AsyncRequest) error {
	s.pending.areq = areq
	if s.stale {
		if err := s.readParams(); err != nil {
			return s.fail(err)
		}
	}
	return s.produce(true)
}

// ForeignAsyncConfigureWait is postgresForeignAsyncConfigureWait.
func (s *scanState) ForeignAsyncConfigureWait(areq *executor.AsyncRequest, set *executor.AsyncWaitSet) error {
	if err := s.conn.finishPending(stmtContext(s.ctx)); err != nil {
		return s.fail(err)
	}
	if s.hasRow() {
		// Somebody else needed the connection and has read the result.
		if err := s.complete(); err != nil || areq.Complete() {
			return err
		}
	}
	if s.conn.PendingAreq == nil {
		if err := s.fetchBegin(); err != nil {
			return err
		}
	} else if !s.fetching() {
		p, ok := s.conn.PendingAreq.(*pendingFetch)
		if ok && p.areq.SameRequestor(areq) {
			return nil // the Append waits for that one
		}
		// The request of another Append. Its rows may not be needed any more, so
		// it is processed only if there would be nothing to wait for otherwise.
		if areq.RequestorBusy() || !set.Empty() {
			return nil
		}
		if err := s.conn.ProcessPending(s.ctx); err != nil {
			return s.fail(err)
		}
		if err := s.fetchBegin(); err != nil {
			return err
		}
	}
	set.Add(s.conn.Ready(), areq)
	return nil
}

// ForeignAsyncNotify is postgresForeignAsyncNotify.
func (s *scanState) ForeignAsyncNotify(*executor.AsyncRequest) error {
	if !s.hasRow() && s.fetching() {
		if s.conn.ConsumeInput() != nil {
			return s.fail(s.conn.ReportError(nil, s.priv.sql))
		}
		// The answer to the DECLARE says nothing about when the rows come.
		started := !s.pending.declaring
		if !started && !s.conn.IsBusy() {
			if err := s.endDeclare(s.ctx); err != nil {
				return err
			}
			started = !s.conn.IsBusy()
		}
		if started {
			if err := s.fetchEnd(s.ctx); err != nil {
				return err
			}
		}
	}
	return s.produce(true)
}

// produce is produce_tuple_asynchronously. A filter above the scan can have rows
// left when the scan has none, so it is always asked.
func (s *scanState) produce(fetch bool) error {
	areq := s.pending.areq
	if done, err := areq.Produce(); done || err != nil {
		return s.fail(err)
	}
	if s.eofRemote {
		areq.Done()
		return nil
	}
	areq.SetPending()
	// Looked at only now, since a subquery in the projection can have used the
	// connection.
	if err := s.conn.finishPending(stmtContext(s.ctx)); err != nil {
		return s.fail(err)
	}
	if fetch && s.conn.PendingAreq == nil {
		return s.fetchBegin()
	}
	return nil
}

// complete is complete_pending_request.
func (s *scanState) complete() error {
	s.pending.areq.ClearPending()
	if err := s.produce(false); err != nil {
		return err
	}
	s.pending.areq.Respond()
	return nil
}

// fetchBegin is fetch_more_data_begin.
func (s *scanState) fetchBegin() error {
	send := s.conn.SendQuery
	if s.pending.declaring = !s.declared; s.pending.declaring {
		if err := s.declareBegin(); err != nil {
			return s.fail(err)
		}
		send = s.conn.SendQueryAhead
	}
	if send(s.fetchSQL()) != nil {
		return s.fail(s.conn.ReportError(nil, s.priv.sql))
	}
	s.conn.PendingAreq = s.pending
	return nil
}

// fetchEnd is fetch_more_data for a FETCH that was sent by fetchBegin. ctx is
// that of the statement that waits. After an error the request stays, for the
// abort to clear.
func (s *scanState) fetchEnd(ctx *executor.Context) error {
	if s.pending.err != nil {
		return s.pending.err
	}
	if s.pending.declaring {
		if err := s.endDeclare(ctx); err != nil {
			return err
		}
	}
	s.batch = nil
	res, err := s.conn.LastResult(ctx)
	if err == nil {
		err = s.storeBatch(res)
	}
	if err != nil {
		s.pending.err = err
		return s.fail(err)
	}
	s.conn.PendingAreq = nil
	return nil
}

// endDeclare reads the answer to the DECLARE that fetchBegin sent before the FETCH.
func (s *scanState) endDeclare(ctx *executor.Context) error {
	if err := s.declareEnd(ctx); err != nil {
		s.pending.err = err
		// The FETCH fails too, which nobody has to know.
		if s.conn.NextCommand() {
			_, _ = s.conn.LastResult(ctx)
		}
		return s.fail(err)
	}
	s.pending.declaring = false
	s.conn.NextCommand()
	return nil
}

// Process is process_pending_request. Rows are left for the Append to find when
// it comes to this request.
func (p *pendingFetch) Process(ctx *executor.Context) error {
	if err := p.scan.fetchEnd(ctx); err != nil {
		return err
	}
	if !p.scan.hasRow() {
		p.areq.ClearPending()
		p.areq.Done()
		p.areq.Respond()
	}
	return nil
}

func (s *scanState) fail(err error) error {
	if err != nil {
		s.failed = true
	}
	return err
}

var _ executor.ForeignAsyncScanState = (*scanState)(nil)
