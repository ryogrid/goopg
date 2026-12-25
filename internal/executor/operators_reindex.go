package executor

// operators_reindex.go — REINDEX statement executor (M0097-0023).
//
// REINDEX INDEX name validates the index exists; REINDEX TABLE validates
// the table. Raises 42P01 for nonexistent targets matching PostgreSQL.
//
// Plain (non-CONCURRENTLY) REINDEX INDEX / REINDEX TABLE / REINDEX SCHEMA
// physically rebuild their btree index(es) from a fresh heap scan, reusing
// CREATE INDEX's bulk-build path (M0122-0007, design
// 0122-0007-reindex-physical-rebuild). Every CONCURRENTLY form also
// physically rebuilds, via a catalog-invisible shadow-file build-then-swap
// (rebuildIndexConcurrently/rebuildTableIndexesConcurrently) instead of
// holding the table locked for the whole rebuild — only non-btree access
// methods stay a catalog-only no-op (see that design doc's Deferral
// section for the remaining single-scan-without-revalidation gap).

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity"
)

type reindexOp struct {
	stmt *parser.ReindexStmt
	ctx  *Context
	done bool
}

func newReindexOp(s *parser.ReindexStmt) *reindexOp { return &reindexOp{stmt: s} }

func (o *reindexOp) Schema() optimizer.Schema { return nil }

func (o *reindexOp) Open(ctx *Context) error {
	o.ctx = ctx
	// ExecReindex: REINDEX CONCURRENTLY and the multi-table forms (DATABASE,
	// SCHEMA, SYSTEM) run their own transactions, so PreventInTransactionBlock.
	// M0095-0004i5a.
	stmtType := ""
	switch strings.ToUpper(o.stmt.ObjectType) {
	case "DATABASE", "SCHEMA", "SYSTEM":
		stmtType = "REINDEX " + strings.ToUpper(o.stmt.ObjectType)
	}
	if o.stmt.Concurrently {
		stmtType = "REINDEX CONCURRENTLY"
	}
	if stmtType != "" {
		if err := preventInTransactionBlock(ctx, stmtType); err != nil {
			return err
		}
	}
	// Allowed in a read-only transaction, refused during recovery
	// (ClassifyUtilityCommandAsReadOnly). M0149-0009a.
	return checkUtilityReadOnly(ctx, o.stmt, UtilityCommandTag(o.stmt))
}

func (o *reindexOp) Close() error { return nil }

func (o *reindexOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	o.done = true

	if o.ctx == nil || o.ctx.Catalog == nil {
		return nil, EOF
	}
	// ExecReindex resolves the TABLESPACE option before any object: an
	// unknown name is 42704, and the database's own default tablespace means
	// no move (tablespaceOid = InvalidOid). M0095-0004n4.
	moveTo, err := o.reindexTablespace()
	if err != nil {
		return nil, err
	}
	// REINDEX DATABASE (its name is optional since PG 15) rebuilds the
	// indexes of every user table of the current database. M0095-0004n2b.
	if err := o.checkDatabasePermission(); err != nil {
		return nil, err
	}
	if strings.EqualFold(o.stmt.ObjectType, "DATABASE") {
		return nil, o.reindexDatabase()
	}
	if o.stmt.Name == "" {
		return nil, EOF
	}

	name := parser.ObjectName{Name: o.stmt.Name}
	// Try schema-qualified form.
	if dotIdx := indexOfDot(o.stmt.Name); dotIdx >= 0 {
		name.Schema = o.stmt.Name[:dotIdx]
		name.Name = o.stmt.Name[dotIdx+1:]
	}

	// REINDEX {TABLE,INDEX} CONCURRENTLY pg_toast.<name> targets a synthetic
	// TOAST relation/index (exposed by the TOAST-exposure epic slices 1–4). It
	// has no physical heap/btree to rebuild, but the spec exercises the
	// CONCURRENTLY wait: REINDEX waits for every transaction holding the PARENT
	// table locked to finish before swapping the rebuilt index, then — if the
	// parent was dropped while it waited — errors that the TOAST relation no
	// longer exists (PG resolves the toast relation through its parent). Route
	// both object types here so the synthetic TOAST name resolves before the
	// real-relation lookups below (which would only see numeric pg_toast names).
	// M0118-0008 (reindex-concurrently-toast, design 0118-0088).
	if im, isMem := o.ctx.Catalog.(*catalog.InMemory); isMem && name.Schema == "pg_toast" {
		toastOID, _, ok := im.LookupToastRel(name.Schema, name.Name)
		if !ok {
			return nil, &ExecError{
				Code:    "42P01",
				Message: fmt.Sprintf("relation %q does not exist", o.stmt.Name),
			}
		}
		if parent, pok := im.ToastParentTable(toastOID); pok && !maintenancePermitted(o.ctx, parent) {
			return nil, permissionDeniedFor(strings.ToLower(o.stmt.ObjectType), name.Name)
		}
		// A TOAST relation is a system relation and cannot be moved to
		// another tablespace (reindex_index, ReindexRelationConcurrently;
		// even with allow_system_table_mods). The plain forms name the TOAST
		// index, the CONCURRENTLY forms its TOAST table. M0095-0004n4.
		if moveTo != 0 {
			if parent, pok := im.ToastParentTable(toastOID); pok {
				relOID := parent.ToastIndexOID()
				if o.stmt.Concurrently {
					relOID = parent.ToastOID()
				}
				relName, _ := im.ToastRelName(relOID, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
				if dot := indexOfDot(relName); dot >= 0 {
					relName = relName[dot+1:]
				}
				return nil, &ExecError{Code: "0A000",
					Message: fmt.Sprintf("cannot move system relation \"%s\"", relName)}
			}
		}
		if o.stmt.Concurrently {
			// Wait for lockers of the TOAST relation (parentOID + offset), not
			// the parent table: REINDEX CONCURRENTLY on a toast relation/index
			// waits for transactions that toasted a value or dropped the table
			// (which lock the toast rel), not for a bare LOCK TABLE on the parent
			// (which doesn't). Both REINDEX TABLE and REINDEX INDEX on a toast
			// object resolve to the same toast relation's lockers.
			if parent, pok := im.ToastParentTable(toastOID); pok {
				if toastRel, has := im.ToastRelFileNode(im.RelFileNode(parent)); has {
					if err := o.ctx.waitForRelationLockers(toastRel); err != nil {
						return nil, err
					}
				}
			}
			// The wait above returned once the locking transaction ended; if it
			// dropped the parent table the synthetic TOAST relation is gone too.
			if _, _, stillOK := im.LookupToastRel(name.Schema, name.Name); !stillOK {
				return nil, &ExecError{
					Code:    "42P01",
					Message: fmt.Sprintf("relation %q does not exist", o.stmt.Name),
				}
			}
		}
		// REINDEX TABLE of a TOAST relation rebuilds its index, as does
		// REINDEX INDEX of that index: the index gets a new relfilenode
		// (reindex_index → RelationSetNewRelfilenumber), and under
		// CONCURRENTLY is replaced by a new index with a new OID too.
		// M0095-0004n2c, M0095-0004n2d3.
		if parent, pok := im.ToastParentTable(toastOID); pok {
			if o.stmt.Concurrently {
				o.replaceToastIndex(parent)
			} else {
				o.rotateToastIndexRelfilenode(parent)
			}
		}
		return nil, EOF
	}

	// M0146-0196: name resolution runs through ctxPlanCatalog — the
	// per-connection search-path catalog keyed to the session's real
	// database oid — not the raw base catalog, which resolves only under
	// DefaultDBOid. Without this, every REINDEX form failed 42P01 (INDEX/
	// TABLE) or silently no-op'd (SCHEMA) in a CREATE DATABASE'd database
	// while SELECT could read the same relation — the same class of bug
	// M0125-0028 fixed for ANALYZE/VACUUM's named targets.
	switch o.stmt.ObjectType {
	case "INDEX":
		cat := ctxPlanCatalog(o.ctx)
		idx, ok := cat.LookupIndex(name)
		if !ok {
			return nil, &ExecError{
				Code:    "42P01",
				Message: fmt.Sprintf("relation %q does not exist", o.stmt.Name),
			}
		}
		if idx.Table != nil && !maintenancePermitted(o.ctx, idx.Table) {
			return nil, permissionDeniedFor("index", idx.Name)
		}
		// REINDEX INDEX CONCURRENTLY physically rebuilds via a shadow-file
		// build-then-swap (rebuildIndexConcurrently) so concurrent readers
		// see the live index throughout the build; the plain form rebuilds
		// in place instead, under a real ACCESS EXCLUSIVE lock on the index
		// for the whole duration (see rebuildIndex). M0122-0007.
		if o.stmt.Concurrently {
			if err := o.rebuildIndexConcurrently(idx, o.stmt.Pos()); err != nil {
				return nil, err
			}
		} else if err := o.rebuildIndex(idx, o.stmt.Pos()); err != nil {
			return nil, err
		}
	case "TABLE":
		cat := ctxPlanCatalog(o.ctx)
		tbl, ok := cat.LookupTable(name)
		if !ok {
			return nil, &ExecError{
				Code:    "42P01",
				Message: fmt.Sprintf("relation %q does not exist", o.stmt.Name),
			}
		}
		if err := checkMaintainsTable(o.ctx, tbl); err != nil {
			return nil, err
		}
		// REINDEX TABLE CONCURRENTLY waits for every transaction that holds a
		// lock on the table to finish before it can swap in the rebuilt
		// index(es), without itself blocking concurrent reads or writes for
		// the bulk of the operation (it holds only ShareUpdateExclusive) —
		// reproduced via the WaitForLockers analog on the dedicated table
		// lock manager, unchanged from before this slice (M0118-0008,
		// reindex-concurrently isolation spec). rebuildTableIndexesConcurrently
		// now wraps that same single wait call with a real shadow-file
		// build-then-swap for every btree index on the table. M0122-0007.
		if o.stmt.Concurrently {
			if err := o.rebuildTableIndexesConcurrently(tbl, o.stmt.Pos()); err != nil {
				return nil, err
			}
		} else if err := o.rebuildTableIndexes(tbl, o.stmt.Pos()); err != nil {
			return nil, err
		}
		o.noticeIfNothingReindexed(tbl, name.Name)
	case "SCHEMA":
		// REINDEX SCHEMA rebuilds every btree index on every table in the
		// schema, one relation at a time: a plain reindex holds a ShareLock
		// on each table for the duration of that table's own rebuild (via
		// rebuildTableIndexes/rebuildIndex, same as REINDEX TABLE), which
		// conflicts with a concurrent SHARE UPDATE EXCLUSIVE holder and so
		// waits there; REINDEX SCHEMA CONCURRENTLY takes no conflicting lock
		// and instead waits for existing lockers to drain (the CONCURRENTLY
		// contract), with its physical rebuild staying a no-op, same as
		// REINDEX TABLE/INDEX CONCURRENTLY. Relations are processed in OID
		// (creation) order so the stall lands on the earliest-created locked
		// table first — which lets a concurrent DROP of a later,
		// not-yet-reached table proceed while the reindex waits. Such a
		// table is re-looked-up by OID immediately before use (rather than
		// resolved once up front) and silently skipped if it no longer
		// exists, matching upstream's tolerate-concurrent-drop behaviour
		// (reindex-schema.spec: drop3 succeeds mid-wait, reindex2/
		// reindex_conc2 still completes). M0118-0008 (reindex-schema);
		// M0122-0007 (physical rebuild).
		schemaName := name.Name
		if name.Schema != "" {
			schemaName = name.Schema
		}
		if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
			nsDB := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
			if im.SchemaOID(schemaName, nsDB) != 0 && !mayReindexAll(im, o.ctx, im.SchemaOwnerOID(schemaName, nsDB)) {
				return nil, notOwner("schema", schemaName)
			}
		}
		for _, tn := range o.schemaTableNamesByOID(schemaName) {
			tbl, ok := o.ctx.Catalog.LookupTable(tn, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
			if !ok {
				continue
			}
			if o.stmt.Concurrently {
				if err := o.rebuildTableIndexesConcurrently(tbl, o.stmt.Pos()); err != nil {
					return nil, err
				}
			} else if err := o.rebuildTableIndexes(tbl, o.stmt.Pos()); err != nil {
				return nil, err
			}
		}
	case "SYSTEM":
		// ReindexMultipleTables REINDEX_OBJECT_SYSTEM: every system catalog of
		// the current database. M0095-0004n2e2. CONCURRENTLY is refused first,
		// as ReindexMultipleTables does (indexcmds.c). M0095-0004n3.
		if o.stmt.Concurrently {
			return nil, &ExecError{Code: "0A000", Message: "cannot reindex system catalogs concurrently"}
		}
		if err := o.reindexSystemCatalogs(); err != nil {
			return nil, err
		}
	}
	return nil, EOF
}

const rolePgMaintain = 6337

// mayReindexAll is ReindexMultipleTables' check for a schema or a database
// owned by owner.
func mayReindexAll(im *catalog.InMemory, ctx *Context, owner uint32) bool {
	role := currentRoleOID(im, ctx)
	return im.HasPrivsOfRole(role, aclOwnerOrBootstrap(owner)) || im.HasPrivsOfRole(role, rolePgMaintain)
}

func (o *reindexOp) checkDatabasePermission() error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || !strings.EqualFold(o.stmt.ObjectType, "DATABASE") && !strings.EqualFold(o.stmt.ObjectType, "SYSTEM") {
		return nil
	}
	if o.stmt.Name != "" && o.stmt.Name != o.ctx.CurrentDatabase {
		return nil // reported by the statement
	}
	if !mayReindexAll(im, o.ctx, im.DatabaseOwner(o.ctx.CurrentDatabase)) {
		return notOwner("database", o.ctx.CurrentDatabase)
	}
	return nil
}

// rebuildIndex physically rebuilds idx's on-disk btree pages from a fresh
// scan of its table's heap, keeping the index's OID and catalog metadata
// unchanged — reusing the exact bulk-build path CREATE INDEX uses
// (ddlOp.bulkBuildBTreeFull, which truncates the
// relation before repacking it). M0122-0007 (REINDEX physical rebuild).
//
// Non-btree access methods (gist/spgist/gin/brin) are catalog-only in
// goopg — CREATE INDEX never builds physical storage for them either (see
// execCreateIndex's catalog-only branch) — so there is nothing to rebuild;
// this is a no-op for those, matching the pre-existing behaviour.
//
// Held for the duration: an ACCESS EXCLUSIVE lock on the index (blocking any
// concurrent index scan/DROP INDEX against it) plus a SHARE lock on the
// parent table (blocking concurrent writes but not reads), mirroring real
// PostgreSQL's plain-REINDEX locking (reindex.sgml). Without this, a
// concurrent writer could mutate the heap — or another session's index scan
// could be mid-read of the very pages TruncateRelation is about to discard —
// while the rebuild is in flight.
func (o *reindexOp) rebuildIndex(idx *catalog.Index, pos int) error {
	if err := checkForeignDroppedColumn(idx.Table); err != nil {
		return err
	}
	if idx == nil || idx.Method != "btree" || idx.Table == nil {
		return nil
	}
	tbl := idx.Table
	cols := make([]*catalog.Column, len(idx.Columns))
	for i, name := range idx.Columns {
		if name == "" {
			// Expression column (e.g. lower(col)): cols[i] stays nil and the
			// key bytes come from resolveIndexKeyExprs(tbl, idx) below, which
			// the bulk build evaluates per row (M0119-0006) — the same
			// expression the runtime maintain path encodes on INSERT.
			continue
		}
		col, ok := o.ctx.Catalog.LookupColumn(tbl, name)
		if !ok {
			return &ExecError{Code: "42703", Pos: pos, Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name)}
		}
		cols[i] = col
	}
	var predExpr optimizer.Expr
	if idx.HasPredicate {
		predExpr, _ = optimizer.ResolveIndexPredicateOf(storedPlanCatalog(o.ctx), idx, tbl)
	}
	idxRel := o.ctx.Catalog.IndexRelFileNode(idx)
	tblRel := o.ctx.Catalog.RelFileNode(tbl)
	// Held to the end of the transaction: until the swap is committed another
	// session's row would go only into the new file, and a rollback loses it.
	if err := o.ctx.acquireRelLockHeld(tblRel, lmgr.ShareLock); err != nil {
		return err
	}
	if err := o.ctx.lockRelationExclusive(idxRel); err != nil {
		return err
	}
	idxRel = o.ctx.Catalog.IndexRelFileNode(idx)
	// reindex_index → RelationSetNewRelfilenumber: the index is built into a
	// new file under a fresh relfilenode (GetNewRelFileNumber draws from the
	// OID counter); the new file goes if the transaction aborts, the old one
	// once it commits, and pg_class.relfilenode names the new one.
	// M0095-0004n2b.
	newRel := idxRel
	newRel.RelOid = o.ctx.Catalog.AllocOID()
	scheduled := createdRewriteStorage(o.ctx, newRel, false)
	dop := &ddlOp{ctx: o.ctx}
	if err := dop.bulkBuildBTreeFull(idx, newRel, tbl, cols, resolveIndexKeyExprs(storedPlanCatalog(o.ctx), tbl, idx), idx.Unique, idx.Unique, idx.NullsNotDistinct, idx.Name, pos, predExpr); err != nil {
		if !scheduled {
			_ = removeRelationStorage(o.ctx.Pool, o.ctx.FSM, o.ctx.VM, newRel, false)
		}
		return err
	}
	if err := o.setIndexRelfilenode(idx, idxRel, newRel, scheduled); err != nil {
		return err
	}
	return o.markRebuiltIndexValid(idx, dop.brokenHotChain)
}

// setIndexRelfilenode points idx at the file newRel REINDEX just built and
// retires its old file oldRel at commit (RelationDropStorage), recording
// pg_class.relfilenode. A ROLLBACK puts the old file back in place: the
// session's undo restores the field, and the pending deletes remove the new
// file instead of the old one. M0095-0004n2b.
func (o *reindexOp) setIndexRelfilenode(idx *catalog.Index, oldRel, newRel storage.RelFileNode, newScheduled bool) error {
	prev := idx.RelFileNodeOID
	idx.RelFileNodeOID = newRel.RelOid
	if idx.RelFileNodeOID == idx.OID {
		idx.RelFileNodeOID = 0
	}
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		pool, fsm, vm := o.ctx.Pool, o.ctx.FSM, o.ctx.VM
		sess.RecordSavepointUndo(func() {
			idx.RelFileNodeOID = prev
			if !newScheduled {
				_ = removeRelationStorage(pool, fsm, vm, newRel, false)
			}
		})
	}
	if err := dropRelationStorage(o.ctx, oldRel, false); err != nil {
		return err
	}
	if catalogHeapSyncAvailable(o.ctx) {
		return resyncIndexClassHeapRow(o.ctx, idx)
	}
	return nil
}

// markRebuiltIndexValid is reindex_index's flag repair: an index rebuilt in
// full is ready and valid again, whatever a failed CREATE INDEX CONCURRENTLY
// left it as (index_set_state_flags). M0148-0001c3a8a.
//
// An index that was maintained had the same key for all versions in a HOT chain,
// so brokenChain only matters for one that was not.
func (o *reindexOp) markRebuiltIndexValid(idx *catalog.Index, brokenChain bool) error {
	bad := idx.Invalid || idx.NotReady || idx.OutdatedRow
	if !bad && (idx.CheckXmin == 0 || brokenChain) {
		return nil
	}
	invalid, notReady, outdated, order, checkXmin := idx.Invalid, idx.NotReady, idx.OutdatedRow, idx.Order, idx.CheckXmin
	recordCatalogUndo(o.ctx, func() {
		idx.Invalid, idx.NotReady, idx.OutdatedRow, idx.Order, idx.CheckXmin = invalid, notReady, outdated, order, checkXmin
	})
	if !brokenChain {
		idx.CheckXmin = 0
	} else {
		if err := o.ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		setIndexCheckXmin(o.ctx, idx, effectiveWriterXID(o.ctx))
	}
	idx.Invalid, idx.NotReady, idx.OutdatedRow, idx.Order = false, false, false, nil
	if !catalogHeapSyncAvailable(o.ctx) {
		return nil
	}
	if err := resyncIndexHeapRow(o.ctx, idx); err != nil {
		return err
	}
	// The start of the server can have found the table's indexes invalid by
	// the state of this one, so it is the last moment to record the others.
	for _, other := range o.ctx.Catalog.IndexesOnTable(idx.Table, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if other != idx && other.Invalid {
			if err := resyncIndexHeapRow(o.ctx, other); err != nil {
				return err
			}
		}
	}
	return nil
}

// noticeIfNothingReindexed is ReindexTable's NOTICE (indexcmds.c): when the
// table has no index to rebuild, PG says so. reindex_relation counts the
// TOAST table's index too (REINDEX_REL_PROCESS_TOAST), so a table with a TOAST
// relation never gets the notice. The CONCURRENTLY form has its own wording,
// except on a temporary table, which PG reindexes by the plain path.
// relname is the name as written, without its schema (relation->relname).
func (o *reindexOp) noticeIfNothingReindexed(tbl *catalog.Table, relname string) {
	// A partitioned parent goes through ReindexPartitions, which never emits
	// this notice (verified on PG 18.3, with and without index-less
	// partitions).
	if tbl.PartitionMethod != "" && tbl.PartitionParentOID == 0 {
		return
	}
	// System catalogs are served virtually here, so IndexesOnTable knows
	// none of their indexes; every PG catalog has them (upstream
	// reindex_catalog: REINDEX TABLE pg_class is silent).
	if catalog.IsSystemRelation(tbl.OID) {
		return
	}
	idxs := o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if o.stmt.Concurrently && !tbl.Temp {
		// ReindexRelationConcurrently counts only the indexes it will
		// process: an invalid one was skipped with a WARNING.
		idxs = o.concurrentlyReindexableIndexes(tbl, false)
	}
	if len(idxs) > 0 || catalog.TableHasToastRelation(tbl) {
		return
	}
	if o.stmt.Concurrently && !tbl.Temp {
		o.ctx.AddNotice(fmt.Sprintf("table %q has no indexes that can be reindexed concurrently", relname))
		return
	}
	o.ctx.AddNotice(fmt.Sprintf("table %q has no indexes to reindex", relname))
}

// rebuildTableIndexes rebuilds every btree index on tbl. Used by plain
// REINDEX TABLE. M0122-0007.
func (o *reindexOp) rebuildTableIndexes(tbl *catalog.Table, pos int) error {
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if err := o.rebuildIndex(idx, pos); err != nil {
			return err
		}
	}
	// reindex_relation's REINDEX_REL_PROCESS_TOAST: the TOAST table's index
	// is rebuilt with the table's own. M0095-0004n2c.
	o.rotateToastIndexRelfilenode(tbl)
	return nil
}

// rotateToastIndexRelfilenode gives tbl's TOAST index a new relfilenode, as
// reindex_index → RelationSetNewRelfilenumber does when REINDEX rebuilds it
// (GetNewRelFileNumber draws from the OID counter). A ROLLBACK restores the
// old one through the session's undo. goopg's TOAST index has no file of its
// own (chunks are found by a TOAST-heap scan), so there is nothing to build
// and only pg_class.relfilenode moves; the number is not persisted across a
// restart (the synthetic TOAST rows have no pg_class heap row). M0095-0004n2c.
func (o *reindexOp) rotateToastIndexRelfilenode(tbl *catalog.Table) {
	if tbl == nil || !catalog.TableHasToastRelation(tbl) {
		return
	}
	prev := tbl.ToastIndexFileNode
	tbl.ToastIndexFileNode = o.ctx.Catalog.AllocOID()
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(func() { tbl.ToastIndexFileNode = prev })
	}
}

// rebuildIndexConcurrently is REINDEX INDEX CONCURRENTLY's physical rebuild:
// wait for every transaction that already held the PARENT TABLE locked at
// the start of this call to finish (the existing waitForRelationLockers
// contract, unchanged from before this slice — the CONCURRENTLY guarantee
// real PostgreSQL gives via WaitForLockersMultiple, indexcmds.c:4088), THEN
// build idx's replacement btree into a fresh, catalog-invisible shadow file
// (buildIndexShadow) — mirrors PG's phase order, WaitForLockersMultiple
// before index_concurrently_build (indexcmds.c:4111): waiting first means
// the shadow build's heap scan never observes an in-flight uncommitted
// writer as live (isLiveForUniqueCheck, operators_storage.go), which used to
// raise a spurious 23505 unique-violation when goopg built before waiting.
// After the build, the copy becomes idx's relfilenode (adoptShadow) under a
// brief ACCESS EXCLUSIVE hold on the index (acquireReindexLocks — the same
// locking plain REINDEX INDEX holds for its *entire* rebuild, here held only
// for the hand-over, which is the whole point of CONCURRENTLY not blocking
// for the build). pg_class.relfilenode moves to the copy, the old file goes
// at commit and the copy at abort (M0095-0004n2d1). idx keeps its OID; PG's
// index_concurrently_swap gives the rebuilt index a new one (M0095-0004n2d2).
//
// Known remaining gap (unchanged by this slice, still deferred): PG closes
// the window between "wait returns" and "build scan completes" with a
// second wait + validation scan (indexcmds.c, phase 3) that catches rows
// inserted *during* the build. goopg does not implement that second phase —
// a write that lands on the table WHILE the shadow build's heap scan is in
// flight is not guaranteed to appear in the rebuilt index (M0122-0007,
// design 0122-0007-reindex-physical-rebuild "Deferral").
func (o *reindexOp) rebuildIndexConcurrently(idx *catalog.Index, pos int) error {
	// Nobody else sees a temporary table: CONCURRENTLY is ignored (ReindexIndex).
	if idx != nil && idx.Table != nil && idx.Table.Temp {
		return o.rebuildIndex(idx, pos)
	}
	if err := checkForeignDroppedColumn(idx.Table); err != nil {
		return err
	}
	if idx == nil || idx.Table == nil || idx.Method != "btree" {
		// Non-btree access method: catalog-only, matches the pre-existing no-op.
		return nil
	}
	tblRel := o.ctx.Catalog.RelFileNode(idx.Table)
	if err := o.ctx.waitForRelationLockers(tblRel); err != nil {
		return err
	}
	shadow, err := o.buildIndexShadow(idx, pos)
	if err != nil {
		return o.leaveFailedConcurrentCopy(idx, pos, err)
	}
	if !shadow.built {
		return nil
	}
	idxRel := o.ctx.Catalog.IndexRelFileNode(idx)
	release, err := o.acquireReindexLocks(idxRel, tblRel)
	if err != nil {
		o.discardShadow(shadow)
		return err
	}
	defer release()
	return o.adoptShadow(idx, idxRel, shadow)
}

// adoptShadow makes the copy REINDEX CONCURRENTLY built the index, as PG's
// ReindexRelationConcurrently does: index_concurrently_create_copy makes a
// new index whose OID is also its relfilenode, index_concurrently_build
// fills it, and index_concurrently_swap gives it the old index's name,
// constraint and comments before the old index is dropped. Here the copy's
// file number becomes idx's OID and relfilenode (ReassignIndexOID moves the
// OID-keyed stores), the old index's catalog rows are deleted and the new
// ones written, the old file goes at commit and an abort removes the copy
// instead. 090_reindexdb test 30: "OID has changed|relfilenode has changed".
// M0095-0004n2d1 (relfilenode), M0095-0004n2d2 (OID).
func (o *reindexOp) adoptShadow(idx *catalog.Index, idxRel storage.RelFileNode, shadow indexShadow) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		if err := o.setIndexRelfilenode(idx, idxRel, shadow.rel, shadow.scheduled); err != nil {
			return err
		}
		return o.markRebuiltIndexValid(idx, shadow.brokenHotChain)
	}
	oldOID := idx.OID
	var constraints []Row
	if catalogHeapSyncAvailable(o.ctx) {
		if err := o.ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		xmax := o.ctx.Tx.XID
		for _, dbOid := range tableCatalogDBOids(o.ctx) {
			deleteCatalogRowsForOID(o.ctx, dbOid, oldOID, xmax)
			stampIndexRowsForIndexOID(o.ctx, dbOid, oldOID, xmax)
			if rows := stampConstraintRowsForIndex(o.ctx, dbOid, oldOID, xmax); constraints == nil {
				constraints = rows
			}
		}
		if err := dropRelationDepend(o.ctx, oldOID); err != nil {
			return err
		}
	}
	prevFile := idx.RelFileNodeOID
	undoOID := im.ReassignIndexOID(idx, shadow.rel.RelOid)
	idx.RelFileNodeOID = 0
	delete(o.ctx.pgKeyDescCache, oldOID)
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		pool, fsm, vm, rel, scheduled := o.ctx.Pool, o.ctx.FSM, o.ctx.VM, shadow.rel, shadow.scheduled
		sess.RecordSavepointUndo(func() {
			undoOID()
			idx.RelFileNodeOID = prevFile
			if !scheduled {
				_ = removeRelationStorage(pool, fsm, vm, rel, false)
			}
		})
	}
	if err := dropRelationStorage(o.ctx, idxRel, false); err != nil {
		return err
	}
	if catalogHeapSyncAvailable(o.ctx) {
		if err := syncIndexToCatalogHeap(o.ctx, idx); err != nil {
			return err
		}
		// CopyStatistics, and the old index is dropped.
		if err := dropIndexStatistics(o.ctx, idx, oldOID); err != nil {
			return err
		}
		if err := writeIndexStatistics(o.ctx, idx); err != nil {
			return err
		}
		if err := writeMovedConstraints(o.ctx, constraints, oldOID, idx.OID); err != nil {
			return err
		}
		for _, class := range []uint32{catalog.RelationRelationId, 2606} {
			if text, ok := im.GetComment(class, idx.OID, 0, commentDBOid(o.ctx)); ok {
				if err := storeCommentRow(o.ctx, class, oldOID, 0, ""); err != nil {
					return err
				}
				if err := storeCommentRow(o.ctx, class, idx.OID, 0, text); err != nil {
					return err
				}
			}
		}
	}
	if o.ctx.TxnMgr != nil {
		o.ctx.TxnMgr.SetRelcacheInvalPending()
	}
	return o.markRebuiltIndexValid(idx, shadow.brokenHotChain)
}

// stampIndexRowsForIndexOID deletes the pg_index heap row of index oid in
// dbOid's catalog heap (DROP INDEX leaves it to the pg_class row; the OID
// swap of adoptShadow cannot, since the new row is written right after).
func stampIndexRowsForIndexOID(ctx *Context, dbOid, oid uint32, xmax storage.TransactionID) {
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: catalog.IndexRelationId, Fork: storage.MainFork}
	stampCatalogRows(ctx, rel, xmax, func(data []byte) bool {
		row, err := catalog.DecodePGIndexPhysicalRow(data, nil)
		return err == nil && row.IndexRelid == oid
	})
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		for _, old := range im.SupersededIndexes(oid) {
			deleteCatalogRowsForOID(ctx, dbOid, old, xmax)
			stampIndexRowsForIndexOID(ctx, dbOid, old, xmax)
		}
	}
}

// stampConstraintRowsForIndex deletes the pg_constraint heap rows of the
// constraints that rely on an index and returns them.
func stampConstraintRowsForIndex(ctx *Context, dbOid, index uint32, xmax storage.TransactionID) (rows []Row) {
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: pgConstraintRelOID, Fork: storage.MainFork}
	cols := PGConstraintColumnsPG18()
	stampCatalogRowsTuple(ctx, rel, xmax, func(ht storage.HeapTuple) bool {
		if !catalogTupleLive(ctx, ht.Header) {
			return false // of a transaction that was rolled back
		}
		row := make(Row, len(cols))
		if err := DecodeRowIntoMctxPGTuple(row, cols, bytes.Clone(ht.Data), bytes.Clone(ht.Bitmap), int(ht.Header.Infomask2&storage.HeapNattsMask), nil); err != nil ||
			uint32(row[10].Int) != index {
			return false
		}
		rows = append(rows, row)
		return true
	})
	return rows
}

// writeMovedConstraints writes the rows back for the index's new OID. goopg gives
// a constraint the OID of its index.
func writeMovedConstraints(ctx *Context, rows []Row, oldOID, newOID uint32) error {
	cols := PGConstraintColumnsPG18()
	for _, row := range rows {
		row[10] = NewIntDatum(int64(newOID))
		if uint32(row[0].Int) == oldOID {
			row[0] = row[10]
		}
		for i, c := range cols {
			elem, isArray := strings.CutSuffix(c.Type.Name, "[]")
			if !isArray || row[i].IsNull() {
				continue
			}
			blob, err := encodeArrayValuePGCtx(catalog.Type{Name: elem, IsArray: true}, NewStringDatum(row[i].StringValue()), nil, 0)
			if err != nil {
				return err
			}
			row[i] = NewBytesDatum(blob)
		}
		if _, err := writeHeapRowCanonical(ctx, pgConstraintTableRel(ctx), cols, row); err != nil {
			return err
		}
	}
	return nil
}

// discardShadow removes a shadow build that will not be adopted (a sibling's
// build failed, or the swap lock wait errored). A shadow whose removal is
// already scheduled for abort is removed now all the same: the statement is
// failing, and nothing names the file.
func (o *reindexOp) discardShadow(shadow indexShadow) {
	if shadow.built {
		o.removeShadowFile(shadow.rel)
	}
}

// rebuildTableIndexesConcurrently is REINDEX TABLE/SCHEMA CONCURRENTLY's
// per-table physical rebuild: performs a SINGLE waitForRelationLockers call
// on the table FIRST — waiting for every transaction that already held the
// table locked at the start of this call to finish, the same
// WaitForLockersMultiple-before-build phase order real PostgreSQL uses per
// parent heap relation (indexcmds.c:4088 before :4111, ReindexRelation
// Concurrently) — and only then builds a shadow file for every btree index
// on tbl (mirroring how CREATE INDEX CONCURRENTLY's own start-time snapshot
// is captured before its build), and finally swaps each index's shadow in,
// one at a time, exactly as plain REINDEX TABLE's rebuildTableIndexes
// already does per index. Waiting first (rather than building first, as
// before this slice) means the shadow build's heap scan never observes an
// in-flight uncommitted writer as live, which used to raise a spurious
// 23505 unique-violation. A build failure on any index cleans up every
// shadow already built for earlier indexes on this table before returning
// the error. M0122-0007.
//
// Known remaining gap (unchanged by this slice, still deferred): PG closes
// the window between "wait returns" and "build scan completes" with a
// second wait + validation scan (indexcmds.c, phase 3) that catches rows
// inserted *during* the build; goopg implements neither CONCURRENTLY form's
// second phase (design 0122-0007-reindex-physical-rebuild "Deferral").
func (o *reindexOp) rebuildTableIndexesConcurrently(tbl *catalog.Table, pos int) error {
	// Nobody else sees a temporary table: CONCURRENTLY is ignored (ReindexTable).
	if tbl.Temp {
		return o.rebuildTableIndexes(tbl, pos)
	}
	idxs := o.concurrentlyReindexableIndexes(tbl, true)
	tblRel := o.ctx.Catalog.RelFileNode(tbl)
	if err := o.ctx.waitForRelationLockers(tblRel); err != nil {
		return err
	}
	shadows := make(map[uint32]indexShadow, len(idxs))
	for _, idx := range idxs {
		shadow, err := o.buildIndexShadow(idx, pos)
		if err != nil {
			for _, sh := range shadows {
				o.discardShadow(sh)
			}
			return o.leaveFailedConcurrentCopy(idx, pos, err)
		}
		if shadow.built {
			shadows[idx.OID] = shadow
		}
	}
	for _, idx := range idxs {
		shadow, ok := shadows[idx.OID]
		if !ok {
			continue
		}
		idxRel := o.ctx.Catalog.IndexRelFileNode(idx)
		release, err := o.acquireReindexLocks(idxRel, tblRel)
		if err != nil {
			return err
		}
		adoptErr := o.adoptShadow(idx, idxRel, shadow)
		release()
		if adoptErr != nil {
			return adoptErr
		}
	}
	// ReindexRelationConcurrently rebuilds the TOAST table's index with the
	// table's own (it adds the toast relation's indexes to the list).
	// M0095-0004n2d1, M0095-0004n2d3.
	if !tbl.Temp {
		o.replaceToastIndex(tbl)
	}
	return nil
}

// replaceToastIndex is REINDEX CONCURRENTLY of tbl's TOAST index: PG builds a
// new index (index_concurrently_create_copy: a new OID, which is also its
// relfilenode) and swaps it in under the old name, so pg_toast_<oid>_index
// gets a new OID and relfilenode. goopg's TOAST index has no file, so only
// the catalog identity moves; a ROLLBACK restores it through the session's
// undo. Not persisted across a restart, like rotateToastIndexRelfilenode.
// M0095-0004n2d3.
func (o *reindexOp) replaceToastIndex(tbl *catalog.Table) {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok || tbl == nil || !catalog.TableHasToastRelation(tbl) {
		return
	}
	undo := im.ReassignToastIndexOID(tbl, o.ctx.Catalog.AllocOID())
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(undo)
	}
}

// buildIndexShadow physically builds idx's would-be-rebuilt btree contents
// into a fresh RelFileNode that shares idx's tablespace/database identity
// but a brand-new RelOid (minted via Catalog.AllocOID(), never registered in
// the catalog — the same "synthetic OID, no catalog entry" pattern named
// CHECK constraints already use) — so the build never touches idx's own
// on-disk file, letting concurrent readers/writers of the LIVE index proceed
// throughout. Returns built=false for non-btree access methods (gist/spgist/
// gin/brin are catalog-only in goopg — nothing to rebuild), matching
// rebuildIndex's existing no-op for those. The returned file is fully built
// and durably flushed before return, and its removal at abort is scheduled
// (createdRelationStorage); adoptShadow makes it the index's relfilenode.
func (o *reindexOp) buildIndexShadow(idx *catalog.Index, pos int) (indexShadow, error) {
	if idx == nil || idx.Method != "btree" || idx.Table == nil {
		return indexShadow{}, nil
	}
	tbl := idx.Table
	cols := make([]*catalog.Column, len(idx.Columns))
	for i, name := range idx.Columns {
		if name == "" {
			// Expression column (e.g. lower(col)): cols[i] stays nil and the
			// key bytes come from resolveIndexKeyExprs(tbl, idx) below, which
			// the bulk build evaluates per row (M0119-0006) — the same
			// expression the runtime maintain path encodes on INSERT.
			continue
		}
		col, ok := o.ctx.Catalog.LookupColumn(tbl, name)
		if !ok {
			return indexShadow{}, &ExecError{Code: "42703", Pos: pos, Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name)}
		}
		cols[i] = col
	}
	var predExpr optimizer.Expr
	if idx.HasPredicate {
		predExpr, _ = optimizer.ResolveIndexPredicateOf(storedPlanCatalog(o.ctx), idx, tbl)
	}
	shadowRel := o.ctx.Catalog.IndexRelFileNode(idx)
	shadowRel.RelOid = o.ctx.Catalog.AllocOID()
	// RelationCreateStorage's pending delete: an abort removes the copy.
	scheduled := createdRewriteStorage(o.ctx, shadowRel, false)
	dop := &ddlOp{ctx: o.ctx}
	buildErr := dop.bulkBuildBTreeFull(idx, shadowRel, tbl, cols, resolveIndexKeyExprs(storedPlanCatalog(o.ctx), tbl, idx), idx.Unique, idx.Unique, idx.NullsNotDistinct, idx.Name, pos, predExpr)
	if buildErr != nil {
		o.removeShadowFile(shadowRel)
		return indexShadow{}, buildErr
	}
	if o.ctx.Pool != nil {
		if err := o.ctx.Pool.FlushRel(shadowRel); err != nil {
			o.removeShadowFile(shadowRel)
			return indexShadow{}, &ExecError{Code: "XX000", Pos: pos, Message: err.Error()}
		}
	}
	return indexShadow{rel: shadowRel, built: true, scheduled: scheduled, brokenHotChain: dop.brokenHotChain}, nil
}

// indexShadow is one REINDEX CONCURRENTLY copy: the file it was built into,
// whether one was built at all (non-btree indexes have no file), and whether
// its removal at abort is scheduled (createdRelationStorage).
type indexShadow struct {
	rel            storage.RelFileNode
	built          bool
	scheduled      bool
	brokenHotChain bool
}

// removeShadowFile best-effort removes a shadow file built by
// buildIndexShadow that turned out not to be needed (a sibling index's build
// failed, or the post-build CONCURRENTLY wait itself errored) — delegates to
// removeShadowRelationFile's (operators_ddl.go) non-fatal cleanup contract.
func (o *reindexOp) removeShadowFile(rel storage.RelFileNode) {
	dop := &ddlOp{ctx: o.ctx}
	dop.removeShadowRelationFile(rel)
}

// acquireReindexLocks takes and HOLDS — unlike acquireRelLockMaybeTransient's
// wait-only-then-release pattern used elsewhere in this file — an ACCESS
// EXCLUSIVE lock on the index plus a SHARE lock on its parent table for the
// duration of a physical rebuild. The returned func releases both; call it
// unconditionally (defer) once the rebuild finishes, success or error. A zero
// backend identity (no live connection, e.g. an embedded/test context) or a
// system-catalog relation (OID below firstNormalObjectOID) is treated as
// always available, matching every other lock helper in this file.
func (o *reindexOp) acquireReindexLocks(idxRel, tblRel storage.RelFileNode) (func(), error) {
	c := o.ctx
	if idxRel.RelOid < firstNormalObjectOID || tblRel.RelOid < firstNormalObjectOID {
		return func() {}, nil
	}
	backend := c.BackendID
	if c.TxnLockBackendID != 0 {
		backend = c.TxnLockBackendID
	}
	if backend == 0 {
		return func() {}, nil
	}
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	tblTag := c.relLockTag(tblRel)
	idxTag := c.relLockTag(idxRel)
	// A blocked relation-lock acquisition shows as Lock:relation (LockRelationOid
	// → ProcSleep); report only a real wait (M-NIGHTLY AI-20261020-013101-002,
	// reindex-schema).
	acquire := func(tag lmgr.LockTag, mode lmgr.Mode) error {
		if tableLockMgr.TryAcquire(backend, tag, mode) == nil {
			return nil
		}
		if c.Activity != nil {
			c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitRelationLock)
			defer c.Activity.WaitEventEnd(c.ProcNum)
		}
		return tableLockMgr.AcquireWithTimeout(lockCtx, backend, tag, mode, c.deadlockTimeout())
	}
	if err := acquire(tblTag, lmgr.ShareLock); err != nil {
		return nil, reindexLockWaitError(err)
	}
	if err := acquire(idxTag, lmgr.AccessExclusiveLock); err != nil {
		tableLockMgr.Release(backend, tblTag, lmgr.ShareLock)
		return nil, reindexLockWaitError(err)
	}
	return func() {
		tableLockMgr.Release(backend, idxTag, lmgr.AccessExclusiveLock)
		tableLockMgr.Release(backend, tblTag, lmgr.ShareLock)
	}, nil
}

// reindexLockWaitError maps a lockmgr wait failure onto the same ExecError
// shape acquireRelLockMaybeTransient uses (context.go), so REINDEX's lock
// wait reports deadlocks/cancellations identically to every other blocking
// DDL lock acquisition in this codebase.
func reindexLockWaitError(err error) error {
	if err == lmgr.ErrDeadlockDetected {
		return &ExecError{Code: "40P01", Message: "deadlock detected"}
	}
	if ee := lockWaitCancelError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// schemaTableNamesByOID returns the qualified names of every non-virtual user
// table in schemaName, ordered by OID (creation order). REINDEX SCHEMA
// locks/waits/rebuilds relations in this order so the first stall is on the
// earliest-created locked table, matching upstream's relation processing
// order. Returning names (rather than resolved Table pointers or
// RelFileNodes captured once up front) lets the caller re-resolve each
// relation via LookupTable immediately before use, so a table concurrently
// dropped while REINDEX SCHEMA waits on an earlier one is detected and
// skipped instead of operating on stale catalog state. M0118-0008.
func (o *reindexOp) schemaTableNamesByOID(schemaName string) []parser.ObjectName {
	// M0146-0196: enumerate and re-resolve inside the CONNECTION's database
	// namespace. TablesInSchema is not a SearchPathCatalog override, so the
	// connection-namespace oid must be passed explicitly here — routing
	// through ctxPlanCatalog would silently enumerate DefaultDBOid's schema
	// (the pre-fix silent no-op this fixes).
	nsOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	tables := o.ctx.Catalog.TablesInSchema(schemaName, nsOid)
	type namedOID struct {
		name parser.ObjectName
		oid  uint32
	}
	named := make([]namedOID, 0, len(tables))
	for _, tn := range tables {
		tbl, ok := o.ctx.Catalog.LookupTable(tn, nsOid)
		if !ok {
			continue
		}
		named = append(named, namedOID{name: tn, oid: tbl.OID})
	}
	sort.Slice(named, func(i, j int) bool { return named[i].oid < named[j].oid })
	out := make([]parser.ObjectName, len(named))
	for i, n := range named {
		out[i] = n.name
	}
	return out
}

// indexOfDot returns the index of '.' in s, or -1 if not present.
func indexOfDot(s string) int {
	for i, c := range s {
		if c == '.' {
			return i
		}
	}
	return -1
}

// concurrentlyReindexableIndexes is ReindexRelationConcurrently's index
// list for tbl: an invalid index is skipped — with PG's WARNING when warn is
// set — because rebuilding it concurrently would need the very build that
// failed; REINDEX INDEX fixes it instead. M0148-0001c3a8a.
func (o *reindexOp) concurrentlyReindexableIndexes(tbl *catalog.Table, warn bool) []*catalog.Index {
	all := o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	out := make([]*catalog.Index, 0, len(all))
	for _, idx := range all {
		if idx != nil && idx.Invalid {
			if warn {
				schema := idx.Schema
				if schema == "" {
					schema = tbl.Schema
				}
				if schema == "" {
					schema = "public"
				}
				o.ctx.AddWarningWithHintInline("XX002",
					fmt.Sprintf("skipping reindex of invalid index \"%s.%s\"", schema, idx.Name),
					"Use DROP INDEX or REINDEX INDEX.")
			}
			continue
		}
		out = append(out, idx)
	}
	return out
}

// leaveFailedConcurrentCopy reproduces what a failed REINDEX CONCURRENTLY
// leaves behind in PG: phase 1 committed a copy of the index named
// `<index>_ccnew` (ChooseRelationName) before index_concurrently_build ran,
// so the build error leaves that copy INVALID and names it in the error
// (`could not create unique index "x_ccnew"`). The copy is created here by
// a concurrent build of the same definition, which fails the same way and
// so stays registered invalid (createBTreeIndex's Concurrent path). A build
// error that does not recur is returned unchanged. M0148-0001c3a8a.
func (o *reindexOp) leaveFailedConcurrentCopy(idx *catalog.Index, pos int, buildErr error) error {
	ee, ok := buildErr.(*ExecError)
	if !ok || idx == nil || idx.Table == nil || ee.Code == "42703" {
		return buildErr
	}
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	name := idx.Name + "_ccnew"
	for n := 1; ; n++ {
		if _, taken := o.ctx.Catalog.LookupIndex(catalog.ExplicitName(idx.Schema, name), dbOid); !taken {
			break
		}
		name = fmt.Sprintf("%s_ccnew%d", idx.Name, n)
	}
	var colExprs []parser.Expr
	if len(idx.ColExprs) > 0 {
		colExprs = make([]parser.Expr, len(idx.ColExprs))
		for i, e := range idx.ColExprs {
			if e != nil {
				colExprs[i] = *e
			}
		}
	}
	var predExpr optimizer.Expr
	if idx.HasPredicate {
		predExpr, _ = optimizer.ResolveIndexPredicateOf(storedPlanCatalog(o.ctx), idx, idx.Table)
	}
	dop := &ddlOp{ctx: o.ctx}
	copyName := parser.ObjectName{Schema: idx.Schema, Name: name}
	err := dop.createBTreeIndex(pos, copyName, idx.Table, idx.Columns, colExprs, idx.Unique, false, idx.NullsNotDistinct,
		idx.ColDescending, idx.ColNullsFirst, &btreeIndexProps{
			Predicate:       predExpr,
			HasPredicate:    idx.HasPredicate,
			PredicateString: idx.PredicateString,
			IncludeColumns:  idx.IncludeColumns,
			ColOpClasses:    idx.ColOpClasses,
			ColCollations:   idx.ColCollations,
			Concurrent:      true,
		})
	if err == nil {
		// The build succeeded this time: no failure to leave behind.
		_ = o.ctx.Catalog.DropIndex(copyName, dbOid)
		return buildErr
	}
	return err
}

// reindexDatabase is ReindexMultipleTables for REINDEX DATABASE: every
// table and materialized view of the current database, in OID order, each
// reindexed as REINDEX TABLE would (its TOAST relation's index included in
// PG). Since PG 16 the system catalogs are left out (REINDEX SYSTEM covers
// them), as are other sessions' temporary tables (RELATION_IS_OTHER_TEMP);
// a relation dropped meanwhile is skipped. M0095-0004n2b.
func (o *reindexOp) reindexDatabase() error {
	if o.stmt.Name != "" && o.stmt.Name != o.ctx.CurrentDatabase {
		return &ExecError{Code: "0A000", Pos: o.stmt.Pos(), Message: "can only reindex the currently open database"}
	}
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	nsOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	owner := sessionTempOwner(o.ctx)
	type named struct {
		name parser.ObjectName
		oid  uint32
	}
	var rels []named
	for _, tbl := range im.UserTableHandles(nsOid) {
		if tbl == nil || tbl.Virtual || tbl.IsSequence || tbl.OID < catalog.FirstUserOID {
			continue
		}
		if tbl.Temp && tbl.TempOwner != "" && tbl.TempOwner != owner {
			continue
		}
		rels = append(rels, named{tbl.ExplicitName(), tbl.OID})
	}
	sort.Slice(rels, func(i, j int) bool { return rels[i].oid < rels[j].oid })
	for _, r := range rels {
		tbl, ok := o.ctx.Catalog.LookupTable(r.name, nsOid)
		if !ok || tbl.OID != r.oid {
			continue
		}
		var err error
		if o.stmt.Concurrently {
			err = o.rebuildTableIndexesConcurrently(tbl, o.stmt.Pos())
		} else {
			err = o.rebuildTableIndexes(tbl, o.stmt.Pos())
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// reindexTablespace resolves REINDEX's TABLESPACE option as ExecReindex does
// (indexcmds.c): an unknown tablespace is 42704, and the database's own
// default tablespace means no move (0). M0095-0004n4.
func (o *reindexOp) reindexTablespace() (uint32, error) {
	if o.stmt.Tablespace == "" {
		return 0, nil
	}
	oid, found := o.ctx.Catalog.LookupTablespaceOID(o.stmt.Tablespace)
	if !found {
		return 0, &ExecError{Code: "42704", Message: fmt.Sprintf("tablespace %q does not exist", o.stmt.Tablespace)}
	}
	if oid == catalog.DefaultTablespaceOID {
		return 0, nil
	}
	return oid, nil
}
