package postmaster

import (
	"context"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/misc"
)

// newExecContext is the context of everything the server executes. A context
// without the visibility map leaves the pages it changes marked all-visible:
// index-only scans then return deleted rows, and VACUUM skips the page. So none
// is made without these.
func (s *Server) newExecContext() *executor.Context {
	ectx := executor.NewContext()
	ectx.Pool = s.cfg.Pool.ForStatement()
	ectx.Catalog = s.cfg.Catalog
	ectx.TxnMgr = s.cfg.TxnMgr
	ectx.MultiXact = s.cfg.MultiXact
	ectx.FSM = s.cfg.FSM
	ectx.VM = s.cfg.VM
	ectx.WAL = s.cfg.WAL
	return ectx
}

// wireSyncRep has the commits of ectx's statement follow the session's
// synchronous_commit and wait for the synchronous standbys.
func (s *Server) wireSyncRep(ectx *executor.Context, sess *misc.SessionRegistry, w *libpq.FrameWriter) {
	ectx.SyncRep = s.cfg.SyncRep
	ectx.SyncCommitLevel = func() (xlog.SyncRepMode, bool) {
		return sessionSyncCommitMode(sess), sessionAsyncCommit(sess)
	}
	if w != nil {
		ectx.Client = w
	}
}

// ddlSyncRep is ddlCallState.syncRep for a statement of the client.
func (s *Server) ddlSyncRep(ctx context.Context, sess *misc.SessionRegistry, connTx *connTxState, w *libpq.FrameWriter) func() {
	return func() {
		ectx := s.newExecContext()
		ectx.Ctx, ectx.Activity, ectx.ProcNum = ctx, s.cfg.Activity, connTx.ProcNum
		wireNotices(ectx, w)
		s.wireSyncRep(ectx, sess, w)
		s.waitDatabaseDDL(ectx)
	}
}

// commitDatabaseDDL commits a transaction of the server's own for a database
// command; the command waits for the standbys before it reports success
// (waitDatabaseDDL).
func (s *Server) commitDatabaseDDL(tx transam.Transaction) error {
	var wait *transam.CommitWait
	if s.cfg.SyncRep != nil && s.cfg.SyncRep.NeedsWait() {
		// The level of the session is not known here.
		wait = &transam.CommitWait{ApplyFeedback: true}
	}
	if err := s.cfg.TxnMgr.FinishWith(tx, transam.XactCommit, true, wait); err != nil {
		return err
	}
	if wait != nil {
		for end := s.databaseDDLEnd.Load(); end < wait.EndLSN && !s.databaseDDLEnd.CompareAndSwap(end, wait.EndLSN); {
			end = s.databaseDDLEnd.Load()
		}
	}
	return nil
}

// waitDatabaseDDL waits for the last of these commits, and for the flush of
// all that was written after it, such as the removal of files.
func (s *Server) waitDatabaseDDL(ectx *executor.Context) {
	if s.cfg.WAL != nil {
		ectx.SyncRepWaitForLSN(s.cfg.WAL.FlushedLSN(), false)
	}
	ectx.SyncRepWaitForLSN(s.databaseDDLEnd.Load(), true)
}

// wireSequences gives the statement the connection's currval and lastval, its plans of
// functions, and its
// cursors, and in a block the time of its BEGIN. The function it returns keeps the new ones for the next statement.
func wireSequences(ectx *executor.Context, connTx *connTxState) (save func()) {
	if connTx.SeqCurrVals == nil {
		connTx.SeqCurrVals = map[string]int64{}
	}
	if connTx.InExplicit() {
		ectx.Now = connTx.started
	}
	ectx.SessionPlans = &connTx.plans
	ectx.CurrSeqVals = connTx.SeqCurrVals
	ectx.LastSeqVal = connTx.SeqLastVal
	ectx.LastSeqSet = connTx.SeqLastSet
	ectx.LastSeqName = connTx.SeqLastName
	ectx.Cursor, ectx.CursorRows = connTx.cursorPosition, connTx.cursorRows
	ectx.CursorUses = connTx.cursorUses
	ectx.Portals = sessionPortals{connTx}
	return func() {
		connTx.SeqCurrVals = ectx.CurrSeqVals
		connTx.SeqLastVal = ectx.LastSeqVal
		connTx.SeqLastSet = ectx.LastSeqSet
		connTx.SeqLastName = ectx.LastSeqName
	}
}
