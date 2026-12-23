package executor

import (
	"encoding/binary"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// execDatabaseACLChange is GRANT and REVOKE ... ON DATABASE.
func (o *ddlOp) execDatabaseACLChange(dc *parser.DatabaseACLChange) error {
	oc := &parser.ObjectACLChange{Revoke: dc.Revoke, Privileges: dc.Privileges, ObjClass: "database", Grantees: dc.Grantees,
		WithGrantOption: dc.WithGrantOption, GrantOptionFor: dc.GrantOptionFor, Cascade: dc.Cascade, GrantedBy: dc.GrantedBy}
	for _, name := range dc.DatabaseNames {
		oc.Objects = append(oc.Objects, parser.ObjectName{Name: strings.Trim(name, `"`)})
	}
	return o.execObjectACLChange(oc)
}

func databaseACLTarget(im *catalog.InMemory, name string) (aclTarget, bool) {
	oid, ok := im.ResolveDatabaseOid(name)
	return aclTarget{obj: ACLObject{Kind: ACLDatabase, OID: oid}, kind: catalog.ACLKindDatabase, name: name,
		owner: aclOwnerOrBootstrap(im.DatabaseOwner(name)), allowed: "CTc", worldPrivs: "Tc"}, ok && oid != 0
}

// resyncDatabaseACLHeapRow rewrites the heap-backed pg_database row for dbOid
// so its datacl column carries the projected ACL as a PG-native _aclitem
// ArrayType (read back by goopg's own SELECT path via seqScanOp /
// renderHeapACLColumnInto, and by an attached PG18 standby / basebackup).
// pg_database is one of PostgreSQL's SHARED (cluster-wide) catalogs — a
// single relfilenode under global/, not duplicated per connected database —
// so unlike resyncTypeACLHeapRow there is no per-DB mirror step. Uses the
// same delete-old(xmax stamp)+insert-new MVCC row-version pattern as
// resyncTypeACLHeapRow — NOT datfrozenxid's in-place overwrite, which
// intentionally violates MVCC to mirror PG's own non-transactional
// vac_update_datfrozenxid; a GRANT is an ordinary transactional DDL
// statement and must produce a fresh row version like any other UPDATE. A
// no-op when the catalog heap relfiles are absent (in-memory test fixture).
// M0119-0004-ACLHEAP (datacl half).
func resyncDatabaseACLHeapRow(ctx *Context, im *catalog.InMemory, dbOid uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	rel := catalog.SharedCatalogRelFileNode(catalog.PgDatabaseRelationOID)
	cols := catalog.PgDatabaseColumnsPG18()
	// The heap row is keyed by the pg_database row oid; the in-memory ACL by
	// the namespace oid (they differ for template1, catalog.PgDatabaseRowOid).
	rowOid := catalog.PgDatabaseRowOid(dbOid)
	row, found, err := readLiveDatabaseRow(ctx, rel, cols, rowOid)
	if err != nil || !found {
		return err
	}
	// Fill datacl (the final pg_database column) from the projected ACL text.
	// PG keeps datacl NULL until the array is non-empty; an owner-side
	// REVOKE ALL yields the non-NULL empty array "{}" (encoded as an empty
	// _aclitem).
	aclText := im.DatabaseACLText(dbOid)
	daclIdx := len(row) - 1
	if aclText == "" {
		row[daclIdx] = NullDatum
	} else {
		blob, encErr := encodeAclItemArrayText(aclText, func(roleName string) uint32 {
			if roid, ok := im.RoleOID(roleName); ok {
				return roid
			}
			return 0
		})
		if encErr != nil {
			return encErr
		}
		row[daclIdx] = NewBytesDatum(blob)
	}
	// Stamp the stale row's xmax with this txn's writer XID, then append the
	// rebuilt row as a fresh MVCC version.
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	deleteDatabaseFromCatalogHeap(ctx, rowOid, ctx.Tx.XID)
	if _, err := writeHeapRowCanonical(ctx, rel, cols, row); err != nil {
		return err
	}
	return nil
}

// deleteDatabaseFromCatalogHeap stamps xmax on the live pg_database tuple
// whose oid column matches dbOid, mirroring deleteTypeFromCatalogHeap. It
// uses pgDatabaseTupleOID to read the
// oid column (ordinal 0, offset 0) directly from raw physical tuple data.
// M0119-0004-ACLHEAP (datacl half).
func deleteDatabaseFromCatalogHeap(ctx *Context, dbOid uint32, xmax storage.TransactionID) {
	rel := catalog.SharedCatalogRelFileNode(catalog.PgDatabaseRelationOID)
	stampCatalogRows(ctx, rel, xmax, func(data []byte) bool {
		if len(data) < 4 {
			return false
		}
		return pgDatabaseTupleOID(data) == dbOid
	})
}

// readLiveDatabaseRow scans the pg_database heap for the live tuple whose oid
// column matches dbOid and decodes it into a Row using cols, mirroring
// updatePgDatabaseTupleOnPage's page-scan/liveness test
// (operators_vacuum_datfrozenxid.go). Returns found=false if no live row
// exists (defensive; v0's bootstrap always has template0/template1/postgres).
// M0119-0004-ACLHEAP (datacl half).
func readLiveDatabaseRow(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, dbOid uint32) (Row, bool, error) {
	nblocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return nil, false, err
	}
	for blk := storage.BlockNumber(0); blk < nblocks; blk++ {
		slot, perr := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if perr != nil {
			return nil, false, perr
		}
		row, found, rerr := readDatabaseRowOnPage(ctx, slot, cols, dbOid)
		ctx.Pool.Unpin(slot)
		if rerr != nil {
			return nil, false, rerr
		}
		if found {
			return row, true, nil
		}
	}
	return nil, false, nil
}

// readDatabaseRowOnPage scans one pg_database page under a shared content
// lock for the live tuple whose oid matches dbOid and decodes it. Companion
// read-only half of updatePgDatabaseTupleOnPage's scan loop.
// M0119-0004-ACLHEAP (datacl half).
func readDatabaseRowOnPage(ctx *Context, slot *storage.Slot, cols []catalog.Column, dbOid uint32) (Row, bool, error) {
	slot.RLock()
	defer slot.RUnlock()
	page := slot.Page()
	count, err := storage.PageLinePointerCount(page)
	if err != nil {
		return nil, false, err
	}
	for s := uint16(1); s <= uint16(count); s++ {
		tup, terr := storage.PageGetHeapTuple(page, s)
		if terr != nil {
			continue
		}
		if !catalogTupleLive(ctx, tup.Header) {
			continue
		}
		if len(tup.Data) < 4 || pgDatabaseTupleOID(tup.Data) != dbOid {
			continue
		}
		natts := int(tup.Header.Infomask2 & 0x07FF)
		row := make(Row, len(cols))
		if derr := DecodeRowIntoMctxPGTuple(row, cols, tup.Data, tup.Bitmap, natts, nil); derr != nil {
			return nil, false, derr
		}
		return row, true, nil
	}
	return nil, false, nil
}

// pgDatabaseTupleOID is the oid column of a pg_database row.
func pgDatabaseTupleOID(data []byte) uint32 { return binary.LittleEndian.Uint32(data) }
