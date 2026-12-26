package postmaster

import "github.com/goopg/goopg/internal/executor"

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

// wireSequences gives the statement the connection's currval and lastval, and its
// cursors, and in a block the time of its BEGIN. The function it returns keeps the new ones for the next statement.
func wireSequences(ectx *executor.Context, connTx *connTxState) (save func()) {
	if connTx.SeqCurrVals == nil {
		connTx.SeqCurrVals = map[string]int64{}
	}
	if connTx.InExplicit() {
		ectx.Now = connTx.started
	}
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
