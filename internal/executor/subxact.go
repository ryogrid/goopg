package executor

import (
	"github.com/goopg/goopg/internal/catalog"
)

// CommitSubxacts commits the open subtransactions above stack depth depth,
// innermost first (CommitSubTransaction). On error the failing one is still
// open and must be aborted.
func CommitSubxacts(ctx *Context, sess *BasicSession, depth int) error {
	if sess.SavepointDepth() <= depth {
		return nil
	}
	for sess.SavepointDepth() > depth {
		if err := ctx.XactCallbacks.PreCommitSub(sess.NestLevel()); err != nil {
			return err
		}
		sess.releaseSubxactsFrom(sess.SavepointDepth() - 1)
	}
	ctx.Tx.XID = sess.EffectiveWriterXID()
	return nil
}

// abortSubxacts aborts the open subtransactions above stack depth depth and
// takes them off the stack (AbortSubTransaction, CleanupSubTransaction).
func abortSubxacts(ctx *Context, sess *BasicSession, depth int) {
	level := depth + 1 // of the outermost subtransaction going away
	sess.runCursorClosesToDepth(level)
	ctx.XactCallbacks.AbortSubs(sess.NestLevel(), level+1)
	for _, entry := range sess.subxactStack.AbortFrom(depth) {
		// With the subtransactions released into it (TransactionIdAbortTree).
		for _, xid := range entry.Xids() {
			ctx.TxnMgr.MarkSubxactAborted(xid)
		}
	}
	sess.resetCurrentSubXid()
	undoSubxactCatalog(ctx, sess, level)
	ctx.Tx.XID = sess.EffectiveWriterXID()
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
