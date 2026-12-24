package executor

import (
	"log/slog"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// dropRelationStorage is RelationDropStorage (catalog/storage.c): DROP TABLE,
// DROP INDEX and DROP MATERIALIZED VIEW schedule the relation's storage for
// removal at commit instead of removing it during the statement. So:
//   - a rolled-back DROP, or one inside a rolled-back savepoint, keeps its
//     data, whatever happens to the catalog entry;
//   - the commit record names the relation (XACT_XINFO_HAS_RELFILELOCATORS),
//     which replay and the WAL summarizer read;
//   - the files go only after the commit record is written, as
//     smgrDoPendingDeletes runs after RecordTransactionCommit.
//
// heap marks a table or materialized view, whose free-space and visibility
// maps go with it.
func dropRelationStorage(ctx *Context, rel storage.RelFileNode, heap bool) error {
	pool, fsm, vm := ctx.Pool, ctx.FSM, ctx.VM
	if storageWaitsForEnd(ctx) {
		ctx.TxnMgr.AddPendingRelDelete(ctx.TxnMgr.TopLevelXid(ctx.Tx.XID), transam.PendingRelDelete{
			Rel:      rel,
			Xid:      effectiveWriterXID(ctx),
			AtCommit: true,
			Drop: func() {
				if err := removeRelationStorage(pool, fsm, vm, rel, heap); err != nil {
					// PG warns and carries on: the transaction has committed.
					slog.Warn("could not remove relation storage at commit", "rel", rel, "err", err)
				}
			},
		})
		return nil
	}
	if err := removeRelationStorage(pool, fsm, vm, rel, heap); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	return nil
}

// storageWaitsForEnd reports whether the transaction has an end that settles
// what becomes of its files. Unit fixtures without a WAL writer or a session
// never commit, and their files go at once.
func storageWaitsForEnd(ctx *Context) bool {
	if ctx.TxnMgr == nil {
		return false
	}
	if ctx.WAL == nil {
		sess, ok := ctx.Session.(*BasicSession)
		if !ok || !sess.TracksDDLUndo() {
			return false
		}
	}
	return ctx.MaterializeWriterXID() == nil
}

// createdRelationStorage is RelationCreateStorage's pending delete
// (catalog/storage.c): a relation CREATE TABLE / CREATE INDEX / CREATE
// MATERIALIZED VIEW made is scheduled for removal if the transaction aborts.
// The abort record lists it (XACT_XINFO_HAS_RELFILELOCATORS), the storage goes
// after that record, and replay of the abort removes the files too, so a
// crash after the abort leaves no orphan. It reports whether the removal was
// scheduled; when it was not (storageWaitsForEnd), the
// caller's ROLLBACK undo removes the file itself.
func createdRelationStorage(ctx *Context, rel storage.RelFileNode, heap bool) bool {
	return createdStorage(ctx, rel, heap, false)
}

// createdRewriteStorage is createdRelationStorage for a new file of a relation
// that exists already. A ROLLBACK TO gives the relation its old file back, so
// the new one goes even if the transaction commits.
func createdRewriteStorage(ctx *Context, rel storage.RelFileNode, heap bool) bool {
	return createdStorage(ctx, rel, heap, true)
}

func createdStorage(ctx *Context, rel storage.RelFileNode, heap, rewrite bool) bool {
	if !storageWaitsForEnd(ctx) {
		return false
	}
	pool, fsm, vm := ctx.Pool, ctx.FSM, ctx.VM
	// RelationCreateStorage: log_smgrcreate, then the delete-at-abort entry.
	// M0149-0031a.
	if pool != nil {
		if err := pool.LogRelationCreate(rel, effectiveWriterXID(ctx)); err != nil {
			slog.Warn("could not log relation create", "rel", rel, "err", err)
		}
	}
	ctx.TxnMgr.AddPendingRelDelete(ctx.TxnMgr.TopLevelXid(ctx.Tx.XID), transam.PendingRelDelete{
		Rel:     rel,
		Xid:     effectiveWriterXID(ctx),
		Rewrite: rewrite,
		Drop: func() {
			if err := removeRelationStorage(pool, fsm, vm, rel, heap); err != nil {
				slog.Warn("could not remove relation storage at abort", "rel", rel, "err", err)
			}
		},
	})
	return true
}

// removeRelationStorage drops rel's buffers and file, and for a heap its
// free-space and visibility maps (smgrdounlinkall).
func removeRelationStorage(pool *storage.Pool, fsm *storage.FSM, vm *storage.VisibilityMap, rel storage.RelFileNode, heap bool) error {
	if pool != nil {
		pool.DropRelBuffers(rel)
		if err := pool.Manager().DropRelation(rel); err != nil {
			return err
		}
	}
	if heap {
		toastIDs.Delete(rel)
		if fsm != nil {
			fsm.DropRelation(rel)
		}
		if vm != nil {
			// The commit record's dropped-relation list removes the fork at
			// replay; PG writes nothing else (M0149-0002).
			vm.DropRelationNoWAL(rel)
		}
	}
	return nil
}
