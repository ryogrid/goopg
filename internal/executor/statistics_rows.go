package executor

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// deleteCatalogRows is CatalogTupleDelete for the rows whose columns match.
func deleteCatalogRows(ctx *Context, rel storage.RelFileNode, match func(cols []byte) bool) error {
	if !ctx.Pool.Exists(rel) {
		return nil
	}
	store := frozenStore{pool: ctx.Pool, mgr: ctx.TxnMgr}
	return store.forEach(rel, true, func(slot *storage.Slot, line uint16, cols []byte) (bool, error) {
		if !match(cols) {
			return false, nil
		}
		ht, err := storage.PageGetHeapTupleNoCopy(slot.Page(), line)
		if err != nil || catalogTupleDeleted(ctx, ht.Header) {
			return false, err
		}
		if err := ctx.MaterializeWriterXID(); err != nil {
			return false, err
		}
		xid := effectiveWriterXID(ctx)
		if err := storage.PageSetHeapTupleXmax(slot.Page(), line, xid); err != nil {
			return false, err
		}
		countCatalogChange(ctx, rel, recordRelDelete)
		return false, markHeapDeleteDirtyAndClearVM(ctx, slot, rel, slot.Tag().Block, line, xid, nil)
	})
}

// countCatalogChange counts a row of a catalog of the current database, for
// autovacuum.
func countCatalogChange(ctx *Context, rel storage.RelFileNode, count func(*Context, uint32, int64)) {
	if rel.RelOid < firstNormalObjectOID && rel.DBOid == tableCatalogHeapDBOid(ctx) {
		count(ctx, rel.RelOid, 1)
	}
}

// removeStatisticsRows deletes pg_statistic rows of a relation.
func removeStatisticsRows(ctx *Context, relid uint32, match func(attnum int16, inherited bool) bool) error {
	if !catalogHeapSyncAvailable(ctx) || ctx.TxnMgr == nil {
		return nil
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.StatisticRelationId, Fork: storage.MainFork}
	return deleteCatalogRows(ctx, rel, func(cols []byte) bool {
		return len(cols) >= 7 && binary.LittleEndian.Uint32(cols) == relid &&
			match(int16(binary.LittleEndian.Uint16(cols[4:])), cols[6] != 0)
	})
}

// storeRelSize gives the relation relOid its row in the table of sizes. The one
// that is there is overwritten, as pg_class is by vac_update_relstats: that needs
// no transaction and leaves no dead row.
func storeRelSize(ctx *Context, relOid uint32, row Row) error {
	rel := relSizeHeap(tableCatalogHeapDBOid(ctx))
	cols := GoopgRelStatsColumns()
	if ctx.TxnMgr != nil && ctx.Pool.Exists(rel) {
		body, err := EncodeRowPG(cols, row)
		if err != nil {
			return err
		}
		isRow := func(c []byte) bool { return len(c) >= 4 && binary.LittleEndian.Uint32(c) == relOid }
		store := frozenStore{pool: ctx.Pool, mgr: ctx.TxnMgr}
		n, fits := 0, true
		err = store.forEach(rel, false, func(_ *storage.Slot, _ uint16, c []byte) (bool, error) {
			if isRow(c) {
				n++
				fits = fits && len(c) == len(body)
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		if n == 1 && fits {
			return store.forEach(rel, true, func(slot *storage.Slot, line uint16, c []byte) (bool, error) {
				if !isRow(c) || len(c) != len(body) {
					return false, nil
				}
				copy(c, body)
				tag := slot.Tag()
				return true, ctx.Pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
					payload, err := xlog.EncodeHeapInplacePG(tag.Rel, tag.Block, line, c, image)
					if err != nil {
						return 0, err
					}
					return ctx.Pool.LogChangeRecord(payload)
				})
			})
		}
		// goopg wrote one more row each time before P14-67.
		if n > 0 {
			err := inOwnTransaction(ctx, func() error { return deleteCatalogRows(ctx, rel, isRow) })
			if err != nil {
				return err
			}
		}
	}
	return inOwnTransaction(ctx, func() error {
		_, err := writeHeapRowCanonical(ctx, rel, cols, row)
		return err
	})
}

// inOwnTransaction runs f in the transaction of ctx, or in a new one if ctx has
// none.
func inOwnTransaction(ctx *Context, f func() error) (err error) {
	if ctx.Tx.Handle != 0 || ctx.Tx.XID != storage.InvalidTransactionID || ctx.TxnMgr == nil {
		return f()
	}
	if ctx.Tx, err = ctx.TxnMgr.Begin(transam.IsolationReadCommitted); err != nil {
		return err
	}
	defer func() {
		tx := ctx.Tx
		ctx.Tx, ctx.Snap = transam.Transaction{}, transam.Snapshot{}
		if err == nil {
			err = ctx.CommitTransaction(tx)
		}
		if err != nil {
			if rerr := ctx.TxnMgr.Rollback(tx); rerr != nil {
				err = fmt.Errorf("%w (%v)", err, rerr)
			}
		}
	}()
	if ctx.Snap, err = ctx.TxnMgr.SnapshotFor(ctx.Tx); err != nil {
		return err
	}
	return f()
}
