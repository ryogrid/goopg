package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// beginSubxact starts a subtransaction (StartSubTransaction).
func beginSubxact(ctx *Context, sess *BasicSession, name string, snap transam.Snapshot, xid storage.TransactionID) {
	sess.PushSavepoint(name, snap, xid)
	if ctx.BeginSubxact != nil {
		ctx.BeginSubxact()
	}
}

// runInSubxact runs fn in an internal subtransaction, which commits when fn
// succeeds and is rolled back when it fails (BeginInternalSubTransaction,
// ReleaseCurrentSubTransaction, RollbackAndReleaseCurrentSubTransaction). It
// takes a transaction id only if fn writes.
func runInSubxact(ctx *Context, fn func() error) (err error) {
	if ctx.TxnMgr == nil {
		return fn()
	}
	sess, ok := ctx.Session.(*BasicSession)
	if !ok {
		// A parallel worker or a background process.
		sess = NewAutocommitUndoSession()
		ctx.Session = sess
		defer func() { ctx.Session = nil }()
		body := fn
		fn = func() error {
			if err := body(); err != nil {
				return err
			}
			return RunStmtEndDeferredUniqueChecks(ctx, sess)
		}
	}
	depth := sess.SavepointDepth()
	beginSubxact(ctx, sess, "", transam.Snapshot{}, storage.InvalidTransactionID)
	committed := false
	defer func() { // also when fn panics
		if !committed {
			abortSubxacts(ctx, sess, depth)
		}
	}()
	if err := fn(); err != nil {
		return err
	}
	if err := CommitSubxacts(ctx, sess, depth); err != nil {
		return err
	}
	committed = true
	return nil
}

// CommitSubxacts commits the open subtransactions above stack depth depth,
// innermost first (CommitSubTransaction). On error the failing one is still
// open and must be aborted.
func CommitSubxacts(ctx *Context, sess *BasicSession, depth int) error {
	if sess.SavepointDepth() <= depth {
		return nil
	}
	for sess.SavepointDepth() > depth {
		if err := ctx.XactCallbacks.PreCommitSub(ctx, sess.NestLevel()); err != nil {
			return err
		}
		sess.releaseSubxactsFrom(sess.SavepointDepth() - 1)
		if ctx.EndSubxacts != nil {
			ctx.EndSubxacts(sess.SavepointDepth(), true)
		}
	}
	return nil
}

// abortSubxacts aborts the open subtransactions above stack depth depth and
// takes them off the stack (AbortSubTransaction, CleanupSubTransaction).
func abortSubxacts(ctx *Context, sess *BasicSession, depth int) {
	level := depth + 1 // of the outermost subtransaction going away
	sess.runCursorClosesToDepth(level)
	ctx.XactCallbacks.AbortSubs(sess.NestLevel(), level+1)
	for _, entry := range sess.abortSubxactsFrom(depth) {
		// With the subtransactions released into it (TransactionIdAbortTree).
		for _, xid := range entry.Xids() {
			ctx.TxnMgr.MarkSubxactAborted(xid)
		}
	}
	undoSubxactCatalog(ctx, sess, level)
	if ctx.EndSubxacts != nil {
		ctx.EndSubxacts(depth, false)
	}
}

// undoSubxactCatalog puts back what was changed outside the heap rows at
// savepoint depth depth or deeper.
func undoSubxactCatalog(ctx *Context, sess *BasicSession, depth int) {
	// TRUNCATE and the table rewrites (DROP COLUMN, ALTER COLUMN TYPE) made
	// inside the rolled-back savepoint get their pages back. M0149-0105.
	if ctx.Pool != nil {
		for _, entry := range sess.TakePendingTruncatesToDepth(depth) {
			restoreTruncateUndo(ctx, entry)
		}
	}
	if sess.RunSavepointUndosToDepth(depth) && ctx.OnCommitDDL != nil {
		ctx.OnCommitDDL() // plans cached under the rolled-back catalog
	}
	// Restore catalog entries for DROP TABLEs performed inside the rolled-back
	// savepoint. Their storage was only scheduled for removal under the
	// now-aborted sub-XID, so it is kept (dropRelationStorage). M0097-0023.
	im, inMemory := ctx.Catalog.(*catalog.InMemory)
	if inMemory {
		dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
		for _, drop := range sess.RollbackDDLDropsToDepth(depth) {
			if drop.Table != nil { // nil for an index-only entry, as in ProcessRollbackUndos
				im.RegisterTable(drop.Table, dbOid)
			}
			for _, idx := range drop.Indexes {
				im.RestoreIndex(idx, dbOid)
			}
		}
	}
	// M0118-0008: discard DROP INDEX removals and ATTACH PARTITION registrations
	// deferred inside the rolled-back savepoint so they are not applied at the
	// outer COMMIT.
	sess.CancelPendingIndexDropsToDepth(depth)
	sess.CancelPendingPartitionAttachesToDepth(depth)
	// Discard DROP TABLE removals deferred inside the rolled-back savepoint so
	// they are not applied at the outer COMMIT. M0118-0008 (alter-table-4).
	sess.CancelPendingTableDropsToDepth(depth)
	// Discard DROP FUNCTION removals deferred inside the rolled-back savepoint so
	// the function survives the outer COMMIT. M0118-0009 (`stats`).
	sess.CancelDeferredRoutineDropsToDepth(depth)
	// Discard deferred ALTER TABLE {NO} INHERIT changes recorded inside the
	// rolled-back savepoint, clearing the matching catalog pending-change marks.
	// M0118-0008 (alter-table-4).
	if cancelled := sess.CancelPendingInheritanceChangesToDepth(depth); cancelled > 0 && inMemory {
		for i := 0; i < cancelled; i++ {
			im.UnmarkInheritanceChangePending()
		}
	}
}
