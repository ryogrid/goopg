package postgresfdw

import (
	"github.com/goopg/goopg/internal/executor"
)

// Port of the asynchronous scans of postgres_fdw.c. The remote server works on
// the FETCH while the local one does something else. There is at most one FETCH
// in process on a connection, in RemoteConn.PendingAreq; whoever sends another
// command on the connection has to read its result first.

// pendingFetch is a request as RemoteConn.PendingAreq.
type pendingFetch struct {
	scan *scanState
	areq *executor.AsyncRequest // set by the first request
	// err is why the FETCH failed. Whoever has read its result may have dropped
	// the error, for example when closing a node that was read to its end.
	err error
}

// SetAsync implements executor.ForeignAsyncScanState.
func (s *scanState) SetAsync() { s.pending = &pendingFetch{scan: s} }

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
		if err := s.fetchEnd(s.ctx); err != nil {
			return err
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
	if !s.declared {
		if err := s.createCursor(); err != nil {
			return s.fail(err)
		}
	}
	if s.conn.SendQuery(s.fetchSQL()) != nil {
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
