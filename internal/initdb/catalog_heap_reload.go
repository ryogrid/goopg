package initdb

// Phase-B0.1 (docs/design/wal-pg-identical-stream/02a §2): the generic
// per-catalog heap-scan reload framework. One shared scan loop + ONE
// visibility filter replace the per-scanner copies; each converted catalog
// contributes a catalogReloadDesc instead of a bespoke *_ddl_recovery.go
// scanner. loadUserTablesFromHeapForDB (pg_class + pg_attribute) is the
// first user — a pure refactor with zero behavior change.

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// catalogRowLive is the SINGLE liveness filter for catalog-heap reload scans,
// transcribed from the pre-B0.1 pg_class/pg_attribute scans (open.go, M0030-0007
// / M0106-0010) — doc 02a §2.3 is the normative statement of these rules:
//
//  1. xmin == Invalid → not a real tuple.
//  2. Non-zero xmax → dead UNLESS the xmax transaction aborted (P0-E5 / B0.2:
//     consult the xmax's CLOG status instead of the old unconditional-dead
//     rule, so an ABORTED updater/deleter does not kill the only live
//     version — see docs/design/0100-0149/p0-e4-catalog-xmax-loss-repro.md).
//     "committed or in the recovered-CLOG unknown window → dead; aborted →
//     live" (doc 02a §2.3's B0.2 rule). The crash-recovery implicit-abort
//     sweep (initdb.Open, MarkUnknownAsAborted) always runs BEFORE any
//     catalog reload, so a genuinely in-flight-at-crash xmax has already been
//     resolved to Aborted by the time this filter runs; a residual Unknown
//     status here means the XID predates the CLOG's retained horizon (frozen/
//     truncated — treated as committed, matching storage.XidCommitted's
//     OldestClogXid short-circuit and PG's own frozen-XID convention) or is a
//     subtransaction XID that production never individually stamps in CLOG
//     (M0143-0008's sibling gap — see the deferral ledger; a superseded row
//     deleted by a committed-but-never-directly-stamped subxact can
//     resurrect after a sufficiently later restart, out of scope for P0-E5's
//     top-level-transaction incident).
//  3. Aborted xmin → dead, for every layout, unless it is frozen: then the xid may
//     be that of a later transaction. This is deliberately the ONLY
//     xmin check for PG18-canonical rows: basebackup tuples carry upstream
//     xmin values that are out-of-range for the local clog (GetStatus →
//     Unknown) and must pass through, or catalogs empty on standby bootstrap.
//  4. requireCommittedXmin (legacy-layout rows in scans that opt in) → the
//     row additionally needs a locally-committed xmin.
func catalogRowLive(clog *transam.CLog, ht storage.HeapTuple, requireCommittedXmin bool) bool {
	if ht.Header.Xmin == storage.InvalidTransactionID {
		return false
	}
	if ht.Header.Xmax != storage.InvalidTransactionID && !storage.IsHeapTupleLockOnly(ht.Header.Infomask) {
		// No CLOG context (bootstrap/unit path without recovery wiring):
		// conservative default, matches the pre-B0.2 behavior.
		if clog == nil {
			return false
		}
		if clog.GetStatus(ht.Header.Xmax) != transam.TxnStatusAborted {
			return false // committed, sub-committed, or unknown/horizon: dead
		}
		// xmax aborted: this version was never actually superseded — it is
		// still the live row. Fall through to the xmin checks below.
	}
	if clog == nil || storage.HeapXminIsFrozen(ht.Header.Infomask) {
		return true
	}
	if clog.GetStatus(ht.Header.Xmin) == transam.TxnStatusAborted {
		return false
	}
	if requireCommittedXmin && clog.GetStatus(ht.Header.Xmin) != transam.TxnStatusCommitted {
		return false
	}
	return true
}

// scanCatalogHeapRows is the generic reload scan loop: walk every block of a
// catalog heap, extract live tuples per catalogRowLive, and decode them.
//
// decode inspects the raw tuple (and its heap TID, for TID-carrying caches)
// and returns (row, requireCommittedXmin, err):
// requireCommittedXmin feeds rule 4 above — pg_class returns !physicalRow
// (legacy-layout rows need a committed xmin), pg_attribute always returns
// false (its scan never had the committed branch). A decode error skips the
// tuple, exactly like the pre-B0.1 scans.
//
// A missing or empty heap returns (nil, nil): catalogs are absent on old
// clusters / fresh initdb and that is not an error. Block-read failures are
// fatal (the file exists but cannot be read); torn line-pointer counts skip
// the block, matching the historical loops.
func scanCatalogHeapRows(mgr *storage.Manager, rel storage.RelFileNode, clog *transam.CLog,
	name string, decode func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error)) ([]any, error) {
	nBlocks, err := mgr.NBlocks(rel)
	if err != nil || nBlocks == 0 {
		return nil, nil
	}
	page := make(storage.Page, storage.BlockSize)
	var rows []any
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		if err := mgr.ReadBlock(rel, blk, page); err != nil {
			return nil, fmt.Errorf("%s reload: read blk %d: %w", name, blk, err)
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			continue
		}
		for slot := uint16(1); slot <= uint16(count); slot++ {
			ht, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue
			}
			if ht.Header.Xmin == storage.InvalidTransactionID {
				continue
			}
			// P0-E5/B0.2: a non-zero Xmax is NOT rejected here — that was the
			// bug (this pre-filter ran BEFORE catalogRowLive's CLOG-aware
			// check below could ever see the tuple, so upgrading rule 2 in
			// catalogRowLive alone was a no-op against production reload
			// calls). catalogRowLive below is the single source of truth for
			// xmax liveness now; decode only needs a real (xmin-valid) tuple.
			row, requireCommitted, derr := decode(ht, storage.ItemPointer{Block: blk, Offset: slot})
			if derr != nil {
				if rel.DBOid == 0 {
					slog.Warn("shared catalog reload: undecodable row skipped",
						"catalog", name, "block", blk, "slot", slot, "xmin", ht.Header.Xmin, "err", derr)
				}
				continue
			}
			if !catalogRowLive(clog, ht, requireCommitted) {
				// M0146-0035: a shared-catalog row with no deleter that is
				// still rejected lost its inserting transaction's status
				// (aborted, or a CLOG lane read as Unknown and swept). A
				// clone that came up without database/role `tpch` left no
				// trace of which; this names the xid and its CLOG status.
				if rel.DBOid == 0 && ht.Header.Xmax == storage.InvalidTransactionID {
					st := "no-clog"
					if clog != nil {
						switch clog.GetStatus(ht.Header.Xmin) {
						case transam.TxnStatusAborted:
							st = "aborted"
						case transam.TxnStatusCommitted:
							st = "committed"
						case transam.TxnStatusSubCommitted:
							st = "sub-committed"
						default:
							st = "unknown"
						}
					}
					slog.Warn("shared catalog reload: row rejected by xmin status",
						"catalog", name, "block", blk, "slot", slot, "xmin", ht.Header.Xmin, "clog", st)
				}
				continue
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// catalogReloadDesc describes one catalog's startup reload. Converted
// catalogs (B1+) register a descriptor here instead of keeping a bespoke
// scanner; Slot values are DERIVED from the historical recovery-pass call
// sequence in Open (doc 02a §2.4) so relative order never changes as
// catalogs migrate.
type catalogReloadDesc struct {
	Name string // "pg_namespace" — log/error labels only
	Slot int    // recovery-pass slot (02a §2.4); lower runs first
	// Fatal: a reload error aborts startup (schema/table precedent) instead
	// of warn-and-continue (statistics/index precedent, Open).
	Fatal bool
	// Reload performs the catalog's scan+apply. Simple single-heap catalogs
	// build this with simpleCatalogReload; multi-heap joins (the pg_class +
	// pg_attribute exemplar) implement it directly.
	Reload func(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32) error
}

// simpleCatalogReload builds a Reload for a single-heap catalog from the doc
// 02a §2.2 Decode/ApplyBatch pair. shared=true scans global/<relOid> (B4).
func simpleCatalogReload(relOid uint32, shared bool, name string,
	decode func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error),
	applyBatch func(cat *catalog.InMemory, nsDBOid uint32, rows []any) error,
) func(*storage.Manager, *catalog.InMemory, *transam.CLog, uint32, uint32) error {
	return func(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32) error {
		dbOid := heapDBOid
		if shared {
			dbOid = 0 // global/ tablespace routing (B4)
		}
		rel := storage.RelFileNode{DBOid: dbOid, RelOid: relOid, Fork: storage.MainFork}
		rows, err := scanCatalogHeapRows(mgr, rel, clog, name, decode)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		return applyBatch(cat, nsDBOid, rows)
	}
}

// reloadUserSchemasFromHeap is B1.1's pg_namespace reload — the generic
// heap-scan replacement for the retired replaySchemaDDLRecords scanner
// (RecordKinds 34/35/100/101). It scans base/<cat.DBOID()>/2615 for live
// rows with oid >= FirstUserOID (builtin schemas stay compiled-in +
// initdb-populated), re-registers each into the global schema registry with
// its recovered OID and owner, and seeds the TID-carrying cache so a later
// ALTER/DROP can locate the row (doc 02a §3.3). Dropped/renamed schemas
// need no special handling: their old versions carry xmax and the liveness
// filter skips them.
func reloadUserSchemasFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	// Only the connecting catalog's own pg_namespace heap, and deliberately so:
	// this pass runs EARLY (before the pg_database reload), because the
	// ts_dict/ts_config passes that follow it need the schema OID map already
	// populated. The database list does not exist yet at this point, so the
	// per-database heaps are picked up later by
	// ReloadUserDatabaseSchemasFromHeap.
	return reloadUserSchemasFromHeapForDB(mgr, cat, clog, cat.DBOID())
}

// ReloadUserDatabaseSchemasFromHeap scans the pg_namespace heap of every
// CREATE DATABASEd database and re-registers its user schemas.
//
// It exists as a SECOND pass because of an ordering constraint, not for
// symmetry: reloadUserSchemasFromHeap above must run before the ts_dict and
// ts_config reloads (they resolve schema OIDs), which is before the
// pg_database reload that establishes the database list. So the per-database
// heaps cannot be read in that first pass — there is nothing to iterate yet.
//
// Without this, a CREATE SCHEMA issued inside a CREATE DATABASEd database
// VANISHED on restart: its heap row sat unread in base/<thatDbOid>/2615 and
// the schema simply ceased to exist. Tables in that database reloaded fine
// (they have their own per-database pass), which is exactly what disguised the
// gap as an extension-only problem — reloadUserExtensionsFromHeap could then
// not resolve the schema OID and fell back to "public".
//
// The skip set mirrors reloadUserExtensionsFromHeap's, which reads
// per-database heaps under the same rules.
func ReloadUserDatabaseSchemasFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := reloadUserSchemasFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// reloadUserSchemasFromHeapForDB scans base/<heapDBOid>/2615 and re-registers
// each live user schema in that database's own schema set — pg_namespace is
// per-database, at runtime and across a restart alike (M0119-0006).
func reloadUserSchemasFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	return reloadUserSchemasFromHeapForDBMode(mgr, cat, clog, heapDBOid, false)
}

// reloadUserSchemasFromHeapForDBMode is reloadUserSchemasFromHeapForDB; with
// replay set it is a running standby's catalog refresh (M0149-0032d): only
// committed rows count, and a registered user schema of the database whose
// row is gone (a replayed DROP SCHEMA) is unregistered.
func reloadUserSchemasFromHeapForDBMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, replay bool) error {
	type nsRow struct {
		oid   uint32
		name  string
		owner uint32
		tid   storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2615, Fork: storage.MainFork}
	cols := executor.PGNamespaceColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_namespace",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return nsRow{
				oid:   uint32(decoded[0].Int),
				name:  decoded[1].StringValue(),
				owner: uint32(decoded[2].Int),
				tid:   tid,
			}, replay, nil
		})
	if err != nil {
		return err
	}
	nsDB := catalog.NamespaceDBOid(heapDBOid)
	live := map[string]bool{}
	bootRows := map[uint32]bootstrapNsRow{}
	for _, r := range rows {
		ns := r.(nsRow)
		if ns.name == "" {
			continue
		}
		if ns.oid < catalog.FirstUserOID {
			bootRows[ns.oid] = bootstrapNsRow{name: ns.name, owner: ns.owner,
				tid: catalog.SchemaHeapTID{Block: uint32(ns.tid.Block), Offset: ns.tid.Offset}}
			continue
		}
		live[ns.name] = true
		cat.RegisterSchemaDuringRecovery(ns.name, ns.oid, nsDB)
		if ns.owner != 0 {
			cat.SetSchemaOwnerDuringRecovery(ns.name, ns.owner, nsDB)
		}
		cat.SetSchemaHeapTID(ns.name, catalog.SchemaHeapTID{Block: uint32(ns.tid.Block), Offset: ns.tid.Offset}, nsDB)
	}
	reloadBootstrapSchemaRows(cat, bootRows, nsDB)
	if replay {
		for name, oid := range cat.UserSchemasInDB(nsDB) {
			if oid >= catalog.FirstUserOID && !live[name] {
				cat.UnregisterSchemaDuringRecovery(name, nsDB)
			}
		}
	}
	return nil
}

// ReloadCatalogRelFileNodes restores, for the default database and every
// user database, the relfilenodes REINDEX gave system relations: a live
// pg_class heap row of a system relation (oid below FirstUserOID) whose
// relfilenode is neither 0 (a mapped catalog) nor its own oid names the
// file the relation now lives in (catalog.InMemory.SetCatalogRelFileNode).
// M0095-0004n2e1.
func ReloadCatalogRelFileNodes(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	dbs := []uint32{catalog.DefaultDBOid}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid || dbOid == catalog.PostgresDBOid {
			continue
		}
		dbs = append(dbs, dbOid)
	}
	for _, db := range dbs {
		rel := storage.RelFileNode{DBOid: db, RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
		rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_class relfilenode",
			func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
				r, derr := catalog.DecodePGClassPhysicalRow(ht.Data)
				if derr != nil {
					return nil, false, nil
				}
				return r, false, nil
			})
		if err != nil {
			return err
		}
		for _, x := range rows {
			r, ok := x.(catalog.PGClassRow)
			if !ok || r.OID == 0 || r.OID >= catalog.FirstUserOID || r.RelFileNode == 0 || r.RelFileNode == r.OID {
				continue
			}
			cat.SetCatalogRelFileNode(db, r.OID, r.RelFileNode)
		}
	}
	return nil
}

// bootstrapNsRow is one bootstrap pg_namespace heap row (OID below
// FirstUserOID) as reloadBootstrapSchemaRows needs it.
type bootstrapNsRow struct {
	name  string
	owner uint32
	tid   catalog.SchemaHeapTID
}

// reloadBootstrapSchemaRows applies one database's bootstrap pg_namespace
// rows (pg_catalog, pg_toast, public, information_schema — every database
// gets them from its template) to that database's schema set: a row that is
// gone was dropped there (DROP SCHEMA public), a row under another name was
// renamed there, and a surviving row carries the database's own owner
// (ALTER SCHEMA public OWNER TO). The shared bootstrap set is never changed
// — pg_namespace is per-database in PostgreSQL. A heap without the
// pg_catalog row never held the bootstrap rows (a data directory older than
// the initdb seed), so it decides nothing. M0110-0001a.
func reloadBootstrapSchemaRows(cat *catalog.InMemory, bootRows map[uint32]bootstrapNsRow, nsDB uint32) {
	if _, ok := bootRows[catalog.PGCatalogNamespaceOID]; !ok {
		return
	}
	for name, oid := range cat.BootstrapSchemas() {
		row, ok := bootRows[oid]
		if !ok {
			cat.HideBootstrapSchemaDuringRecovery(name, nsDB)
			continue
		}
		if row.name != name {
			cat.HideBootstrapSchemaDuringRecovery(name, nsDB)
		}
		cat.RegisterSchemaDuringRecovery(row.name, oid, nsDB)
		if row.owner != 0 {
			cat.SetSchemaOwnerDuringRecovery(row.name, row.owner, nsDB)
		}
		cat.SetSchemaHeapTID(row.name, row.tid, nsDB)
	}
}

// loadColumnDefaultsFromHeap is B5 Slice B's pg_attrdef reload — the generic
// heap-scan replacement for the retired replayColumnDefaultsRecords WAL scan
// (RecordKindColumnDefaults 69). Column DEFAULT expressions now journal as
// real pg_attrdef HEAP rows (base/<dbOid>/2604, one per defaulted column,
// adbin = the expression as SQL text) written by syncTableToCatalogHeap; this
// pass re-parses them onto the reloaded columns. Must run AFTER every
// loadUserTablesFromHeap pass (main DB + each user DB) so the owning table is
// already registered.
//
// pg_attrdef rows live in each database's OWN heap (the write routes via
// tableCatalogHeapDBOid = NamespaceDBOid(currentDB)); the main postgres DB's
// rows land in base/DefaultDBOid/2604. Scan that heap plus each registered
// user database's heap (tableOfHeapRow).
func loadColumnDefaultsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	// Main DB catalog rows are written under the DefaultDBOid namespace heap.
	if err := loadColumnDefaultsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadColumnDefaultsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	// AttrDefaultFetch's "pg_attrdef record(s) missing" warning: clusters
	// written before M0149-0100 have no row for a generated column.
	for _, tbl := range cat.AllTables() {
		for _, col := range tbl.Columns {
			if col.GeneratedAlways && col.GeneratedExpr == "" {
				slog.Warn("generation expression of a column is missing from pg_attrdef; new rows get NULL until the column is created again",
					"relation", tbl.QualifiedName(), "column", col.Name)
			}
		}
	}
	return nil
}

// loadColumnDefaultsFromHeapForDB scans base/<heapDBOid>/2604 and re-parses each
// live pg_attrdef row's adbin onto the owning table's column (matched by
// adrelid → table OID, adnum → 1-based ordinal). A missing/empty heap is a
// no-op. A deparse/reparse gap for one column degrades to the pre-record state
// (NULL default) rather than failing startup, matching the old replay. The row
// of a generated column (attgenerated, set by loadUserTablesFromHeap) holds its
// generation expression.
func loadColumnDefaultsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type adRow struct {
		adrelid uint32
		adnum   int16
		adbin   string
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2604, Fork: storage.MainFork}
	cols := executor.PGAttrdefColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_attrdef",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return adRow{
				adrelid: uint32(decoded[1].Int),
				adnum:   int16(decoded[2].Int),
				adbin:   decoded[3].StringValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		ad := r.(adRow)
		if ad.adrelid == 0 || ad.adnum < 1 || ad.adbin == "" {
			continue
		}
		tbl, _, ok := tableOfHeapRow(cat, ad.adrelid, heapDBOid)
		if !ok || tbl == nil {
			continue // table dropped since the row was written
		}
		for i := range tbl.Columns {
			col := &tbl.Columns[i]
			if col.Ordinal+1 != int(ad.adnum) {
				continue
			}
			if col.GeneratedAlways {
				col.GeneratedExpr = executor.StoredExprText(tbl, ad.adbin)
			} else if expr, perr := rebuildAttrdefExpr(ad.adbin); perr == nil {
				col.DefaultExpr = expr
			} else if expr := parseUnquotedDefault(cat, ad.adbin, heapDBOid); expr != nil {
				col.DefaultExpr = expr
			} else {
				slog.Warn("default of a column cannot be read; an INSERT that needs it fails until it is set again with ALTER TABLE ... ALTER COLUMN ... SET DEFAULT",
					"relation", tbl.QualifiedName(), "column", col.Name, "err", perr)
				col.DefaultExpr = catalog.UnreadableDefault(tbl.QualifiedName(), col.Name, ad.adbin)
			}
			if strings.HasPrefix(ad.adbin, "{") || nodes.IsOutOfLine(ad.adbin) {
				col.StoredExpr = ad.adbin
			}
			break
		}
	}
	return nil
}

// loadInheritanceFromHeap is root-0031's pg_inherits reload — the counterpart
// of syncTableToCatalogHeap's pg_inherits writes (base/<dbOid>/2611). Table
// inheritance used to live ONLY in memory (catalog.inheritanceChildren plus
// Table.InheritsParentOIDs, both populated exclusively by CREATE TABLE ...
// INHERITS), so a restart dropped every parent→child edge: the parent stopped
// scanning its children's rows, pg_inherits went empty, and the child
// name-collision recursion in ALTER TABLE ... RENAME COLUMN silently passed.
// Mirrors loadColumnDefaultsFromHeap's shape: a STANDALONE UNCONDITIONAL pass
// run AFTER every table-load pass (the M0114 catalog cache bypasses
// loadUserTablesFromHeap, so it cannot live inside it), scanning the main DB
// heap plus each registered user database's own heap.
func loadInheritanceFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadInheritanceFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadInheritanceFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadInheritanceFromHeapForDB scans base/<heapDBOid>/2611 and re-registers each
// live (inhrelid, inhparent) edge, restoring both halves of the in-memory state
// the DDL path maintains: the child's ordered InheritsParentOIDs (inhseqno order,
// which pg_dump re-emits as the INHERITS (...) list) and the catalog's
// parent→children registry. A missing/empty heap is a no-op; an edge whose child
// or parent no longer exists is skipped rather than failing startup, matching the
// other reload passes.
func loadInheritanceFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type inhRow struct {
		child  uint32
		parent uint32
		seqno  int32
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2611, Fork: storage.MainFork}
	cols := executor.PGInheritsColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_inherits",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return inhRow{
				child:  uint32(decoded[0].Int),
				parent: uint32(decoded[1].Int),
				seqno:  int32(decoded[2].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	// Group by child so the parents are restored in inhseqno order regardless of
	// the physical row order the seq-scan returns (a re-synced child's rows are
	// appended, so heap order is not declaration order).
	byChild := make(map[uint32][]inhRow, len(rows))
	for _, r := range rows {
		ih := r.(inhRow)
		if ih.child == 0 || ih.parent == 0 {
			continue
		}
		byChild[ih.child] = append(byChild[ih.child], ih)
	}
	for childOID, edges := range byChild {
		childTbl, _, ok := tableOfHeapRow(cat, childOID, heapDBOid)
		if !ok || childTbl == nil {
			nsDBOid := catalog.NamespaceDBOid(heapDBOid)
			if idx, ok := cat.LookupIndexByOID(childOID, nsDBOid); ok {
				if _, ok := cat.LookupIndexByOID(edges[0].parent, nsDBOid); ok {
					idx.PartitionParentOID = edges[0].parent
				}
			}
			continue // else dropped since the rows were written
		}
		sort.Slice(edges, func(i, j int) bool { return edges[i].seqno < edges[j].seqno })
		parents := make([]uint32, 0, len(edges))
		for _, e := range edges {
			parentTbl, _, pok := tableOfHeapRow(cat, e.parent, heapDBOid)
			if !pok {
				continue // parent dropped since the row was written
			}
			// A partition edge (the parent is partitioned): restore the
			// partition link instead of an inheritance one — the child's
			// PartitionParentOID and the parent's partition registry, as CREATE TABLE … PARTITION OF /
			// ATTACH PARTITION leave them. M0149-0061k.
			if parentTbl != nil && parentTbl.PartitionMethod != "" {
				childTbl.PartitionParentOID = e.parent
				cat.RegisterPartitionChild(e.parent, childOID)
				continue
			}
			parents = append(parents, e.parent)
			cat.RegisterInheritanceChild(e.parent, childOID)
		}
		if len(parents) > 0 {
			childTbl.InheritsParentOIDs = parents
		}
	}
	return nil
}

// loadForeignKeysFromHeap restores every table's FOREIGN KEY constraints from
// the pg_constraint heap (contype='f'), repopulating catalog.Table.ForeignKeys.
//
// R126. Before this, that field was the ONLY store — pg_constraint's FK rows
// are synthesised from it (catalog.go:7237) — and nothing rewrote it at
// startup, so every FK died at the first restart. That cost more than the
// planner's FK selectivity arm: runtime enforcement reads the same field
// (operators_fk.go:118, :170), so a post-restart orphan INSERT was silently
// ACCEPTED.
//
// Runs as a standalone unconditional pass AFTER loadInheritanceFromHeap, for
// that pass's reason plus one of its own: an FK is an EDGE between two tables,
// and the referenced table may be registered after the referencing one, so the
// resolution must happen once every table is in the catalog. It is deliberately
// not folded into loadUserTablesFromHeap, which the M0114 catalog cache
// bypasses (the cache stores no ForeignKeys, catalog_cache.go:67-90).
//
// The main pass reads DefaultDBOid, following loadColumnDefaultsFromHeap
// exactly rather than cat.DBOID() — see loadStatisticsFromHeap's comment for
// what reading cat.DBOID() here cost pg_statistic in practice. Note this pass
// and reloadUserDomainsFromHeap both scan relation 2606 but in DIFFERENT
// databases, by design: domain CHECK rows are pinned to DefaultDBOid + mirror
// (pgConstraintRel), FK rows route per-database with their table
// (pgConstraintTableRel).
func loadForeignKeysFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadForeignKeysFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadForeignKeysFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// fkAttnumsFromArrayText parses a decoded int2[] column ("{2,3}", "{}" or "")
// back into attnums. The decode side renders the ArrayType blob as canonical
// array text (codec.go's int2[] arm → decodeArrayValuePGStyled).
func fkAttnumsFromArrayText(s string) []int16 {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "{")
	s = strings.TrimSuffix(s, "}")
	if s == "" {
		return nil
	}
	var out []int16
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil
		}
		out = append(out, int16(n))
	}
	return out
}

// fkColumnNames maps 1-based attnums back to column names. goopg's FK store is
// name-keyed (catalog.ForeignKey.Columns / RefColumns) while pg_constraint
// stores attnums, so this is the inverse of the write side's resolution.
//
// Returns ok=false on any out-of-range attnum: a partially-resolved FK would
// be worse than an absent one, because keysCovering matches on names
// (joinrelsize.go:690) and a silently short Columns slice would change which
// joins the FK arm fires for.
func fkColumnNames(tbl *catalog.Table, attnums []int16) ([]string, bool) {
	out := make([]string, 0, len(attnums))
	for _, n := range attnums {
		if n < 1 || int(n) > len(tbl.Columns) {
			return nil, false
		}
		out = append(out, tbl.Columns[n-1].Name)
	}
	return out, true
}

func loadForeignKeysFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type fkRow struct {
		oid                      uint32
		name                     string
		conrelid, confrelid      uint32
		conkey, confkey, setCols []int16
		deferrable, deferred     bool
		enforced, validated      bool
		updAct, delAct, match    string
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}
	cols := executor.PGConstraintColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// Only foreign keys. Domain CHECK rows (contype='c') share this
			// heap and are restored by reloadUserDomainsFromHeap.
			if decoded[3].StringValue() != "f" {
				return nil, false, errSkipBuiltinRow
			}
			return fkRow{
				oid:        uint32(decoded[0].Int),
				name:       decoded[1].StringValue(),
				deferrable: decoded[4].BoolValue(),
				deferred:   decoded[5].BoolValue(),
				enforced:   decoded[6].BoolValue(),
				validated:  decoded[7].BoolValue(),
				conrelid:   uint32(decoded[8].Int),
				confrelid:  uint32(decoded[12].Int),
				updAct:     decoded[13].StringValue(),
				delAct:     decoded[14].StringValue(),
				match:      decoded[15].StringValue(),
				conkey:     fkAttnumsFromArrayText(decoded[20].StringValue()),
				confkey:    fkAttnumsFromArrayText(decoded[21].StringValue()),
				setCols:    fkAttnumsFromArrayText(decoded[25].StringValue()),
			}, false, nil
		})
	if err != nil {
		return err
	}

	byTable := make(map[uint32][]fkRow, len(rows))
	for _, r := range rows {
		fr := r.(fkRow)
		if fr.conrelid == 0 || fr.name == "" {
			continue
		}
		byTable[fr.conrelid] = append(byTable[fr.conrelid], fr)
	}
	for conrelid, frs := range byTable {
		tbl, _, ok := tableOfHeapRow(cat, conrelid, heapDBOid)
		if !ok || tbl == nil {
			continue // table dropped since the rows were written
		}
		// Rows are appended by the re-sync funnel, so restore in OID order to
		// keep the declaration order stable across restarts rather than
		// inheriting physical heap order.
		sort.Slice(frs, func(i, j int) bool { return frs[i].oid < frs[j].oid })
		fks := make([]catalog.ForeignKey, 0, len(frs))
		for _, fr := range frs {
			refTbl, _, rok := tableOfHeapRow(cat, fr.confrelid, heapDBOid)
			if !rok || refTbl == nil {
				// Referenced table is gone: drop the FK rather than restore it
				// dangling. fkParentRel matches the parent by NAME
				// (joinrelsize.go:760) and enforcement resolves it the same
				// way, so a dangling entry would be a live landmine.
				//
				// Every decline in this loop LOGS. This round exists because
				// an FK vanishing silently went unnoticed; a reload that drops
				// one FK of three must not look identical to a healthy one.
				slog.Warn("pg_constraint FK reload: referenced table missing, constraint dropped",
					"constraint", fr.name, "table", tbl.Name, "confrelid", fr.confrelid)
				continue
			}
			conkeyNames, cok := fkColumnNames(tbl, fr.conkey)
			if !cok {
				slog.Warn("pg_constraint FK reload: conkey attnum out of range, constraint dropped",
					"constraint", fr.name, "table", tbl.Name, "conkey", fr.conkey)
				continue
			}
			// An EMPTY confkey is meaningful, not missing: it is the stored
			// form of "use the parent's PK" (catalog.go:1665), preserved
			// verbatim by the writer.
			confkeyNames, rcok := fkColumnNames(refTbl, fr.confkey)
			if !rcok {
				slog.Warn("pg_constraint FK reload: confkey attnum out of range, constraint dropped",
					"constraint", fr.name, "reftable", refTbl.Name, "confkey", fr.confkey)
				continue
			}
			// Unlike conkey/confkey, an unresolvable confdelsetcols must NOT
			// silently degrade: dropping it would turn
			// `ON DELETE SET NULL (a)` into an unrestricted SET NULL over the
			// whole key — a behaviour change, not a lost estimate.
			setColNames, sok := fkColumnNames(tbl, fr.setCols)
			if !sok {
				slog.Warn("pg_constraint FK reload: confdelsetcols attnum out of range, constraint dropped "+
					"(restoring it would widen ON DELETE SET to the whole key)",
					"constraint", fr.name, "table", tbl.Name, "confdelsetcols", fr.setCols)
				continue
			}
			fks = append(fks, catalog.ForeignKey{
				Name:    fr.name,
				OID:     fr.oid,
				Columns: conkeyNames,
				// Resolved from confrelid (an OID) to the parent's CURRENT
				// name, deliberately rather than round-tripping a stored name:
				// a parent renamed between restarts comes back correct, where
				// the name-keyed in-memory store goes stale today.
				RefTable:          refTbl.Name,
				RefOID:            refTbl.OID,
				RefColumns:        confkeyNames,
				OnDelete:          catalog.FKActionFromChar(fr.delAct),
				OnUpdate:          catalog.FKActionFromChar(fr.updAct),
				OnDeleteSetCols:   setColNames,
				Deferrable:        fr.deferrable,
				InitiallyDeferred: fr.deferred,
				NotValid:          !fr.validated,
				MatchFull:         fr.match == "f",
				NotEnforced:       !fr.enforced,
			})
			// The startup OID advance walks tables only (open.go's
			// cat.AllTables loop), so a constraint OID living solely in 2606
			// would otherwise be re-issuable to a new object.
			if fr.oid >= catalog.FirstUserOID {
				cat.AdvanceNextOIDPast(fr.oid)
			}
		}
		// Assigned UNCONDITIONALLY: the heap is the truth. Guarding on
		// len(fks) > 0 would make the pass "restore if any", so a table whose
		// every FK failed to resolve would silently keep whatever was already
		// in the field. That is a no-op today (nothing populates ForeignKeys
		// before this pass — the M0114 cache stores none), but it would become
		// a stale-data bug the moment something did.
		tbl.ForeignKeys = fks
	}
	return nil
}

// loadCheckConstraintsFromHeap restores catalog.Table.CheckConstraints/
// NamedChecks (contype='c', conrelid<>0) from the pg_constraint HEAP written
// by writeCheckConstraintRow (M0143-0003b). Mirrors loadForeignKeysFromHeap's
// shape exactly — a CHECK constraint is edge-free (unlike an FK it names no
// other table), so the per-DB ordering has no correctness requirement here,
// but matching the sibling's structure keeps the two easy to read together.
func loadCheckConstraintsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadCheckConstraintsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadCheckConstraintsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadCheckConstraintsFromHeapForDB is loadCheckConstraintsFromHeap's per-DB
// body. See pgConstraintTableRel's routing note (sys_pg_constraint.go) for why
// a non-default-DB table's CHECK rows live ONLY in that database's own heap.
func loadCheckConstraintsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type checkRow struct {
		oid                   uint32
		name, expr            string
		conrelid              uint32
		isLocal, noInherit    bool
		inhCount              int
		notValid, notEnforced bool
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}
	cols := executor.PGConstraintColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// Only TABLE-level CHECK rows (conrelid<>0). Domain CHECK rows
			// (contype='c', conrelid=0, contypid=<domain OID>) share this
			// heap and are restored by reloadUserDomainsFromHeap.
			if decoded[3].StringValue() != "c" || decoded[8].Int == 0 {
				return nil, false, errSkipBuiltinRow
			}
			return checkRow{
				oid:      uint32(decoded[0].Int),
				name:     decoded[1].StringValue(),
				conrelid: uint32(decoded[8].Int),
				// notEnforced comes straight from conenforced. notValid can
				// only be recovered when the row IS enforced — an unenforced
				// row always reads convalidated=f regardless of the writer's
				// original NotValid bit (buildPGConstraintRowForTableCheck's
				// own `!NotValid && !NotEnforced` formula), and that
				// collapsed bit is harmless: NotValid is never consulted once
				// NotEnforced is true (see catalog.NamedCheckConstraint's own
				// doc comment).
				notEnforced: !decoded[6].BoolValue(),
				notValid:    decoded[6].BoolValue() && !decoded[7].BoolValue(),
				isLocal:     decoded[16].BoolValue(),
				inhCount:    int(decoded[17].Int),
				noInherit:   decoded[18].BoolValue(),
				expr:        decoded[27].StringValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}

	byTable := make(map[uint32][]checkRow, len(rows))
	for _, r := range rows {
		cr := r.(checkRow)
		if cr.conrelid == 0 || cr.name == "" {
			continue
		}
		byTable[cr.conrelid] = append(byTable[cr.conrelid], cr)
	}
	for conrelid, crs := range byTable {
		tbl, _, ok := tableOfHeapRow(cat, conrelid, heapDBOid)
		if !ok || tbl == nil {
			continue // table dropped since the rows were written
		}
		// Rows are appended by the re-sync funnel, so restore in OID order to
		// keep declaration order stable across restarts rather than
		// inheriting physical heap order (mirrors the FK loader).
		sort.Slice(crs, func(i, j int) bool { return crs[i].oid < crs[j].oid })
		checks := make([]string, 0, len(crs))
		named := make([]catalog.NamedCheckConstraint, 0, len(crs))
		for _, cr := range crs {
			stored := ""
			if strings.HasPrefix(cr.expr, "{") || nodes.IsOutOfLine(cr.expr) {
				stored, cr.expr = cr.expr, executor.StoredExprText(tbl, cr.expr)
			}
			checks = append(checks, cr.expr)
			named = append(named, catalog.NamedCheckConstraint{
				Name: cr.name, Expr: cr.expr, StoredExpr: stored, OID: cr.oid,
				NoInherit: cr.noInherit, IsLocal: cr.isLocal, InhCount: cr.inhCount,
				NotValid: cr.notValid, NotEnforced: cr.notEnforced,
			})
			if cr.oid >= catalog.FirstUserOID {
				cat.AdvanceNextOIDPast(cr.oid)
			}
		}
		// Assigned UNCONDITIONALLY, same rationale as the FK loader's own
		// tbl.ForeignKeys assignment above: the heap is the truth.
		tbl.CheckConstraints = checks
		tbl.NamedChecks = named
	}
	return nil
}

// loadNotNullConstraintsFromHeap restores catalog.Table.NotNullConstraints
// (contype='n', conrelid<>0) from the pg_constraint HEAP written by
// writeNotNullConstraintRow (M0143-0003d). Mirrors
// loadCheckConstraintsFromHeap's shape exactly. Column.NotNull itself (the
// attnotnull ENFORCEMENT bit) already reloads correctly via pg_attribute
// (loadUserTablesFromHeapForDB) — this pass restores only the named-
// constraint METADATA that drives pg_constraint's 'n' rows.
func loadNotNullConstraintsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadNotNullConstraintsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadNotNullConstraintsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadNotNullConstraintsFromHeapForDB is loadNotNullConstraintsFromHeap's
// per-DB body. See pgConstraintTableRel's routing note (sys_pg_constraint.go)
// for why a non-default-DB table's rows live ONLY in that database's own heap.
func loadNotNullConstraintsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type notNullRow struct {
		oid                uint32
		name               string
		conrelid           uint32
		conkey             []int16
		isLocal, noInherit bool
		inhCount           int
		notValid           bool
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}
	cols := executor.PGConstraintColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// Only TABLE-level NOT NULL rows (conrelid<>0). contype='n' has no
			// domain-level equivalent (NOT NULL is not a domain constraint
			// kind), so this predicate alone is sufficient — unlike the CHECK
			// loader, which also has to exclude contypid<>0 domain rows sharing
			// the same heap.
			if decoded[3].StringValue() != "n" || decoded[8].Int == 0 {
				return nil, false, errSkipBuiltinRow
			}
			return notNullRow{
				oid:      uint32(decoded[0].Int),
				name:     decoded[1].StringValue(),
				conrelid: uint32(decoded[8].Int),
				notValid: !decoded[7].BoolValue(),
				isLocal:  decoded[16].BoolValue(),
				inhCount: int(decoded[17].Int),
				noInherit: decoded[18].BoolValue(),
				conkey:    fkAttnumsFromArrayText(decoded[20].StringValue()),
			}, false, nil
		})
	if err != nil {
		return err
	}

	byTable := make(map[uint32][]notNullRow, len(rows))
	for _, r := range rows {
		nr := r.(notNullRow)
		if nr.conrelid == 0 || nr.name == "" {
			continue
		}
		byTable[nr.conrelid] = append(byTable[nr.conrelid], nr)
	}
	for conrelid, nrs := range byTable {
		tbl, _, ok := tableOfHeapRow(cat, conrelid, heapDBOid)
		if !ok || tbl == nil {
			continue // table dropped since the rows were written
		}
		// Rows are appended by the re-sync funnel, so restore in OID order to
		// keep declaration order stable across restarts rather than
		// inheriting physical heap order (mirrors the FK/CHECK loaders).
		sort.Slice(nrs, func(i, j int) bool { return nrs[i].oid < nrs[j].oid })
		named := make([]catalog.NamedNotNullConstraint, 0, len(nrs))
		for _, nr := range nrs {
			colNames, cok := fkColumnNames(tbl, nr.conkey)
			if !cok || len(colNames) != 1 {
				slog.Warn("pg_constraint NOT NULL reload: conkey attnum out of range, constraint dropped",
					"constraint", nr.name, "table", tbl.Name, "conkey", nr.conkey)
				continue
			}
			named = append(named, catalog.NamedNotNullConstraint{
				Name: nr.name, ColName: colNames[0], OID: nr.oid,
				NoInherit: nr.noInherit, NotValid: nr.notValid,
				IsLocal: nr.isLocal, InhCount: nr.inhCount,
			})
			if nr.oid >= catalog.FirstUserOID {
				cat.AdvanceNextOIDPast(nr.oid)
			}
		}
		// Assigned UNCONDITIONALLY, same rationale as the FK/CHECK loaders'
		// own assignments above: the heap is the truth.
		tbl.NotNullConstraints = named
	}
	return nil
}

// loadUniqueConstraintsFromHeap restores catalog.Index.IsConstraint (and
// Deferrable/InitiallyDeferred) for UNIQUE (non-PRIMARY-KEY) constraint-backed
// indexes from the pg_constraint HEAP written by writeUniqueConstraintRow
// (M0143-0003c). Mirrors loadCheckConstraintsFromHeap/
// loadNotNullConstraintsFromHeap's shape, but the constraint object here IS
// the index (linked via conindid), not a separate Table-owned list — so this
// loader mutates catalog.Index in place rather than assigning a Table field.
// For a PRIMARY KEY, which goopg knows by indisprimary, it restores whether the
// key is deferrable.
func loadUniqueConstraintsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadUniqueConstraintsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadUniqueConstraintsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadUniqueConstraintsFromHeapForDB is loadUniqueConstraintsFromHeap's
// per-DB body. See pgConstraintTableRel's routing note (sys_pg_constraint.go)
// for why a non-default-DB table's rows live ONLY in that database's own heap.
func loadUniqueConstraintsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type uniqueRow struct {
		conindid             uint32
		primary              bool
		deferrable, deferred bool
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}
	cols := executor.PGConstraintColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// Only contype='u' and 'p' rows with a real conindid — the field this
			// loader exists to restore. writeUniqueConstraintRow always sets
			// it; a zero would mean a malformed/foreign row.
			contype := decoded[3].StringValue()
			if contype != "u" && contype != "p" || decoded[10].Int == 0 {
				return nil, false, errSkipBuiltinRow
			}
			return uniqueRow{
				conindid:   uint32(decoded[10].Int),
				primary:    contype == "p",
				deferrable: decoded[4].BoolValue(),
				deferred:   decoded[5].BoolValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		ur := r.(uniqueRow)
		idx, ok := cat.LookupIndexByOID(ur.conindid, heapDBOid)
		if !ok || idx == nil {
			// Fall back to a cross-database scan — same defensive posture as
			// the CHECK/NOT NULL/FK loaders' LookupTableByOIDAllDBs, for the
			// same reason: heapDBOid is where the ROW lives, not necessarily
			// the namespace the index itself ended up registered under.
			idx, _, ok = cat.LookupIndexByOIDAllDBs(ur.conindid)
			if !ok || idx == nil {
				continue // index dropped since the row was written
			}
		}
		idx.IsConstraint = idx.IsConstraint || !ur.primary
		idx.Deferrable = ur.deferrable
		idx.InitiallyDeferred = ur.deferred
	}
	return nil
}

// loadExclusionConstraintsFromHeap restores catalog.Index.IsExclusion (and
// ExclusionOp/Deferrable/InitiallyDeferred) from durable pg_constraint
// contype='x' heap rows (M0143-0003e). Sibling of
// loadUniqueConstraintsFromHeap — same conindid-keyed shape, mirroring
// idx.IsConstraint's restoration with idx.IsExclusion. Before this,
// catalog.Index.IsExclusion had no reload path at all, so every EXCLUDE
// constraint (btree-equality or GiST-stub) silently reverted to looking like
// a bare/no-op index after a restart — losing not just pg_constraint/pg_dump
// visibility but runtime ENFORCEMENT (checkExclusionConstraint and
// deferred_exclusion.go both gate on idx.IsExclusion).
func loadExclusionConstraintsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadExclusionConstraintsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadExclusionConstraintsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadExclusionConstraintsFromHeapForDB is loadExclusionConstraintsFromHeap's
// per-DB body. See pgConstraintTableRel's routing note (sys_pg_constraint.go)
// for why a non-default-DB table's rows live ONLY in that database's own heap.
func loadExclusionConstraintsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type exclRow struct {
		conindid             uint32
		exclusionOp          string
		deferrable, deferred bool
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2606, Fork: storage.MainFork}
	cols := executor.PGConstraintColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// Only contype='x' rows with a real conindid — the field this
			// loader exists to restore. writeExclusionConstraintRow always
			// sets it; a zero would mean a malformed/foreign row.
			if decoded[3].StringValue() != "x" || decoded[10].Int == 0 {
				return nil, false, errSkipBuiltinRow
			}
			return exclRow{
				conindid:    uint32(decoded[10].Int),
				exclusionOp: decoded[27].StringValue(),
				deferrable:  decoded[4].BoolValue(),
				deferred:    decoded[5].BoolValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		er := r.(exclRow)
		idx, ok := cat.LookupIndexByOID(er.conindid, heapDBOid)
		if !ok || idx == nil {
			// Fall back to a cross-database scan — same defensive posture as
			// loadUniqueConstraintsFromHeapForDB's identical fallback.
			idx, _, ok = cat.LookupIndexByOIDAllDBs(er.conindid)
			if !ok || idx == nil {
				continue // index dropped since the row was written
			}
		}
		idx.IsExclusion = true
		idx.ExclusionOp = er.exclusionOp
		idx.Deferrable = er.deferrable
		idx.InitiallyDeferred = er.deferred
	}
	return nil
}

// rebuildAttrdefExpr turns a stored pg_attrdef.adbin back into a goopg
// default-expression AST. M0123-S2 (sub-slice 2): adbin now comes in two forms,
// discriminated by the first byte — a canonical PG18 pg_node_tree always opens
// with '{' (nodeToString's WRITE_NODE_TYPE brace), whereas goopg's legacy SQL
// text never does (a bare expression like `40 + 2` / `upper('x')` / `'{}'::jsonb`
// starts with a digit, letter, quote, or sign, never '{'). Canonical bytes are
// read by pgnodes.Read → Rebuild (the reload-time inverse of ResolveForColumn);
// SQL text keeps going through parser.ParseExpr. A malformed value in either form
// returns an error so the caller degrades that one column to a NULL default
// rather than failing startup, matching the pre-canonical behavior.
// parseUnquotedDefault reads the call of a function in a schema whose name needs
// quotes, which older versions wrote without them. It returns nil if text is
// something else.
func parseUnquotedDefault(cat *catalog.InMemory, text string, dbOid uint32) parser.Expr {
	open := strings.IndexByte(text, '(')
	if open < 0 {
		return nil
	}
	for schema := range cat.UserSchemasInDB(dbOid) {
		name, ok := strings.CutPrefix(text[:open], schema+".")
		if !ok {
			continue
		}
		if expr, err := parser.ParseExpr(catalog.QualifiedNameSQL(schema, name) + text[open:]); err == nil {
			return expr
		}
	}
	return nil
}

func rebuildAttrdefExpr(adbin string) (parser.Expr, error) {
	if len(adbin) > 0 && adbin[0] == '{' {
		node, err := nodes.Read(adbin)
		if err != nil {
			return nil, err
		}
		return nodes.Rebuild(node)
	}
	return parser.ParseExpr(adbin)
}

// rebuildViewFromEvAction turns a stored pg_rewrite.ev_action back into a goopg
// view-definition AST. M0123-S3 sub-slice 2c: ev_action now comes in two forms,
// discriminated by the leading "(" — a canonical PG18 rule action is a List of
// query trees, so nodeToString(list) always opens "({QUERY ...})", whereas
// goopg's legacy SQL-text fallback is a SELECT statement that never starts with
// "(" (a parenthesized subquery view like "(SELECT ...)" is not in the
// single-base-relation subset the canonical writer accepts, so it always took
// the SQL-text path and never produced a leading "("). Canonical bytes are read
// by pgnodes.ReadRuleAction → RebuildViewQuery (the reload-time inverse of
// ResolveViewQuery); SQL text keeps going through parser.Parse. canonical
// reports which form was decoded so the caller can restore RuleIsCanonical. A
// malformed value in either form is an error of that one view, which must not
// fail startup.
func rebuildViewFromEvAction(evAction string, relation func(oid uint32) *catalog.Table) (sel *parser.SelectStmt, canonical bool, err error) {
	if strings.HasPrefix(evAction, "({") {
		nlist, err := nodes.ReadRuleAction(evAction)
		if err != nil {
			return nil, false, err
		}
		if len(nlist) != 1 {
			return nil, false, fmt.Errorf("%d queries", len(nlist))
		}
		q, qok := nlist[0].(*nodes.Query)
		if !qok {
			return nil, false, fmt.Errorf("not a query")
		}
		// The names in the tree are those of the time the view was made, and
		// the aliases; the relation and the columns have their numbers.
		var base *catalog.Table
		if len(q.Rtable) == 1 && relation != nil {
			if rte, ok := q.Rtable[0].(*nodes.RangeTblEntry); ok {
				if base = relation(rte.Relid); base != nil {
					names := make([]string, len(base.Columns))
					for i, c := range base.Columns {
						names[i] = c.Name
					}
					rte.Eref = &nodes.Alias{Aliasname: base.Name, Colnames: names}
				}
			}
		}
		s, err := nodes.RebuildViewQuery(q)
		if err != nil {
			return nil, false, err
		}
		if base != nil {
			for _, rv := range []*parser.RangeVar{&s.From[0], &s.FromExprs[0].Base} {
				rv.Schema, rv.Alias = catalog.StoredName(base.OID), rv.Name
			}
		}
		return s, true, nil
	}
	text, marked := parser.ReadViewQuery(evAction)
	stmts, perr := parser.Parse(text)
	if perr != nil {
		return nil, false, perr
	}
	if len(stmts) != 1 {
		return nil, false, fmt.Errorf("%d statements", len(stmts))
	}
	s, sok := stmts[0].(*parser.SelectStmt)
	if !sok {
		return nil, false, fmt.Errorf("not a query")
	}
	if !marked {
		parser.KeepOldJoinOrder(s)
	}
	return s, false, nil
}

// statExtRegistryRecovery is the catalog-side surface the pg_statistic_ext
// reload needs. *catalog.InMemory satisfies it.
type statExtRegistryRecovery interface {
	RegisterStatisticsDuringRecovery(schema, name string, oid, tableOID, ownerOID uint32, kinds, columns, exprs []string, hasExpr bool)
	SetStatisticsTarget(name string, target *int) bool
	LookupTableByOIDAllDBs(oid uint32) (*catalog.Table, uint32, bool)
	SchemaNameForOID(oid uint32) string
}

// statCharToKind is the reload inverse of executor.statKindToChar: PG's
// stxkind chars → goopg's kind strings. 'e' (expressions) is handled via the
// stxexprs column, not as a goopg kind.
var statCharToKind = map[byte]string{
	'd': "ndistinct",
	'f': "dependencies",
	'm': "mcv",
}

// loadStatisticsExtFromHeap is B5 Bstat's pg_statistic_ext reload — the generic
// heap-scan replacement for the retired replayStatisticsDDLRecords WAL scan
// (RecordKindCreateStatistics 95 / DropStatistics 96 / AlterStatistics 97-99).
// Extended-statistics objects now journal as real pg_statistic_ext HEAP rows
// (base/<dbOid>/3381) written by syncStatisticExtRow; this pass re-registers
// them into the statisticsObjs registry (the query path). Must run AFTER every
// loadUserTablesFromHeap pass so each object's owning table (stxrelid) is
// registered — stxkeys attnums decode back to column names via it.
func loadStatisticsExtFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadStatisticsExtFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadStatisticsExtFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadStatisticsExtFromHeapForDB scans base/<heapDBOid>/3381 and re-registers
// each live pg_statistic_ext row. A missing/empty heap is a no-op.
func loadStatisticsExtFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	var reg statExtRegistryRecovery = cat
	type stxRow struct {
		oid, relid, nsOID, owner uint32
		name                     string
		attnums                  []int16
		target                   *int
		kindChars                []byte
		exprs                    []string
		stored                   string
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3381, Fork: storage.MainFork}
	cols := executor.PGStatisticExtColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_statistic_ext",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			r := stxRow{
				oid:   uint32(decoded[0].Int),
				relid: uint32(decoded[1].Int),
				name:  decoded[2].StringValue(),
				nsOID: uint32(decoded[3].Int),
				owner: uint32(decoded[4].Int),
			}
			r.attnums = parsePGVectorInt16Payload([]byte(decoded[5].StringValue()))
			if !decoded[6].IsNull() {
				v := int(int16(decoded[6].Int))
				if v >= 0 {
					r.target = &v
				}
			}
			r.kindChars = parsePGCharArrayPayload([]byte(decoded[7].StringValue()))
			if lit := decoded[8].StringValue(); lit != "" {
				if strings.HasPrefix(lit, "({") {
					r.stored = lit
				} else {
					r.exprs = executor.ParseTextArrayLiteral(lit)
				}
			}
			return r, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		r := raw.(stxRow)
		if r.oid == 0 || r.name == "" {
			continue
		}
		schema := reg.SchemaNameForOID(r.nsOID)
		if schema == "" {
			schema = "public"
		}
		// stxkeys attnums → simple-column names, via the owning table.
		var columns []string
		if tbl, _, ok := reg.LookupTableByOIDAllDBs(r.relid); ok && tbl != nil {
			for _, an := range r.attnums {
				for i := range tbl.Columns {
					if tbl.Columns[i].Ordinal+1 == int(an) {
						columns = append(columns, tbl.Columns[i].Name)
						break
					}
				}
			}
			if r.stored != "" {
				var err error
				if r.exprs, err = executor.StatisticsExprTexts(tbl, r.stored); err != nil {
					slog.Warn("expressions of a statistics object cannot be read", "statistics", r.name, "err", err)
				}
			}
		}
		// stxkind chars → goopg kind strings ('e' is not a goopg kind).
		var kinds []string
		for _, ch := range r.kindChars {
			if k, ok := statCharToKind[ch]; ok {
				kinds = append(kinds, k)
			}
		}
		hasExpr := len(r.exprs) > 0 || r.stored != ""
		reg.RegisterStatisticsDuringRecovery(schema, r.name, r.oid, r.relid, r.owner, kinds, columns, r.exprs, hasExpr)
		if r.stored != "" {
			for _, st := range cat.StatisticsObjectsForTable(r.relid) {
				if st.OID == r.oid {
					st.StoredExprs = r.stored
				}
			}
		}
		if r.target != nil {
			qName := schema + "." + r.name
			reg.SetStatisticsTarget(qName, r.target)
		}
	}
	return nil
}

// parsePGVectorInt16Payload decodes the ArrayType body (post-varlena-header, as
// returned by the tuple decoder's varlena default arm) of an int2vector written
// by executor.pgInt2VectorBytes back to its int16 elements. Body layout:
// ndim(4) dataoffset(4) elemtype(4) dim(4) lbound(4) elem(2)... ; ndim==0 (the
// empty ArrayType) yields no elements.
func parsePGVectorInt16Payload(b []byte) []int16 {
	if len(b) < 12 || binary.LittleEndian.Uint32(b[0:4]) == 0 || len(b) < 20 {
		return nil
	}
	count := int(binary.LittleEndian.Uint32(b[12:16]))
	out := make([]int16, 0, count)
	for i, off := 0, 20; i < count && off+2 <= len(b); i, off = i+1, off+2 {
		out = append(out, int16(binary.LittleEndian.Uint16(b[off:off+2])))
	}
	return out
}

// parsePGCharArrayPayload decodes the ArrayType body of a char[] written by
// executor.pgCharArrayBytes back to its 1-byte elements. Same header as
// parsePGVectorInt16Payload but 1-byte contiguous elements.
func parsePGCharArrayPayload(b []byte) []byte {
	if len(b) < 12 || binary.LittleEndian.Uint32(b[0:4]) == 0 || len(b) < 20 {
		return nil
	}
	count := int(binary.LittleEndian.Uint32(b[12:16]))
	if 20+count > len(b) {
		count = len(b) - 20
	}
	if count <= 0 {
		return nil
	}
	return append([]byte(nil), b[20:20+count]...)
}

// loadViewsFromHeap is B5 Slice C's pg_rewrite reload — the generic heap-scan
// replacement for the retired replayMatViewRecords / replayViewRecords WAL scans
// (RecordKindCreateMatView 102 / RecordKindCreateView 103). A user view /
// materialized view's defining SELECT now journals as a real pg_rewrite _RETURN
// rule heap row (base/<dbOid>/2618, ev_action = the query as SQL text) written by
// writeViewRewriteRow; this pass re-parses ev_action to rebuild the view AST.
// Must run AFTER every loadUserTablesFromHeap pass (the owning relation, keyed by
// ev_class, must already be registered with its relkind).
//
// Only user rules (ev_class >= FirstUserOID) are processed: the six bootstrap
// replication-view _RETURN rules (ev_class 12231..12266, pinned to upstream
// by M0131-S8a — see system_view_oid_pins.go) carry canonical
// nodeToString ev_action blobs that are NOT re-parsable SQL and whose views are
// nailed relcache entries, so they are skipped by the OID filter.
//
// matview IsPopulated is restored from pg_class.relispopulated during
// loadUserTablesFromHeap (02e item A), which runs before this pass, so this pass
// only rebuilds the query AST and must NOT touch tbl.IsPopulated.
func loadViewsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := loadViewsFromHeapForDB(mgr, cat, clog, catalog.DefaultDBOid); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadViewsFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// loadViewsFromHeapForDB scans base/<heapDBOid>/2618 and rebuilds the view AST
// for each user _RETURN rule. A missing/empty heap is a no-op; a query that no
// longer re-parses degrades that one view to its pre-record state (a plain
// relkind-tagged relation with View=nil), never failing startup.
func loadViewsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	type rewriteRow struct {
		rulename string
		evClass  uint32
		evAction string
		rule     catalog.RuleInfo
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2618, Fork: storage.MainFork}
	cols := executor.PGRewriteColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_rewrite",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return rewriteRow{
				rulename: decoded[1].StringValue(),
				evClass:  uint32(decoded[2].Int),
				evAction: decoded[7].StringValue(),
				rule:     ruleOfRow(decoded),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		r := raw.(rewriteRow)
		if r.evClass < catalog.FirstUserOID || r.evAction == "" {
			continue
		}
		tbl, _, ok := tableOfHeapRow(cat, r.evClass, heapDBOid)
		if !ok || tbl == nil {
			continue // view dropped since the row was written
		}
		if r.rulename != "_RETURN" {
			tbl.Rules = append(tbl.Rules, r.rule)
			continue
		}
		sel, canonical, err := rebuildViewFromEvAction(r.evAction, func(oid uint32) *catalog.Table {
			t, _, _ := tableOfHeapRow(cat, oid, heapDBOid)
			return t
		})
		if err != nil {
			slog.Warn("the query of a view cannot be read; the view cannot be used", "view", tbl.QualifiedName(), "err", err)
			tbl.UnreadableRule = err.Error()
			continue
		}
		tbl.View = sel
		tbl.ViewDef, _ = parser.ReadViewQuery(r.evAction)
		if canonical {
			if text, query, ok := executor.ViewQueryText(sel); ok {
				tbl.ViewDef, tbl.View = text, query
			}
		}
		// M0123-S3 sub-slice 2c: a canonical ev_action restores relhasrules=true so
		// a re-emitted pg_class row (post-restart ALTER re-sync) stays consistent
		// with the row the standby already replayed at CREATE VIEW time.
		tbl.RuleIsCanonical = canonical
		// 02e item A: matview IsPopulated is now restored from
		// pg_class.relispopulated during loadUserTablesFromHeap (which runs
		// before this pass), so DO NOT clobber it here. The previous
		// unconditional `tbl.IsPopulated = true` lost a WITH NO DATA matview's
		// unpopulated state across restart.
	}
	return nil
}

// ruleOfRow is a pg_rewrite row as a rule that is not the query of a view.
func ruleOfRow(d executor.Row) catalog.RuleInfo {
	r := catalog.RuleInfo{OID: uint32(d[0].Int), Name: d[1].StringValue(), Event: catalog.RuleEvent(d[3].StringValue()),
		Instead: d[5].BoolValue(), Qual: d[6].StringValue(), Action: d[7].StringValue()}
	if enabled := d[4].StringValue(); enabled != "" {
		r.Enabled = enabled[0]
	}
	r.Tree = strings.HasPrefix(r.Action, "({") || nodes.IsOutOfLine(r.Action)
	if !r.Tree {
		if r.Qual == "<>" {
			r.Qual = ""
		}
		if r.Action == "<>" {
			r.Action = ""
		}
	}
	return r
}

// reloadUserTablespacesFromHeap is B4.1e's pg_tablespace reload — the generic
// heap-scan replacement for the retired replayTablespaceDDLRecords scanner
// (RecordKinds 124/125). pg_tablespace is a SHARED catalog (global/1213), so
// the scan targets DBOid=0. Live rows with oid >= FirstUserOID are the user
// in-place tablespaces; the two bootstrap rows (pg_default/pg_global) are
// surfaced separately by catalog.tablespaceVirtualRows and skipped by the OID
// filter. The registry's owner/location fields are never read (the virtual
// view hardcodes spcowner=10), so they are re-registered empty. Dropped
// tablespaces carry xmax and the liveness filter skips them.
func reloadUserTablespacesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	type tsRow struct {
		oid  uint32
		name string
	}
	rel := storage.RelFileNode{DBOid: 0, RelOid: 1213, Fork: storage.MainFork}
	cols := executor.PGTablespaceColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_tablespace",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return tsRow{oid: uint32(decoded[0].Int), name: decoded[1].StringValue()}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		ts := r.(tsRow)
		if ts.oid < catalog.FirstUserOID || ts.name == "" {
			continue
		}
		cat.RegisterTablespaceDuringRecovery(ts.name, "", "", ts.oid)
	}
	return nil
}

// reloadDatabasesFromHeap is B4.6 Stage 3's pg_database reload — the generic
// heap-scan replacement for the retired replayDatabaseDDLRecords (RecordKinds
// 18/19). pg_database is SHARED (global/1262). It re-registers every runtime
// (user-created) database with its persisted OID + owner (datdba) via
// RegisterDatabaseDuringRecovery; the three bootstrap databases (postgres,
// template1, template0; OIDs < FirstUserOID) are hardcoded in the registry at
// construction and are skipped here. Reading through the buffer pool (Stage 1's
// XLOG_HEAP_INSERT on 1262 is redo'd before this runs) makes the post-crash
// reload see the row regardless of file-flush timing — the same crash-consistent
// path B4.1-B4.5 use. Dropped databases carry xmax and are skipped by the
// liveness filter.
func reloadDatabasesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	return reloadDatabasesFromHeapMode(mgr, cat, clog, false)
}

// reloadDatabasesFromHeapMode is reloadDatabasesFromHeap; with replay set it is
// a running standby's refresh after a replayed pg_database change
// (M0149-0032f): only committed rows count, databases the primary created are
// registered, and a registered user database whose row is gone (a replayed
// DROP DATABASE) is unregistered.
func reloadDatabasesFromHeapMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, replay bool) error {
	if cat == nil {
		return nil
	}
	type dbRow struct {
		oid       uint32
		name      string
		owner     uint32
		connLimit int32
		spc       uint32
	}
	if !replay {
		// A fresh start rebuilds MyDatabaseTableSpace for every database
		// from pg_database.dattablespace below. M0149-0030a.
		storage.ResetDatabaseTablespaces()
	}
	rel := storage.RelFileNode{DBOid: 0, RelOid: catalog.PgDatabaseRelationOID, Fork: storage.MainFork}
	cols := catalog.PgDatabaseColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_database",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return dbRow{
				oid:       uint32(d[0].Int),
				name:      d[1].StringValue(),
				owner:     uint32(d[2].Int),
				connLimit: int32(d[catalog.PgDatabaseDatConnLimitOrdinal].Int),
				spc:       uint32(d[catalog.PgDatabaseDatTablespaceOrdinal].Int),
			}, replay, nil
		})
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, r := range rows {
		db := r.(dbRow)
		if db.oid < catalog.FirstUserOID || db.name == "" {
			continue // bootstrap databases are registered at construction
		}
		live[db.name] = true
		cat.RegisterDatabaseDuringRecovery(db.name, db.owner, db.oid)
		storage.SetDatabaseTablespace(db.oid, db.spc)
		// M0122-0006: restore datconnlimit from the heap row so a
		// restart preserves the value set by UPDATE pg_database SET
		// datconnlimit.
		cat.SetDatabaseConnLimit(db.name, db.connLimit)
	}
	if replay {
		for _, name := range cat.ListDatabases() {
			if oid := cat.DatabaseOid(name); oid >= catalog.FirstUserOID && !live[name] {
				storage.SetDatabaseTablespace(oid, 0)
				cat.UnregisterDatabaseDuringRecovery(name)
			}
		}
	}
	return nil
}

// reloadDatabaseACLsFromHeap restores the in-memory ACL projection for the
// shared pg_database.datacl column. The database registry must already exist
// and roles must already be loaded, because aclitem stores role OIDs while the
// catalog ACL store is keyed by role name. M0122-0008a.
func reloadDatabaseACLsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	type aclRow struct {
		oid uint32
		acl []byte
		set bool
	}
	rel := storage.RelFileNode{DBOid: 0, RelOid: catalog.PgDatabaseRelationOID, Fork: storage.MainFork}
	cols := catalog.PgDatabaseColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_database datacl",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			v := d[len(d)-1]
			if v.IsNull() {
				return aclRow{oid: uint32(d[0].Int)}, false, nil
			}
			return aclRow{oid: uint32(d[0].Int), acl: append([]byte(nil), v.BytesValue()...), set: true}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		r := raw.(aclRow)
		if !r.set {
			continue
		}
		items, derr := executor.DecodeACLItems(r.acl)
		if derr != nil {
			return fmt.Errorf("pg_database datacl for oid %d: %w", r.oid, derr)
		}
		// The store has the oid every runtime reader resolves; the heap row
		// has the pg_database oid (template1: 2 vs 1).
		cat.SetObjectACL(catalog.ACLKey{OID: catalog.NamespaceOidForPgDatabaseRow(r.oid)}, items)
	}
	return nil
}

// reloadRolesFromAuthidHeap is B4.5's pg_authid reload — the generic heap-scan
// replacement for the retired LoadRolesFromAuthidHeap (raw os.ReadFile) +
// replayRoleDDLRecords (WAL-tail scanner, RecordKinds 67/68/72). pg_authid is
// SHARED (global/1260). It re-registers user roles with their persisted OID +
// attributes and records the bootstrap superuser's verifier in the attrs
// sidecar (SetRoleAttrs special-cases "postgres" so cmd/goopg seeds the auth
// UserStore); predefined pg_* roles stay heap-only (never registry roles),
// exactly as LoadRolesFromAuthidHeap did. Reading through the buffer pool (not
// the raw file) means a post-crash reload sees the redo'd page regardless of
// when the file itself is flushed — the same crash-consistent path B4.1–B4.4
// use. Dropped/renamed old rows carry xmax and are skipped by the liveness
// filter.
func reloadRolesFromAuthidHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	type authRow struct {
		oid     uint32
		rolname string
		attrs   catalog.RoleAttrs
	}
	rel := storage.RelFileNode{DBOid: 0, RelOid: 1260, Fork: storage.MainFork}
	cols := executor.PGAuthidColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_authid",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			attrs := catalog.RoleAttrs{
				Superuser:   d[2].BoolValue(),
				Inherit:     d[3].BoolValue(), // rolinherit — M0134-0162
				CreateRole:  d[4].BoolValue(),
				CreateDB:    d[5].BoolValue(),
				CanLogin:    d[6].BoolValue(),
				Replication: d[7].BoolValue(),
				BypassRLS:   d[8].BoolValue(),
				ConnLimit:   -1,
			}
			if !d[9].IsNull() {
				attrs.ConnLimit = int32(d[9].Int)
			}
			if !d[10].IsNull() {
				if pw := d[10].StringValue(); pw != "" {
					switch {
					case strings.HasPrefix(pw, "SCRAM-SHA-256$"):
						attrs.CredType = 3
					case len(pw) == 35 && strings.HasPrefix(pw, "md5"):
						attrs.CredType = 2
					default:
						attrs.CredType = 1
					}
					attrs.Secret = pw
				}
			}
			if !d[11].IsNull() {
				attrs.ValidUntil = executor.FormatValidUntilText(d[11].TimeValue())
			}
			return authRow{oid: uint32(d[0].Int), rolname: d[1].StringValue(), attrs: attrs}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		a := r.(authRow)
		if a.rolname == "" {
			continue
		}
		lower := strings.ToLower(a.rolname)
		switch {
		case a.oid == 10 || lower == "postgres":
			cat.SetRoleAttrs("postgres", a.attrs)
		case strings.HasPrefix(lower, "pg_"):
			// predefined — heap-only, not a registry role
		default:
			cat.RegisterRoleWithOID(lower, a.oid)
			cat.SetRoleAttrs(lower, a.attrs)
		}
	}
	return nil
}

// reloadDbRoleSettingsFromHeap is B4.2's pg_db_role_setting reload — the
// generic heap-scan replacement for the retired replayDatabaseConfigRecords +
// replayRoleConfigRecords scanners (RecordKinds 73-78). pg_db_role_setting is
// SHARED (global/2964). Each live row's setconfig text[] is split back into
// "name=value" entries and re-applied to the dbRoleSettings/roleSettings
// registries via the idempotent SetDatabaseConfig (setrole==0) / SetRoleConfig
// (setrole!=0). Dropped rows (RESET ALL) carry xmax and are skipped by the
// liveness filter.
func reloadDbRoleSettingsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	type cfgRow struct {
		setDatabase uint32
		setRole     uint32
		entries     []string
	}
	rel := storage.RelFileNode{DBOid: 0, RelOid: 2964, Fork: storage.MainFork}
	cols := executor.PGDbRoleSettingColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_db_role_setting",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return cfgRow{
				setDatabase: uint32(decoded[0].Int),
				setRole:     uint32(decoded[1].Int),
				entries:     executor.ParseTextArrayLiteral(decoded[2].StringValue()),
			}, false, nil
		})
	if err != nil {
		return err
	}
	// A database created by CREATE DATABASE can own oid 16384 itself; its
	// rows are then its own, not the legacy postgres placeholder's
	// (databases reload before this, open.go). M0122-0008a.
	_, legacyOwned := cat.DatabaseNameByDisplayOID(catalog.FirstUserOID)
	for _, r := range rows {
		c := r.(cfgRow)
		for _, entry := range c.entries {
			eq := strings.IndexByte(entry, '=')
			if eq < 0 {
				continue
			}
			name, value := entry[:eq], entry[eq+1:]
			setDatabase := c.setDatabase
			if setDatabase == catalog.FirstUserOID && !legacyOwned {
				// Before M0149-0001a1 S2 the postgres database's settings were
				// keyed by the legacy 16384 display placeholder (ALTER DATABASE /
				// ALTER ROLE ... IN DATABASE only ever wrote the live postgres
				// database). Fold them into PostgresDBOid; the next write of the
				// key deletes the legacy heap row (SyncDbRoleSettingRow).
				setDatabase = catalog.PostgresDBOid
			}
			// The (0, 0) row is ALTER ROLE ALL SET: a cluster-wide role
			// setting, which the registry keeps as role 0 / database 0
			// (role_ddl.go). Only a database row (setdatabase != 0,
			// setrole = 0) is ALTER DATABASE's. M0122-0008a.
			if c.setRole == 0 && setDatabase != 0 {
				cat.SetDatabaseConfig(setDatabase, name, value)
			} else {
				cat.SetRoleConfig(c.setRole, setDatabase, name, value)
			}
		}
	}
	return nil
}

// reloadSubscriptionsFromHeap is B4.4's pg_subscription reload — the generic
// heap-scan replacement for the retired replayPubSubDDLRecords scanner
// (RecordKinds 53/54/55; the publication kinds were already retired in B3.3).
// pg_subscription is SHARED (global/6100). Each live row's 8 goopg-tracked
// columns rebuild a catalog.Subscription (the other 10 PG columns are
// registry-irrelevant defaults); dropped rows carry xmax and are skipped.
func reloadSubscriptionsFromHeap(mgr *storage.Manager, pubsub *catalog.PubSub, clog *transam.CLog) error {
	rel := storage.RelFileNode{DBOid: 0, RelOid: 6100, Fork: storage.MainFork}
	cols := executor.PGSubscriptionColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_subscription",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return &catalog.Subscription{
				OID:          uint32(decoded[0].Int),
				DBOid:        uint32(decoded[1].Int),
				Name:         decoded[3].StringValue(),
				Owner:        uint32(decoded[4].Int),
				Enabled:      decoded[5].BoolValue(),
				Binary:       decoded[6].BoolValue(),
				RunAsOwner:   decoded[11].BoolValue(),
				// subpasswordrequired (M0149-0116).
				PasswordNotRequired: !decoded[10].BoolValue(),
				DisableOnErr: decoded[9].BoolValue(), // subdisableonerr (M0149-0071a)
				SkipLSN:      uint64(decoded[2].Int), // subskiplsn (M0149-0071b)
				Conninfo:     decoded[13].StringValue(),
				SlotName:     decoded[14].StringValue(),
				Publications: executor.ParseTextArrayLiteral(decoded[16].StringValue()),
				Origin:       reloadSubOrigin(decoded),
				Streaming:    decoded[7].StringValue(),
				SyncCommit:   decoded[15].StringValue(), // subsynccommit
				// subtwophasestate (M0149-0068b).
				TwoPhaseState: decoded[8].StringValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		pubsub.CreateSubscriptionDuringRecovery(r.(*catalog.Subscription))
	}
	return nil
}

// reloadRoleMembershipsFromHeap is B4.3's pg_auth_members reload — the generic
// heap-scan replacement for the retired replayRoleMembershipRecords scanner
// (RecordKinds 79/80). pg_auth_members is SHARED (global/1261). Each live row
// is re-registered into the roleMembers registry with its original OID and
// option flags; revoked rows carry xmax and are skipped by the liveness filter.
func reloadRoleMembershipsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	rel := storage.RelFileNode{DBOid: 0, RelOid: 1261, Fork: storage.MainFork}
	cols := executor.PGAuthMembersColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_auth_members",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return catalog.RoleMembership{
				OID:           uint32(decoded[0].Int),
				RoleOID:       uint32(decoded[1].Int),
				MemberOID:     uint32(decoded[2].Int),
				GrantorOID:    uint32(decoded[3].Int),
				AdminOption:   decoded[4].BoolValue(),
				InheritOption: decoded[5].BoolValue(),
				SetOption:     decoded[6].BoolValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, r := range rows {
		cat.RegisterRoleMembershipDuringRecovery(r.(catalog.RoleMembership))
	}
	return nil
}

// reloadUserRoutinesFromHeap is B1.2's pg_proc reload — the generic
// heap-scan replacement for the retired replayFunctionDDLRecords scanner
// (RecordKinds 61-64/121-123). Live rows with oid >= FirstUserOID carry the
// full Routine metadata as JSON in proargdefaults (col 24, see
// executor.DecodePGProcArgMeta) + the body in prosrc; builtins (the 3397
// seed rows) stay compiled-in/seeded and are skipped by the OID filter.
//
// pg_proc is per-database: CREATE FUNCTION in a CREATE DATABASE'd database
// writes its row to that database's heap (pgProcRel), so the reload scans the
// default database's heap and then every other database's, registering each
// routine in the database it came from. Scanning only the default heap lost
// every other database's routines on restart (M0146-0156). The skip set
// mirrors ReloadUserDatabaseSchemasFromHeap's.
func reloadUserRoutinesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat.Routines() == nil {
		return nil
	}
	if err := reloadUserRoutinesFromHeapForDB(mgr, cat, clog, cat.DBOID()); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := reloadUserRoutinesFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// reloadUserRoutinesFromHeapForDB scans base/<heapDBOid>/1255 and registers
// each live user routine in that database (NamespaceDBOid(heapDBOid)).
func reloadUserRoutinesFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	return reloadUserRoutinesFromHeapForDBMode(mgr, cat, clog, heapDBOid, false)
}

// reloadUserRoutinesFromHeapForDBMode is reloadUserRoutinesFromHeapForDB; with
// replay set it is a running standby's catalog refresh (M0149-0032a): only
// rows whose xmin committed count, routines already registered are left as
// they are, and a registered user routine of this database whose row is gone
// (a replayed DROP FUNCTION / DROP SCHEMA CASCADE) is unregistered. A row that
// PostgreSQL wrote — which carries no goopg Routine JSON in proargdefaults — is
// decoded from its real columns (pgProcRowRoutine).
func reloadUserRoutinesFromHeapForDBMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, replay bool) error {
	rs := cat.Routines()
	if rs == nil {
		return nil
	}
	seen := map[uint32]bool{}
	type procRow struct {
		r      *catalog.Routine
		tid    storage.ItemPointer
		args   []uint32
		result uint32
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 1255, Fork: storage.MainFork}
	cols := executor.PGProcColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_proc",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			oid := uint32(decoded[0].Int)
			if oid < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			meta := decoded[23].StringValue() // proargdefaults: Routine JSON
			body := decoded[25].StringValue() // prosrc
			r, derr := executor.DecodePGProcArgMeta(meta, body)
			if derr != nil {
				// A row that PostgreSQL wrote, or a C function's with defaults,
				// which is in PG's layout here too (argDefaultsDatum).
				if strings.HasPrefix(meta, `{"`) {
					return nil, false, derr
				}
				var ok bool
				if r, ok = pgProcRowRoutine(cat, decoded); !ok {
					if replay {
						return nil, false, errSkipBuiltinRow
					}
					return nil, false, fmt.Errorf("goopg cannot read function %q", decoded[1].StringValue())
				}
			}
			// The JSON has the name the schema had when it was written, which
			// for a row of noteTempLeftover is a wrong one.
			if name := cat.SchemaNameForOID(uint32(decoded[2].Int)); name != "" && !catalog.IsTempSchemaName(r.Schema) {
				r.Schema = name
			}
			r.Probin = decoded[26].StringValue()
			// B2.2 slice 2: prokind='a' rows are aggregates — they belong to
			// the userAggregates registry (reloadUserAggregatesFromHeap),
			// not Routines; registering one here would shadow the aggregate
			// in function resolution.
			if r.KindChar == "a" {
				return nil, false, errSkipBuiltinRow
			}
			args, _ := procArgOIDs(decoded)
			return procRow{r: r, tid: tid, args: args, result: uint32(decoded[18].Int)}, replay, nil
		})
	if err != nil {
		return err
	}
	dbOid := catalog.NamespaceDBOid(heapDBOid)
	for _, raw := range rows {
		pr := raw.(procRow)
		if noteTempLeftover(cat, pr.r, heapDBOid, pr.tid) {
			continue
		}
		seen[pr.r.OID] = true
		if replay && rs.LookupByOID(pr.r.OID) != nil {
			continue
		}
		pr.r.DBOid = dbOid
		noteUserTypes(cat, pr.r, pr.args, pr.result)
		rs.CreateDuringRecovery(pr.r)
		rs.SetHeapTID(pr.r.OID, catalog.SchemaHeapTID{Block: uint32(pr.tid.Block), Offset: pr.tid.Offset})
	}
	if replay {
		for _, r := range rs.List() {
			if r.OID >= catalog.FirstUserOID && r.DBOid == dbOid && !seen[r.OID] {
				rs.DropByOIDDuringRecovery(r.OID)
			}
		}
	}
	return nil
}

// procArgOIDs is get_func_arg_info: the types of all parameters of a pg_proc
// row.
func procArgOIDs(d executor.Row) ([]uint32, bool) {
	if d[20].IsNull() {
		return parseOIDVector(d[19].StringValue())
	}
	var oids []uint32
	for _, s := range executor.ParseTextArrayLiteral(d[20].StringValue()) {
		oid, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, false
		}
		oids = append(oids, uint32(oid))
	}
	return oids, true
}

// noteUserTypes takes the user-defined types of a routine from its row. The
// names beside it may be of another time, or not unique.
func noteUserTypes(cat *catalog.InMemory, r *catalog.Routine, args []uint32, result uint32) {
	rowType := func(oid uint32) uint32 {
		if row, ok := cat.StoredRowType(oid); ok && !row.Type.IsArray {
			return oid
		}
		if _, array, ok := cat.LookupTableByRowTypeOID(oid); ok && !array {
			return oid
		}
		return 0
	}
	if result >= catalog.FirstUserOID {
		r.ReturnTypeOID, r.ReturnType.RowTypeOID = result, rowType(result)
	}
	if len(args) != len(r.ArgTypes) {
		return
	}
	for i, oid := range args {
		if oid < catalog.FirstUserOID {
			continue
		}
		for len(r.ArgTypeOIDs) < len(args) {
			r.ArgTypeOIDs = append(r.ArgTypeOIDs, 0)
		}
		r.ArgTypeOIDs[i], r.ArgTypes[i].RowTypeOID = oid, rowType(oid)
	}
}

// noteTempLeftover reports a routine that an older version made in pg_temp and
// wrote to pg_proc. It is not loaded; the server drops it when it starts.
func noteTempLeftover(cat *catalog.InMemory, r *catalog.Routine, heapDBOid uint32, tid storage.ItemPointer) bool {
	if !catalog.IsTempSchemaName(r.Schema) {
		return false
	}
	kind := "function"
	if r.KindChar == "a" {
		kind = "aggregate"
	} else if r.IsProcedure {
		kind = "procedure"
	}
	cat.NoteTempLeftover(catalog.TempLeftover{Class: 1255, OID: r.OID, Kind: kind, Name: r.Name + r.Signature(),
		Owner: r.OwnerOrDefault(), DBOid: catalog.NamespaceDBOid(heapDBOid)})
	cat.Routines().SetHeapTID(r.OID, catalog.SchemaHeapTID{Block: uint32(tid.Block), Offset: tid.Offset})
	return true
}

// parseOIDVector reads an oidvector datum either as its text form ("23 25")
// or as the raw array image a heap tuple holds (ArrayType: ndim, dataoffset,
// elemtype, dims[ndim], lbounds[ndim], then the uint32 elements — oidvector
// has no null bitmap and ndim 1). M0149-0032a.
func parseOIDVector(v string) ([]uint32, bool) {
	b := []byte(v)
	if len(b) >= 12 && binary.LittleEndian.Uint32(b[8:12]) == 26 {
		ndim := int(binary.LittleEndian.Uint32(b[0:4]))
		if ndim == 0 {
			return nil, true
		}
		if ndim != 1 || len(b) < 20 {
			return nil, false
		}
		n := int(binary.LittleEndian.Uint32(b[12:16]))
		data := b[20:]
		if n < 0 || len(data) < 4*n {
			return nil, false
		}
		out := make([]uint32, n)
		for i := range out {
			out[i] = binary.LittleEndian.Uint32(data[4*i:])
		}
		return out, true
	}
	var out []uint32
	for _, f := range strings.Fields(v) {
		oid, err := strconv.ParseUint(f, 10, 32)
		if err != nil {
			return nil, false
		}
		out = append(out, uint32(oid))
	}
	return out, true
}

// pgProcRowRoutine builds a Routine from a PostgreSQL pg_proc row's columns
// (PGProcColumnsPG18 order), for routines a PG 18.3 primary created: name,
// namespace, language, argument and result types by OID, volatility,
// strictness, kind and the prosrc body. Rows it cannot represent — a
// prosqlbody (BEGIN ATOMIC / RETURN) body, or a type goopg has no built-in
// name for — are not registered (ok false). M0149-0032a.
func pgProcRowRoutine(cat *catalog.InMemory, d executor.Row) (*catalog.Routine, bool) {
	typeFor := func(oid uint32) (catalog.Type, bool) {
		if oid >= catalog.FirstUserOID {
			return catalog.Type{}, false
		}
		if oid == 2278 {
			return catalog.Type{Name: "void"}, true
		}
		if name := catalog.OIDToTypeName(oid); name != "text" || oid == catalog.OIDText {
			return catalog.Type{Name: name}, true
		}
		if name, ok := catalog.BuiltinFormatTypeName(oid); ok {
			return catalog.Type{Name: name}, true
		}
		return catalog.Type{}, false
	}
	if len(d) < 28 || !d[27].IsNull() { // prosqlbody
		return nil, false
	}
	r := &catalog.Routine{
		OID:             uint32(d[0].Int),
		Name:            d[1].StringValue(),
		Schema:          cat.SchemaNameForOID(uint32(d[2].Int)),
		KindChar:        d[9].StringValue(),
		SecurityDefiner: d[10].BoolValue(),
		Leakproof:       d[11].BoolValue(),
		Strict:          d[12].BoolValue(),
		ReturnsSet:      d[13].BoolValue(),
		Volatile:        d[14].StringValue(),
		Parallel:        d[15].StringValue(),
		Body:            d[25].StringValue(),
	}
	if r.Schema == "" || r.Name == "" {
		return nil, false
	}
	switch uint32(d[4].Int) { // prolang
	case 14:
		r.Language = "sql"
	case 12:
		r.Language = "internal"
	case 13:
		r.Language = "c"
	case 13627:
		r.Language = "plpgsql"
	default:
		return nil, false
	}
	r.Owner = uint32(d[3].Int)
	r.IsProcedure = r.KindChar == "p"
	r.IsWindow = r.KindChar == "w"
	ret, ok := typeFor(uint32(d[18].Int))
	if !ok {
		return nil, false
	}
	r.ReturnType = ret
	argOIDs, ok := procArgOIDs(d)
	if !ok {
		return nil, false
	}
	if !d[20].IsNull() { // proallargtypes, proargmodes
		modes := d[21].StringValue() // the ArrayType after its length word
		if len(modes) != 20+len(argOIDs) {
			return nil, false
		}
		for _, m := range modes[20:] {
			if m == 't' {
				r.ReturnsTable = true
				m = 'o'
			}
			r.ArgModes = append(r.ArgModes, string(m))
		}
	}
	for _, oid := range argOIDs {
		at, ok := typeFor(oid)
		if !ok {
			return nil, false
		}
		r.ArgTypes = append(r.ArgTypes, at)
		r.ArgNames = append(r.ArgNames, "")
	}
	if !d[22].IsNull() {
		copy(r.ArgNames, executor.ParseTextArrayLiteral(d[22].StringValue()))
	}
	if d[17].Int > 0 {
		if r.ArgDefaults, ok = executor.DecodeArgDefaults(d[23].StringValue(), r); !ok {
			return nil, false
		}
	}
	return r, true
}

// errSkipBuiltinRow marks reload rows filtered by policy (decode-level skip).
var errSkipBuiltinRow = fmt.Errorf("catalog reload: builtin row skipped")

// reloadSequencesFromHeap is B1.3b's sequence reload — the generic
// heap-scan replacement for the retired replaySequenceDDLRecords scanner
// (RecordKinds 65/66). The DEFINITION comes from the pg_sequence heap row,
// the COUNTER from the sequence relation's physical page (block 0, rebuilt
// by XLOG_SEQ_LOG replay), OWNED BY from the narrow pg_depend rows, and
// identity/serial column state from the pg_attribute reload (attidentity)
// plus name-derived serial spelling. Also seeds the pg_sequence TID cache.
//
// Pre-B1.3b data dirs (sequences journaled only via kind-65) need re-init:
// their counters have no physical page and the WAL scanner is gone.
func reloadSequencesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	return reloadSequencesFromHeapMode(mgr, cat, clog, heapDBOid, false)
}

// reloadSequencesFromHeapMode is reloadSequencesFromHeap; with onlyNew it
// registers only sequences not registered yet. A running standby's
// catalog refresh uses that: a known sequence's counter follows its replayed
// XLOG_SEQ_LOG pages through the sequence replay hook, and a refresh must
// not put an older page read back over it. M0149-0077c.
func reloadSequencesFromHeapMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, onlyNew bool) error {
	// OWNED BY map: seqrelid → (tableOID, attnum) from pg_depend auto rows.
	depCols := executor.PGDependColumnsPG18()
	type depRow struct{ objid, refobjid, refsubid uint32 }
	depRaw, err := scanOwnAndLegacyCatalogRows(mgr, cat, clog, heapDBOid, 2608, "pg_depend",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(depCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, depCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			// 'a' is a serial / OWNED BY sequence, 'i' an identity column's
			// (DEPENDENCY_INTERNAL, M0149-0003).
			if dt := decoded[6].StringValue(); uint32(decoded[0].Int) != catalog.RelationRelationId || (dt != "a" && dt != "i") {
				return nil, false, errSkipBuiltinRow
			}
			return depRow{
				objid:    uint32(decoded[1].Int),
				refobjid: uint32(decoded[4].Int),
				refsubid: uint32(decoded[5].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	owned := make(map[uint32]depRow, len(depRaw))
	for _, raw := range depRaw {
		d := raw.(depRow)
		owned[d.objid] = d
	}

	type seqRow struct {
		decoded executor.Row
		tid     storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2224, Fork: storage.MainFork}
	cols := executor.PGSequenceColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_sequence",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return seqRow{decoded: decoded, tid: tid}, false, nil
		})
	if err != nil {
		return err
	}
	page := make(storage.Page, storage.BlockSize)
	for _, raw := range rows {
		sr := raw.(seqRow)
		d := sr.decoded
		seqrelid := uint32(d[0].Int)
		tbl, dbOid, ok := tableOfHeapRow(cat, seqrelid, heapDBOid)
		if !ok || tbl == nil || !tbl.IsSequence {
			continue
		}
		name := tbl.Name
		if tbl.Schema != "" && tbl.Schema != "public" {
			name = tbl.Schema + "." + tbl.Name
		}
		if onlyNew && executor.LookupSequence(name, dbOid) != nil {
			continue
		}
		// Counter from the physical sequence page, in its own database.
		seqFile := storage.RelFileNode{DBOid: heapDBOid, RelOid: seqrelid, Fork: storage.MainFork}
		last, logCnt, called, haveCounter := readSequencePageTuple(mgr, seqFile, page)
		p := xlog.SequenceStatePayload{
			Name:      name,
			Start:     d[2].Int,
			Increment: d[3].Int,
			Max:       d[4].Int,
			Min:       d[5].Int,
			Cache:     d[6].Int,
			Cycle:     d[7].BoolValue(),
			DataType:  executor.SequenceDataTypeName(uint32(d[1].Int)),
			DBOid:     dbOid,
		}
		if haveCounter {
			p.Current, p.Called = last, called
		} else {
			p.Current, p.Called = p.Start, false
		}
		// OWNED BY + identity/serial markers from pg_depend + attidentity.
		if dep, ok := owned[seqrelid]; ok {
			if ownTbl, _, ok2 := tableOfHeapRow(cat, dep.refobjid, heapDBOid); ok2 && ownTbl != nil &&
				int(dep.refsubid) >= 1 && int(dep.refsubid) <= len(ownTbl.Columns) {
				col := &ownTbl.Columns[dep.refsubid-1]
				p.OwnerTable, p.OwnerColumn = ownTbl.OID, col.Name
				if col.IdentityColumn {
					p.IdentityKind = 1
					if col.IdentityAlways {
						p.IdentityKind = 2
					}
				} else if col.LoadedHasDef {
					// Serial spelling derives from the base int type; the
					// auto-increment INSERT path keys on Type.Name.
					switch strings.ToLower(col.Type.Name) {
					case "int2", "smallint":
						p.ColSpelling = "smallserial"
					case "int8", "bigint":
						p.ColSpelling = "bigserial"
					case "int4", "integer", "int":
						p.ColSpelling = "serial"
					}
				}
			}
		}
		executor.RestoreSequenceFromWAL(p)
		if haveCounter {
			// SELECT * FROM seq shows the page as PG does, log_cnt included
			// (M0149-0077a).
			executor.SetSequencePageState(name, last, logCnt, called, dbOid)
		}
		executor.CreateSequenceCatalogRelation(cat, parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}, name, dbOid)
		// Restore the owning column's serial spelling (heap-reloaded columns
		// read back as the base integer type).
		if p.ColSpelling != "" {
			if dep, ok := owned[seqrelid]; ok {
				if ownTbl, _, ok2 := tableOfHeapRow(cat, dep.refobjid, heapDBOid); ok2 && ownTbl != nil &&
					int(dep.refsubid) >= 1 && int(dep.refsubid) <= len(ownTbl.Columns) {
					ownTbl.Columns[dep.refsubid-1].Type.Name = p.ColSpelling
				}
			}
		}
		executor.SeedSequenceHeapTID(name, dbOid, seqrelid,
			catalog.SchemaHeapTID{Block: uint32(sr.tid.Block), Offset: sr.tid.Offset}, p)
	}
	if !onlyNew {
		nsDBOid := catalog.NamespaceDBOid(heapDBOid)
		if names := executor.AdoptColumnSequences(cat, nsDBOid); len(names) > 0 {
			slog.Warn("an earlier version of the server did not store the definition of sequences outside the schema public; each goes on after the largest value of its column, with the default options",
				"sequences", strings.Join(names, ", "))
		}
	}
	return nil
}

// runCatalogReloads executes every descriptor in Slot order. Non-Fatal
// descriptor errors are returned in aggregate form by the caller's logging
// convention; Fatal ones abort immediately.
func runCatalogReloads(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog,
	heapDBOid, nsDBOid uint32, descs []catalogReloadDesc, warn func(name string, err error)) error {
	sorted := make([]catalogReloadDesc, len(descs))
	copy(sorted, descs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Slot < sorted[j].Slot })
	for _, d := range sorted {
		if err := d.Reload(mgr, cat, clog, heapDBOid, nsDBOid); err != nil {
			if d.Fatal {
				return fmt.Errorf("catalog reload %s: %w", d.Name, err)
			}
			if warn != nil {
				warn(d.Name, err)
			}
		}
	}
	return nil
}

// pgTypeArgsFromTypmod is the decode twin of executor's pgAttTypmod
// (pg18_user_catalog_rows.go): reconstruct a base type's argument list from
// the stored typtypmod so a reloaded domain's Base.Args round-trips
// (numeric(10,2), varchar(32), bit(8), ...). -1 (or anything non-positive
// for the VARHDRSZ families) means "no args".
func pgTypeArgsFromTypmod(baseOID uint32, typmod int64) []int64 {
	switch baseOID {
	case 1700: // numeric: ((precision<<16) | scale) + VARHDRSZ
		if typmod < 4 {
			return nil
		}
		raw := typmod - 4
		precision := (raw >> 16) & 0xffff
		scale := raw & 0xffff
		if scale != 0 {
			return []int64{precision, scale}
		}
		return []int64{precision}
	case 1042, 1043: // char(n) / varchar(n): n + VARHDRSZ
		if typmod < 4 {
			return nil
		}
		return []int64{typmod - 4}
	case 1560, 1562: // bit(n) / varbit(n): raw length
		if typmod <= 0 {
			return nil
		}
		return []int64{typmod}
	case 1083, 1266, 1114, 1184: // time / timetz / timestamp / timestamptz: raw precision
		if typmod < 0 {
			return nil
		}
		return []int64{typmod}
	case 1186: // interval: the packed INTERVAL_TYPMOD, stored raw. -1 (no
		// modifier) yields nil; otherwise Args[0] is the packed value so the
		// reloaded catalog rebuilds the column typmod the input sites read.
		if typmod < 0 {
			return nil
		}
		return []int64{typmod}
	}
	return nil
}

// domainInValuesFromConbin re-derives a DomainCheck's InValues fast-path
// list from the synthesized ScalarArrayOpExpr text goopg stores in conbin —
// `VALUE = ANY (ARRAY['a'::text, 'b'::text])` and the varchar variant
// `(VALUE)::text = ANY ((ARRAY[...])::text[])` (see
// domainInValuesCheckExpr, operators_ddl.go). Returns nil for any other
// CHECK shape (general expressions carry no membership list). Runtime
// enforcement reads ONLY InValues (expr.go:871), so this restoration is
// load-bearing, not cosmetic.
func domainInValuesFromConbin(conbin string) []string {
	start := strings.Index(conbin, "ARRAY[")
	if start < 0 || !strings.Contains(conbin, "= ANY") {
		return nil
	}
	rest := conbin[start+len("ARRAY["):]
	end := strings.IndexByte(rest, ']')
	if end < 0 {
		return nil
	}
	var out []string
	for _, part := range strings.Split(rest[:end], ",") {
		v := strings.TrimSpace(part)
		// Strip a trailing ::type cast (everything from the first "::").
		if i := strings.Index(v, "::"); i >= 0 {
			v = v[:i]
		}
		v = strings.TrimSuffix(strings.TrimPrefix(v, "("), ")")
		// Unquote 'literal' (single quotes; embedded '' unescapes).
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = strings.ReplaceAll(v[1:len(v)-1], "''", "'")
		}
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// reloadUserDomainsFromHeap is B2.1b's domain reload — the generic heap-scan
// replacement for the retired replayDomainDDLRecords scanner (RecordKinds
// 119/120). The domain skeleton comes from its pg_type row (typtype='d',
// oid >= FirstUserOID); its CHECK constraints come from the pg_constraint
// heap rows keyed by contypid. Every user pg_type row's TID (domains AND
// their array peers — also enum/range/composite rows) is seeded into the
// TypeHeapTID cache so ALTER-driven non-HOT updates find the live version.
//
// heapDBOid names the database to read, whose OID is also the registry key
// (reloadUserRangeTypesFromHeap). committedOnly is a running standby's refresh.
// The enums and range types must be loaded: a domain's base type is found by
// its OID.
func reloadUserDomainsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, committedOnly bool) error {
	typeCols := executor.PGTypeColumnsPG18()
	type typeRow struct {
		decoded executor.Row
		tid     storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: catalog.TypeRelationId, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_type",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(typeCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, typeCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return typeRow{decoded: decoded, tid: tid}, committedOnly, nil
		})
	if err != nil {
		return err
	}

	// Constraint rows grouped by contypid (col 9), decoded up front so each
	// domain picks up its CHECKs in one pass.
	conCols := executor.PGConstraintColumnsPG18()
	type conRow struct {
		oid     uint32
		typid   uint32
		name    string
		expr    string
		contype string
	}
	conRaw, err := scanOwnAndLegacyCatalogRows(mgr, cat, clog, heapDBOid, 2606, "pg_constraint",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(conCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, conCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			typid := uint32(decoded[9].Int)
			if typid < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return conRow{
				oid:     uint32(decoded[0].Int),
				typid:   typid,
				name:    decoded[1].StringValue(),
				expr:    decoded[27].StringValue(),
				contype: decoded[3].StringValue(),
			}, committedOnly, nil
		})
	if err != nil {
		return err
	}
	checksByDomain := make(map[uint32][]catalog.DomainCheck)
	notNullByDomain := make(map[uint32]conRow) // contype 'n', M0110-0001e
	for _, raw := range conRaw {
		c := raw.(conRow)
		if c.contype == "n" {
			notNullByDomain[c.typid] = c
			continue
		}
		checksByDomain[c.typid] = append(checksByDomain[c.typid], catalog.DomainCheck{
			Name:     c.name,
			Expr:     c.expr,
			OID:      c.oid,
			InValues: domainInValuesFromConbin(c.expr),
		})
	}

	// A domain is younger than its base, so in OID order the base of a domain
	// over a domain is registered first. P0-E25.
	slices.SortStableFunc(rows, func(a, b any) int {
		return cmp.Compare(uint32(a.(typeRow).decoded[0].Int), uint32(b.(typeRow).decoded[0].Int))
	})
	for _, raw := range rows {
		tr := raw.(typeRow)
		d := tr.decoded
		oid := uint32(d[0].Int)
		// Seed the TID cache for EVERY user pg_type row (domains, arrays,
		// enums, ranges, composites) — ALTER updates need the live TID.
		cat.SetTypeHeapTID(oid, catalog.SchemaHeapTID{Block: uint32(tr.tid.Block), Offset: tr.tid.Offset})
		if d[6].StringValue() != "d" { // typtype
			continue
		}
		baseOID := uint32(d[25].Int) // typbasetype
		baseName := "text"           // TypeNameToOID's own fallback
		modOID := baseOID            // what typtypmod is read as
		if elem, ok := catalog.BaseOIDForArray(baseOID); ok {
			baseName, modOID = catalog.OIDToTypeName(elem)+"[]", elem
		} else if name := builtinTypeName(baseOID); name != "" {
			baseName = name
		}
		dom := &catalog.Domain{
			Name: d[1].StringValue(),
			OID:  oid,
			// typnamespace (pg_type col 2), captured so a reloaded domain
			// keeps the schema it was created in. M0119-0006 (deferral ledger
			// row 1355).
			NamespaceOID: uint32(d[2].Int),
			// Key under the scanned DB's OID — the OID a live session
			// resolves for LookupDomain (see RegisterDomainDuringRecovery).
			DBOid:    heapDBOid,
			ArrayOID: uint32(d[14].Int), // typarray
			Base: catalog.Type{
				Name: baseName,
				Args: pgTypeArgsFromTypmod(modOID, d[26].Int), // typtypmod
			},
			BaseOID: baseOID,
			NotNull: d[24].BoolValue(), // typnotnull
			Owner:   uint32(d[3].Int),  // typowner
			Checks:  checksByDomain[oid],
		}
		// typcollation: equal to the base's unless COLLATE gave one, and
		// domainCollation renders either the same. M0110-0001e1.
		dom.Collation = uint32(d[28].Int)
		if nn, ok := notNullByDomain[oid]; ok && dom.NotNull {
			dom.NotNullName, dom.NotNullOID = nn.name, nn.oid
		}
		if bin := d[29].StringValue(); bin != "" { // typdefaultbin
			if expr, perr := parser.ParseExpr(bin); perr == nil {
				dom.Default = expr
			}
			// A deparse/reparse gap degrades to no DEFAULT rather than
			// failing startup (ported from replayDomainDDLRecords).
		}
		if baseOID >= catalog.FirstUserOID {
			executor.SetDomainBaseOID(cat, dom, baseOID)
		}
		cat.RegisterDomainDuringRecovery(dom)
	}
	return nil
}

// reloadUserRangeTypesFromHeap is B2.1c's range-type reload — the generic
// heap-scan replacement for the retired replayRangeTypeDDLRecords scanner
// (RecordKinds 81/82/117/118). The registry entry reconstructs fully
// physically: the pg_range row (rngtypid >= FirstUserOID) carries the
// linkage (subtype, multirange, opclass, collation); the range and
// multirange pg_type rows carry names/array peers/owner; the subtype name
// resolves via pgTypeCanonical.
//
// M0143-0002h: reloadUserRangeTypesFromHeap is parameterized by the same
// heapDBOid/nsDBOid split as loadSystemCatalogsIfPresentForDB
// (internal/initdb/open.go) — heapDBOid picks the base/<dbOid>/pg_range|
// pg_type files the scan reads, nsDBOid is the dbOid stamped onto each
// RegisterRangeTypeDuringRecovery call (rangeKey(dbOid, name) is the
// registry's lookup key — catalog.go already supported per-DB range types,
// only this caller hardcoded cat.DBOID() on both ends). The main call site
// keeps passing cat.DBOID() for both (the historical single-DB behavior); a
// distinct-dbOid database's own pg_range/pg_type heap needs a second call
// with its own oid on both parameters, mirroring the
// loadSystemCatalogsIfPresentForDB per-database loop.
func reloadUserRangeTypesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, nsDBOid uint32, committedOnly bool) error {
	rangeCols := executor.PGRangeColumnsPG18()
	type rangeRow struct {
		typid, subtype, multitypid, collation, subopc uint32
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3541, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_range",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(rangeCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, rangeCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return rangeRow{
				typid:      uint32(decoded[0].Int),
				subtype:    uint32(decoded[1].Int),
				multitypid: uint32(decoded[2].Int),
				collation:  uint32(decoded[3].Int),
				subopc:     uint32(decoded[4].Int),
			}, committedOnly, nil
		})
	if err != nil || len(rows) == 0 {
		return err
	}

	// One pg_type pass collecting the user rows the linkage needs
	// (names, array peers, owner).
	typeCols := executor.PGTypeColumnsPG18()
	alignCol := slices.IndexFunc(typeCols, func(c catalog.Column) bool { return c.Name == "typalign" })
	type typeInfo struct {
		name      string
		namespace uint32 // typnamespace (pg_type col 2)
		arrayOID  uint32
		owner     uint32
		align     string
	}
	typeRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: catalog.TypeRelationId, Fork: storage.MainFork}
	typeRows, err := scanCatalogHeapRows(mgr, typeRel, clog, "pg_type",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(typeCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, typeCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			oid := uint32(decoded[0].Int)
			if oid < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return [2]any{oid, typeInfo{
				name:      decoded[1].StringValue(),
				namespace: uint32(decoded[2].Int),
				arrayOID:  uint32(decoded[14].Int),
				owner:     uint32(decoded[3].Int),
				align:     decoded[alignCol].StringValue(),
			}}, committedOnly, nil
		})
	if err != nil {
		return err
	}
	types := make(map[uint32]typeInfo, len(typeRows))
	for _, raw := range typeRows {
		pair := raw.([2]any)
		types[pair[0].(uint32)] = pair[1].(typeInfo)
	}

	for _, raw := range rows {
		rr := raw.(rangeRow)
		rangeT, ok := types[rr.typid]
		if !ok {
			continue // pg_type row dead (dropped range) — skip
		}
		multiT := types[rr.multitypid]
		cat.RegisterRangeTypeDuringRecovery(&catalog.RangeType{
			Name:               rangeT.name,
			OID:                rr.typid,
			DBOid:              nsDBOid,
			ArrayOID:           rangeT.arrayOID,
			SubtypeName:        builtinTypeName(rr.subtype), // of a type of a user see nameRangeSubtypes
			SubtypeOID:         rr.subtype,
			Align:              cmp.Or(rangeT.align, "i")[0],
			OpclassOID:         rr.subopc,
			CollationOID:       rr.collation,
			MultirangeOID:      rr.multitypid,
			MultirangeArrayOID: multiT.arrayOID,
			MultirangeName:     multiT.name,
			Owner:              rangeT.owner,
			// typnamespace (pg_type col 2), captured so a reloaded range keeps
			// the schema it was created in. M0119-0006 (deferral ledger row
			// 1355).
			NamespaceOID: rangeT.namespace,
		})
	}
	return nil
}

// reloadUserEnumsFromHeap is B2.1d's enum reload — enums previously had NO
// restart durability at all (labels lived only in the in-memory registry;
// no WAL record, no scanner). The enum skeleton comes from its pg_type row
// (typtype='e', oid >= FirstUserOID); its labels come from the pg_enum heap
// rows grouped by enumtypid, ordered by enumsortorder.
//
// heapDBOid and committedOnly are as in reloadUserDomainsFromHeap.
func reloadUserEnumsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, committedOnly bool) error {
	enumCols := executor.PGEnumColumnsPG18()
	type labelRow struct {
		oid   uint32
		typid uint32
		sort  float64
		label string
	}
	labels, err := scanOwnAndLegacyCatalogRows(mgr, cat, clog, heapDBOid, 3501, "pg_enum",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(enumCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, enumCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			sort, _ := strconv.ParseFloat(decoded[2].Format(), 64)
			return labelRow{
				oid:   uint32(decoded[0].Int),
				typid: uint32(decoded[1].Int),
				sort:  sort,
				label: decoded[3].StringValue(),
			}, committedOnly, nil
		})
	if err != nil || len(labels) == 0 {
		return err
	}
	byType := make(map[uint32][]labelRow)
	for _, raw := range labels {
		lr := raw.(labelRow)
		byType[lr.typid] = append(byType[lr.typid], lr)
	}

	typeCols := executor.PGTypeColumnsPG18()
	typeRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: catalog.TypeRelationId, Fork: storage.MainFork}
	typeRows, err := scanCatalogHeapRows(mgr, typeRel, clog, "pg_type",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(typeCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, typeCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			oid := uint32(decoded[0].Int)
			if oid < catalog.FirstUserOID || decoded[6].StringValue() != "e" {
				return nil, false, errSkipBuiltinRow
			}
			return [5]any{oid, decoded[1].StringValue(), uint32(decoded[2].Int), uint32(decoded[14].Int), uint32(decoded[3].Int)}, committedOnly, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range typeRows {
		tr := raw.([5]any)
		oid := tr[0].(uint32)
		lrs := byType[oid]
		if len(lrs) == 0 {
			continue
		}
		sort.Slice(lrs, func(i, j int) bool { return lrs[i].sort < lrs[j].sort })
		values := make([]catalog.EnumValue, len(lrs))
		for i, lr := range lrs {
			values[i] = catalog.EnumValue{Label: lr.label, SortOrder: lr.sort, OID: lr.oid}
		}
		cat.RegisterEnumDuringRecovery(&catalog.EnumType{
			Name:     tr[1].(string),
			OID:      oid,
			ArrayOID: tr[3].(uint32),
			Values:   values,
			Owner:    tr[4].(uint32),
			DBOid:    heapDBOid,
			// typnamespace (pg_type col 2), captured so a reloaded enum keeps
			// the schema it was created in. M0119-0006 (deferral ledger row
			// 1355).
			NamespaceOID: tr[2].(uint32),
		})
	}
	return nil
}

// forEachCatalogDB calls f with the heap OID of every database that has its own
// catalogs: the connecting one (postgres) first, then those in the database
// list, which must be loaded. M0146-0160.
func forEachCatalogDB(cat *catalog.InMemory, f func(heapDBOid uint32) error) error {
	if err := f(cat.DBOID()); err != nil {
		return err
	}
	return forEachUserDatabase(cat, f)
}

// forEachUserDatabase is forEachCatalogDB without the connecting database.
func forEachUserDatabase(cat *catalog.InMemory, f func(heapDBOid uint32) error) error {
	for _, name := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(name)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid || dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := f(dbOid); err != nil {
			return fmt.Errorf("database %q (oid %d): %w", name, dbOid, err)
		}
	}
	return nil
}

// scanOwnAndLegacyCatalogRows is scanCatalogHeapRows over one database's heap
// of relOID and, when that is not the connecting catalog's, over that one's
// too: enum labels and domain CHECKs of every database went there before
// P0-E25. The caller matches rows by the OID of the type they belong to, which
// no two databases share.
func scanOwnAndLegacyCatalogRows(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid, relOID uint32,
	name string, decode func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error)) ([]any, error) {
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: relOID, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, name, decode)
	if err != nil || heapDBOid == cat.DBOID() {
		return rows, err
	}
	rel.DBOid = cat.DBOID()
	legacy, err := scanCatalogHeapRows(mgr, rel, clog, name, decode)
	return append(rows, legacy...), err
}

// reloadUserTypesFromHeap loads the user-defined types of one database. It runs
// before that database's tables, whose columns name their types by OID only
// (pg_attribute.atttypid). P0-E25.
func reloadUserTypesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, committedOnly bool) error {
	if err := scanRowTypes(mgr, cat, clog, dbOid, committedOnly); err != nil {
		return fmt.Errorf("row type reload: %w", err)
	}
	// A domain may be over a composite type and a composite's attribute of any
	// type, so the composites come first by name and get their attributes last.
	composites, attrs, err := scanUserCompositeTypes(mgr, clog, dbOid, committedOnly)
	if err != nil {
		return fmt.Errorf("composite type reload: %w", err)
	}
	for _, ct := range composites {
		if old, ok := cat.LookupCompositeTypeByOID(ct.OID); ok {
			ct.Fields = old.Fields // until the new ones are known
		}
	}
	cat.ReplaceCompositeTypes(dbOid, composites)
	if err := reloadUserEnumsFromHeap(mgr, cat, clog, dbOid, committedOnly); err != nil {
		return fmt.Errorf("enum reload: %w", err)
	}
	if err := reloadUserRangeTypesFromHeap(mgr, cat, clog, dbOid, dbOid, committedOnly); err != nil {
		return fmt.Errorf("range type reload: %w", err)
	}
	if err := reloadUserDomainsFromHeap(mgr, cat, clog, dbOid, committedOnly); err != nil {
		return fmt.Errorf("domain reload: %w", err)
	}
	nameRangeSubtypes(cat, dbOid)
	if len(composites) == 0 {
		return nil
	}
	complete := make([]*catalog.CompositeType, len(composites))
	for i, ct := range composites {
		withFields := *ct
		if ct.Base == nil {
			withFields.Fields = compositeFieldsFromCatalog(cat, attrs[ct.RelOID])
		}
		complete[i] = &withFields
	}
	cat.ReplaceCompositeTypes(dbOid, complete)
	return nil
}

// nameRangeSubtypes gives the range types the names of subtypes that users made.
func nameRangeSubtypes(cat *catalog.InMemory, dbOid uint32) {
	for _, rt := range cat.ListRangeTypes() {
		if rt.DBOid == dbOid && rt.SubtypeName == "" {
			catalog.Track(cat, rt)
			rt.SubtypeName = spelledType(cat, rt.SubtypeOID, -1)
		}
	}
}

// scanRowTypes finds the names of the row types of a database's relations.
func scanRowTypes(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, committedOnly bool) error {
	cols := executor.PGTypeColumnsPG18()
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: catalog.TypeRelationId, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_type",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			d := make(executor.Row, len(cols))
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			if err := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
				return nil, false, err
			}
			if uint32(d[0].Int) < catalog.FirstUserOID || d[6].StringValue() != "c" {
				return nil, false, errSkipBuiltinRow
			}
			return d, committedOnly, nil
		})
	types := map[uint32]catalog.StoredRowType{}
	for _, row := range rows {
		d := row.(executor.Row)
		t := catalog.StoredRowType{Schema: cat.SchemaNameForOID(uint32(d[2].Int)),
			Type: catalog.Type{Name: strings.ToLower(d[1].StringValue()), RowTypeOID: uint32(d[0].Int)}}
		types[t.Type.RowTypeOID] = t
		t.Type.IsArray = true
		types[uint32(d[14].Int)] = t
	}
	cat.SetStoredRowTypes(types)
	return err
}

// compositeAttr is one pg_attribute row of a composite type's relation.
type compositeAttr struct {
	num       int64
	name      string
	typOID    uint32
	typmod    int64
	collation uint32
}

// scanUserCompositeTypes reads the shell, base and composite types of one database: pg_class
// rows of relkind 'c' with their pg_type and pg_attribute rows, the latter by
// attrelid and in attnum order. A pg_type row of typtype 'c' alone does not
// make one: every table has such a rowtype. P0-E26.
func scanUserCompositeTypes(mgr *storage.Manager, clog *transam.CLog, dbOid uint32, committedOnly bool) ([]*catalog.CompositeType, map[uint32][]compositeAttr, error) {
	decode := func(cols []catalog.Column, ht storage.HeapTuple) (executor.Row, error) {
		row := make(executor.Row, len(cols))
		natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
		return row, executor.DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, natts, nil)
	}
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
	classRows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_class",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			row, err := catalog.DecodePGClassPhysicalRow(ht.Data)
			if err != nil || row.RelKind != "c" || row.OID < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return row.OID, committedOnly, nil
		})
	if err != nil {
		return nil, nil, err
	}
	attrs := make(map[uint32][]compositeAttr, len(classRows))
	for _, r := range classRows {
		attrs[r.(uint32)] = nil
	}

	typeCols := executor.PGTypeColumnsPG18()
	rel.RelOid = catalog.TypeRelationId
	typeRows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_type",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			d, err := decode(typeCols, ht)
			if err != nil {
				return nil, false, err
			}
			if uint32(d[0].Int) >= catalog.FirstUserOID {
				if ct := executor.BaseTypeFromRow(d); ct != nil {
					return ct, committedOnly, nil
				}
			}
			relOID := uint32(d[11].Int) // typrelid
			if _, ok := attrs[relOID]; !ok || d[6].StringValue() != "c" {
				return nil, false, errSkipBuiltinRow
			}
			return &catalog.CompositeType{
				OID:          uint32(d[0].Int),
				Name:         d[1].StringValue(),
				NamespaceOID: uint32(d[2].Int),
				Owner:        uint32(d[3].Int),
				RelOID:       relOID,
				ArrayOID:     uint32(d[14].Int), // typarray
			}, committedOnly, nil
		})
	if err != nil {
		return nil, nil, err
	}
	composites := make([]*catalog.CompositeType, len(typeRows))
	for i, r := range typeRows {
		composites[i] = r.(*catalog.CompositeType)
	}

	if len(attrs) == 0 {
		return composites, attrs, nil
	}
	attrCols := executor.PGAttributeColumnsPG18()
	collation := slices.IndexFunc(attrCols, func(c catalog.Column) bool { return c.Name == "attcollation" })
	rel.RelOid = catalog.AttributeRelationId
	attrRows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_attribute",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			fixed, err := catalog.DecodePGAttributePhysicalRow(ht.Data)
			if err != nil || fixed.AttIsDropped {
				return nil, false, errSkipBuiltinRow
			}
			if _, ok := attrs[fixed.AttRelID]; !ok {
				return nil, false, errSkipBuiltinRow
			}
			d, err := decode(attrCols, ht)
			if err != nil {
				return nil, false, err
			}
			return [2]any{fixed.AttRelID, compositeAttr{num: int64(fixed.AttNum), name: fixed.AttName,
				typOID: fixed.AttTypID, typmod: int64(fixed.AttTypMod), collation: uint32(d[collation].Int)}}, committedOnly, nil
		})
	if err != nil {
		return nil, nil, err
	}
	for _, r := range attrRows {
		pair := r.([2]any)
		relOID := pair[0].(uint32)
		attrs[relOID] = append(attrs[relOID], pair[1].(compositeAttr))
	}
	for _, as := range attrs {
		slices.SortFunc(as, func(a, b compositeAttr) int { return cmp.Compare(a.num, b.num) })
	}
	return composites, attrs, nil
}

// compositeFieldsFromCatalog turns a composite type's pg_attribute rows back
// into the fields CREATE TYPE recorded, whose type is its SQL spelling.
func compositeFieldsFromCatalog(cat *catalog.InMemory, attrs []compositeAttr) []catalog.CompositeField {
	fields := make([]catalog.CompositeField, len(attrs))
	for i, a := range attrs {
		fields[i] = catalog.CompositeField{Name: a.name, ColType: spelledType(cat, a.typOID, a.typmod)}
		if a.collation != 0 && a.collation != defaultCollationOID {
			fields[i].Collation = cat.ResolveIndexColumnCollationName(a.collation)
		}
	}
	return fields
}

// spelledType is a type as CREATE TYPE names it.
func spelledType(cat *catalog.InMemory, typOID uint32, typmod int64) string {
	typ, declared := columnTypeFromCatalog(cat, typOID, typmod)
	spelled := typ.Name
	if declared != "" {
		_, isArray, _ := executor.UserTypeByOID(cat, typOID)
		spelled, typ.Args, typ.IsArray = declared, nil, isArray
	}
	if row, ok := cat.StoredRowType(typOID); ok && typ.RowTypeOID != 0 && row.Schema != "" && row.Schema != "public" {
		spelled = row.Schema + "." + spelled
	}
	if len(typ.Args) > 0 {
		args := make([]string, len(typ.Args))
		for j, n := range typ.Args {
			args[j] = strconv.FormatInt(n, 10)
		}
		spelled += "(" + strings.Join(args, ",") + ")"
	}
	if typ.IsArray {
		spelled += "[]"
	}
	return spelled
}

// defaultCollationOID is DEFAULT_COLLATION_OID (pg_collation.dat).
const defaultCollationOID = 100

// columnTypeFromCatalog is the type CREATE TABLE gave a column, read back from
// atttypid and atttypmod, with the name of the domain it was declared over.
func columnTypeFromCatalog(cat *catalog.InMemory, typOID uint32, typmod int64) (catalog.Type, string) {
	name, isArray, kind := executor.UserTypeByOID(cat, typOID)
	if kind == 'd' {
		dom, ok := cat.LookupDomainByOID(typOID)
		if !ok {
			dom, _ = cat.LookupDomainByArrayOID(typOID)
		}
		t := executor.DomainColumnType(cat, dom, isArray)
		if dom != nil {
			// `schema.name` when a same-named domain elsewhere would take
			// the bare name (M0110-0001e2b).
			name = cat.DomainReference(dom)
		}
		return t, name
	}
	if kind != 0 {
		return catalog.Type{Name: name, IsArray: isArray}, ""
	}
	if row, ok := cat.StoredRowType(typOID); ok {
		return row.Type, ""
	}
	// An array column persists its array (_typename) OID in atttypid;
	// reverse-map it to the element type and re-flag IsArray so the reloaded
	// catalog matches the CREATE-time shape. DU-002 slice 62.
	if base, ok := catalog.BaseOIDForArray(typOID); ok {
		typOID, isArray = base, true
	}
	return catalog.Type{Name: catalog.OIDToTypeName(typOID), Args: pgTypeArgsFromTypmod(typOID, typmod), IsArray: isArray}, ""
}

// reloadUserCastsFromHeap is B2.2a's cast reload — the generic heap-scan
// replacement for the retired replayCastDDLRecords scanner (RecordKinds
// 38/39). Fully physical: the six pg_cast columns map 1:1 onto the Cast
// registry; source/target type names revive via pgTypeCanonical for
// builtins and the user pg_type rows otherwise.
func reloadUserCastsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	castCols := executor.PGCastColumnsPG18()
	type castRow struct {
		oid, source, target, funcOID uint32
		context, method              string
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2605, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_cast",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(castCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, castCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return castRow{
				oid:     uint32(decoded[0].Int),
				source:  uint32(decoded[1].Int),
				target:  uint32(decoded[2].Int),
				funcOID: uint32(decoded[3].Int),
				context: decoded[4].StringValue(),
				method:  decoded[5].StringValue(),
			}, false, nil
		})
	if err != nil || len(rows) == 0 {
		return err
	}
	types := parsefunc.NewCatalog(cat)
	// User-type OID → name (domains/enums/etc. as cast endpoints).
	typeName := func(oid uint32) string {
		if e, ok := pgTypeCanonical(oid); ok && !strings.HasPrefix(e.Name, "_") {
			return e.Name
		}
		if tbl, _, ok := cat.LookupTableByOIDAllDBs(oid); ok && tbl != nil {
			return tbl.Name
		}
		if d, ok := cat.LookupDomainByOID(oid); ok && d != nil {
			return d.Name
		}
		if et, ok := cat.LookupEnumByOID(oid); ok && et != nil {
			return et.Name
		}
		if ct, ok := cat.LookupCompositeTypeByOID(oid); ok {
			return ct.Name
		}
		if types.Type(oid) != nil { // the other built-in types, and arrays
			return types.FormatType(oid, -1)
		}
		return ""
	}
	for _, raw := range rows {
		cr := raw.(castRow)
		src, tgt := typeName(cr.source), typeName(cr.target)
		if src == "" || tgt == "" {
			continue // endpoint type gone (dropped) — dead cast
		}
		cat.CatalogRowDB(cr.oid, catalog.NamespaceDBOid(heapDBOid))
		cat.RegisterCastDuringRecovery(src, tgt, cr.context, cr.method, cr.oid, cr.funcOID, cr.source, cr.target, heapDBOid)
	}
	return nil
}

// reloadUserAggregatesFromHeap is B2.2 slice 2's aggregate reload — the
// generic heap-scan replacement for the retired replayAggregateDDLRecords
// scanner (RecordKinds 46-49). Aggregates journal as prokind='a' pg_proc
// rows whose proargdefaults JSON meta carries the full UserAggregate
// definition (Routine.Aggregate — the physical pg_aggregate columns store
// proc OIDs, which are 0 for builtin transition functions outside the
// hand-curated BuiltinProc set, so an OID reversal would be lossy exactly
// where it matters). The pg_aggregate row's own liveness needs no separate
// check: DROP AGGREGATE stamps xmax on BOTH rows in the same transaction.
// Must run after reloadUserRoutinesFromHeap (which skips prokind='a' rows)
// and after the schema reload (RegisterUserAggregateDuringRecovery resolves
// NamespaceOID by schema name).
//
// Like the routines reload it scans every database's pg_proc heap: an
// aggregate created in a CREATE DATABASE'd database lives in that database's
// heap and was lost on restart (M0146-0156).
func reloadUserAggregatesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat.Routines() == nil {
		return nil
	}
	if err := reloadUserAggregatesFromHeapForDB(mgr, cat, clog, cat.DBOID()); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := reloadUserAggregatesFromHeapForDB(mgr, cat, clog, dbOid); err != nil {
			return err
		}
	}
	return nil
}

// reloadUserAggregatesFromHeapForDB scans base/<heapDBOid>/1255's prokind='a'
// rows into the aggregate registry.
func reloadUserAggregatesFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	rs := cat.Routines()
	type aggRow struct {
		r   *catalog.Routine
		tid storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 1255, Fork: storage.MainFork}
	cols := executor.PGProcColumnsPG18()
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_proc(aggregates)",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			r, derr := executor.DecodePGProcArgMeta(decoded[23].StringValue(), decoded[25].StringValue())
			if derr != nil {
				return nil, false, derr
			}
			if r.KindChar != "a" || r.Aggregate == nil {
				return nil, false, errSkipBuiltinRow
			}
			return aggRow{r: r, tid: tid}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		ar := raw.(aggRow)
		if noteTempLeftover(cat, ar.r, heapDBOid, ar.tid) {
			continue
		}
		ar.r.Aggregate.DBOid = heapDBOid
		cat.RegisterUserAggregateDuringRecovery(ar.r.Aggregate, ar.r.Schema)
		// Seed the routine funnel's TID cache so a post-restart ALTER
		// AGGREGATE RENAME/OWNER updates the pg_proc row in place.
		rs.SetHeapTID(ar.r.OID, catalog.SchemaHeapTID{Block: uint32(ar.tid.Block), Offset: ar.tid.Offset})
	}
	return nil
}

// reloadUserOperatorsFromHeap is B2.2 slice 3's operator reload — the
// generic heap-scan replacement for the retired replayOperatorDDLRecords
// scanner (RecordKinds 83/84). Fully physical: every proc link
// (oprcode/oprrest/oprjoin) and the commutator/negator OIDs are stored as
// OIDs in the UserOperator registry too, so only the two argument type
// NAMES (oprleft/oprright) and the schema name (oprnamespace) reverse via
// lookups. Shell operators (oprcode=0) reload as shells, exactly as the
// pre-crash server held them. Seeds the operator TID cache so a post-restart
// back-patch or shell fill-in updates the row in place.
func reloadUserOperatorsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	opCols := executor.PGOperatorColumnsPG18()
	type opRow struct {
		op  catalog.UserOperator
		tid storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2617, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_operator",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(opCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, opCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return opRow{
				op: catalog.UserOperator{
					OID:           uint32(decoded[0].Int),
					Name:          decoded[1].StringValue(),
					NamespaceOID:  uint32(decoded[2].Int),
					Owner:         uint32(decoded[3].Int),
					CanMerge:      decoded[5].BoolValue(),
					CanHash:       decoded[6].BoolValue(),
					LeftType:      reloadTypeNameForOID(cat, uint32(decoded[7].Int)),
					RightType:     reloadTypeNameForOID(cat, uint32(decoded[8].Int)),
					LeftOID:       uint32(decoded[7].Int),
					RightOID:      uint32(decoded[8].Int),
					CommutatorOID: uint32(decoded[10].Int),
					NegatorOID:    uint32(decoded[11].Int),
					FuncOID:       uint32(decoded[12].Int),
					RestrictOID:   uint32(decoded[13].Int),
					JoinOID:       uint32(decoded[14].Int),
				},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		or := raw.(opRow)
		schema := cat.SchemaNameForOID(or.op.NamespaceOID)
		if schema == "" && or.op.NamespaceOID >= catalog.FirstUserOID {
			cat.NoteTempLeftover(catalog.TempLeftover{Class: 2617, OID: or.op.OID, Kind: "operator", Name: or.op.Name + "(" +
				cmp.Or(or.op.LeftType, "NONE") + "," + cmp.Or(or.op.RightType, "NONE") + ")", Owner: or.op.OwnerOrDefault(), DBOid: catalog.NamespaceDBOid(heapDBOid)})
			cat.SetOperatorHeapTID(or.op.OID, catalog.SchemaHeapTID{Block: uint32(or.tid.Block), Offset: or.tid.Offset})
			continue
		}
		if schema == "" {
			schema = "public"
		}
		cat.CatalogRowDB(or.op.OID, catalog.NamespaceDBOid(heapDBOid))
		or.op.DBOid = heapDBOid
		cat.RegisterUserOperatorDuringRecovery(&or.op, schema)
		cat.SetOperatorHeapTID(or.op.OID, catalog.SchemaHeapTID{Block: uint32(or.tid.Block), Offset: or.tid.Offset})
	}
	return nil
}

// builtinTypeName is goopg's name of a type of PostgreSQL, "" for any other.
func builtinTypeName(oid uint32) string {
	if e, ok := pgTypeCanonical(oid); ok {
		return e.Name
	}
	if oid >= catalog.FirstUserOID {
		return ""
	}
	if name := catalog.OIDToTypeName(oid); name != "text" {
		return name
	}
	name, _ := catalog.BuiltinFormatTypeName(oid)
	return name
}

// reloadTypeNameForOID reverses a pg_type OID to the name the string-keyed
// registries store — the cast-reload pattern (builtin → table/composite →
// domain → enum). "" for InvalidOid (a unary operator's absent side).
func reloadTypeNameForOID(cat *catalog.InMemory, oid uint32) string {
	if oid == 0 {
		return ""
	}
	if name := builtinTypeName(oid); name != "" {
		return name
	}
	if tbl, _, ok := cat.LookupTableByOIDAllDBs(oid); ok && tbl != nil {
		return tbl.Name
	}
	if d, ok := cat.LookupDomainByOID(oid); ok && d != nil {
		return d.Name
	}
	if et, ok := cat.LookupEnumByOID(oid); ok && et != nil {
		return et.Name
	}
	return ""
}

// reloadUserCollationsFromHeap is B2.2 slice 4's collation reload — the
// generic heap-scan replacement for the retired replayCollationDDLRecords
// scanner (RecordKinds 42-45/93). Fully physical: FormData_pg_collation maps
// 1:1 onto UserCollation (NULL text columns ↔ "" registry fields). Each
// collation registers under DefaultDBOid — NamespaceDBOid maps postgres-DB
// sessions to DefaultDBOid for namespace-scoped registries, so that IS what
// live lookups key on (unlike the domain/enum registries, which key on the
// resolved session DB; verified empirically — registering under cat.DBOID()
// made every post-restart lookup miss). Cross-database collations remain
// non-dbOid-aware (pre-existing ledger row).
func reloadUserCollationsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	collCols := executor.PGCollationColumnsPG18()
	type collRow struct {
		uc  catalog.UserCollation
		tid storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3456, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_collation",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(collCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, collCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			provider := byte('c')
			if p := decoded[4].StringValue(); p != "" {
				provider = p[0]
			}
			return collRow{
				uc: catalog.UserCollation{
					OID:           uint32(decoded[0].Int),
					Name:          decoded[1].StringValue(),
					NamespaceOID:  uint32(decoded[2].Int),
					Owner:         uint32(decoded[3].Int),
					Provider:      provider,
					Deterministic: decoded[5].BoolValue(),
					Encoding:      int(int32(decoded[6].Int)),
					Collate:       decoded[7].StringValue(),
					Ctype:         decoded[8].StringValue(),
					Locale:        decoded[9].StringValue(),
					Rules:         decoded[10].StringValue(),
				},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		cr := raw.(collRow)
		schema := cat.SchemaNameForOID(cr.uc.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		cr.uc.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.CreateCollationDuringRecovery(&cr.uc, schema)
		cat.SetCollationHeapTID(cr.uc.OID, catalog.SchemaHeapTID{Block: uint32(cr.tid.Block), Offset: cr.tid.Offset})
	}
	return nil
}

// reloadUserConversionsFromHeap is the pg_conversion twin (RecordKinds
// 40/41/130-132 retired). conproc stays an OID in the registry; the
// dump-facing ProcSchema/ProcName fallback re-derives from it via the
// routines registry (user funcs) or the curated builtin set — "" when
// neither resolves (the virtual view then renders from FuncOID, which is
// the authoritative source anyway).
func reloadUserConversionsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	convCols := executor.PGConversionColumnsPG18()
	type convRow struct {
		uc  catalog.UserConversion
		tid storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2607, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_conversion",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(convCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, convCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return convRow{
				uc: catalog.UserConversion{
					OID:          uint32(decoded[0].Int),
					Name:         decoded[1].StringValue(),
					NamespaceOID: uint32(decoded[2].Int),
					Owner:        uint32(decoded[3].Int),
					ForEncoding:  int32(decoded[4].Int),
					ToEncoding:   int32(decoded[5].Int),
					FuncOID:      uint32(decoded[6].Int),
					Default:      decoded[7].BoolValue(),
				},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	rs := cat.Routines()
	for _, raw := range rows {
		cr := raw.(convRow)
		if cr.uc.FuncOID != 0 {
			if rs != nil {
				if r := rs.LookupByOID(cr.uc.FuncOID); r != nil {
					cr.uc.ProcSchema, cr.uc.ProcName = r.Schema, r.Name
				}
			}
			if cr.uc.ProcName == "" {
				if bp, ok := catalog.LookupBuiltinProcByOID(cr.uc.FuncOID); ok {
					cr.uc.ProcSchema, cr.uc.ProcName = "pg_catalog", bp.Name
				}
			}
		}
		schema := cat.SchemaNameForOID(cr.uc.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		cr.uc.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.CreateConversionDuringRecovery(&cr.uc, schema)
		cat.SetConversionHeapTID(cr.uc.OID, catalog.SchemaHeapTID{Block: uint32(cr.tid.Block), Offset: cr.tid.Offset})
	}
	return nil
}

// reloadOpClassFamilyFromHeap is B2.2 slice 5's operator-class/family
// reload — the generic heap-scan replacement for the retired
// replayOperatorClassDDLRecords scanner (RecordKinds 85-92). It rebuilds all
// four registries from their heaps in dependency order: pg_opfamily →
// pg_opclass (needs its family) → pg_amop / pg_amproc (need nothing; every
// link is an OID).
//
// The member structs' ClassOID has no pg_amop/pg_amproc column — PG records
// that attribution as an INTERNAL pg_depend row on the opclass
// (opclasscmds.c storeOperators), and goopg now journals the same row, so
// this reload re-derives ClassOID from pg_depend. A member with no such row
// is an ALTER OPERATOR FAMILY ADD member, whose zero ClassOID is correct
// (PG gives those an AUTO dependency on the family instead).
//
// Registries key on DefaultDBOid for postgres-DB sessions (NamespaceDBOid),
// so the reload leaves DBOid unset and the *DuringRecovery zero-fallback
// supplies it — the B2.2d rule.
func reloadOpClassFamilyFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	if err := reloadOpFamiliesFromHeap(mgr, cat, clog, heapDBOid); err != nil {
		return err
	}
	if err := reloadOpClassesFromHeap(mgr, cat, clog, heapDBOid); err != nil {
		return err
	}
	classByMember, err := scanAmMemberClassDepends(mgr, cat, clog, heapDBOid)
	if err != nil {
		return err
	}
	if err := reloadAmOpMembersFromHeap(mgr, cat, clog, heapDBOid, classByMember); err != nil {
		return err
	}
	return reloadAmProcMembersFromHeap(mgr, cat, clog, heapDBOid, classByMember)
}

func reloadOpFamiliesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGOpfamilyColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2753, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_opfamily",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.UserOperatorFamily{
				OID:          uint32(decoded[0].Int),
				Method:       uint32(decoded[1].Int),
				Name:         decoded[2].StringValue(),
				NamespaceOID: uint32(decoded[3].Int),
				Owner:        uint32(decoded[4].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		fam := raw.(catalog.UserOperatorFamily)
		schema := cat.SchemaNameForOID(fam.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		fam.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.RegisterUserOperatorFamilyDuringRecovery(&fam, schema)
	}
	return nil
}

func reloadOpClassesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGOpclassColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2616, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_opclass",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.UserOperatorClass{
				OID:          uint32(decoded[0].Int),
				Method:       uint32(decoded[1].Int),
				Name:         decoded[2].StringValue(),
				NamespaceOID: uint32(decoded[3].Int),
				Owner:        uint32(decoded[4].Int),
				FamilyOID:    uint32(decoded[5].Int),
				InTypeOID:    uint32(decoded[6].Int),
				IsDefault:    decoded[7].BoolValue(),
				KeyTypeOID:   uint32(decoded[8].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		oc := raw.(catalog.UserOperatorClass)
		schema := cat.SchemaNameForOID(oc.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		oc.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.RegisterUserOperatorClassDuringRecovery(&oc, schema)
	}
	return nil
}

// scanAmMemberClassDepends returns (member classid, member oid) → owning
// opclass OID, read from the INTERNAL pg_depend rows the member writers
// journal (see executor.writeAmMemberClassDependRow).
func scanAmMemberClassDepends(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) (map[[2]uint32]uint32, error) {
	cols := executor.PGDependColumnsPG18()
	type dep struct {
		classID, objID, refObjID uint32
	}
	rows, err := scanOwnAndLegacyCatalogRows(mgr, cat, clog, heapDBOid, 2608, "pg_depend(opclass members)",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			classID := uint32(decoded[0].Int)
			if (classID != 2602 && classID != 2603) ||
				uint32(decoded[3].Int) != 2616 || decoded[6].StringValue() != "i" {
				return nil, false, errSkipBuiltinRow // not an opclass-member attribution row
			}
			return dep{classID: classID, objID: uint32(decoded[1].Int), refObjID: uint32(decoded[4].Int)}, false, nil
		})
	if err != nil {
		return nil, err
	}
	out := make(map[[2]uint32]uint32, len(rows))
	for _, raw := range rows {
		d := raw.(dep)
		out[[2]uint32{d.classID, d.objID}] = d.refObjID
	}
	return out, nil
}

func reloadAmOpMembersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, classByMember map[[2]uint32]uint32) error {
	cols := executor.PGAmopColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2602, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_amop",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.AmOpMember{
				OID:           uint32(decoded[0].Int),
				FamilyOID:     uint32(decoded[1].Int),
				LeftType:      uint32(decoded[2].Int),
				RightType:     uint32(decoded[3].Int),
				Strategy:      uint32(decoded[4].Int),
				OperOID:       uint32(decoded[6].Int),
				Method:        uint32(decoded[7].Int),
				SortFamilyOID: uint32(decoded[8].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		m := raw.(catalog.AmOpMember)
		m.ClassOID, m.DBOid = classByMember[[2]uint32{2602, m.OID}], catalog.NamespaceDBOid(heapDBOid)
		cat.RegisterAmOpMemberDuringRecovery(&m)
	}
	return nil
}

func reloadAmProcMembersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, classByMember map[[2]uint32]uint32) error {
	cols := executor.PGAmprocColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2603, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_amproc",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.AmProcMember{
				OID:       uint32(decoded[0].Int),
				FamilyOID: uint32(decoded[1].Int),
				LeftType:  uint32(decoded[2].Int),
				RightType: uint32(decoded[3].Int),
				ProcNum:   uint32(decoded[4].Int),
				ProcOID:   uint32(decoded[5].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	// pg_amproc has no amprocmethod column (unlike pg_amop's amopmethod) —
	// AmProcMember.Method (goopg's own field, feeding
	// amForcesSoftFunctionDependency) re-derives from the owning family.
	for _, raw := range rows {
		m := raw.(catalog.AmProcMember)
		m.ClassOID, m.DBOid = classByMember[[2]uint32{2603, m.OID}], catalog.NamespaceDBOid(heapDBOid)
		m.Method = cat.OperatorFamilyMethod(m.FamilyOID)
		cat.RegisterAmProcMemberDuringRecovery(&m)
	}
	return nil
}

// reloadUserTransformsFromHeap is B3.1's transform reload — the generic
// heap-scan replacement for the retired replayTransformDDLRecords scanner
// (RecordKinds 36/37). Fully physical: the five pg_transform columns are all
// OIDs, and the registry's two name fields reverse from trftype/trflang
// (the cast-reload type-name pattern; the language name comes from the same
// four-way builtin map LanguageNameToOID renders forward).
func reloadUserTransformsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGTransformColumnsPG18()
	type trfRow struct {
		oid, typeOID, langOID, fromFn, toFn uint32
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3576, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_transform",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return trfRow{
				oid:     uint32(decoded[0].Int),
				typeOID: uint32(decoded[1].Int),
				langOID: uint32(decoded[2].Int),
				fromFn:  uint32(decoded[3].Int),
				toFn:    uint32(decoded[4].Int),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		tr := raw.(trfRow)
		typeName := reloadTypeNameForOID(cat, tr.typeOID)
		lang := languageNameForOID(tr.langOID)
		if typeName == "" || lang == "" {
			continue // endpoint type or language gone — dead transform
		}
		cat.CatalogRowDB(tr.oid, catalog.NamespaceDBOid(heapDBOid))
		cat.RegisterTransformDuringRecovery(typeName, lang, tr.oid, tr.fromFn, tr.toFn)
	}
	return nil
}

// languageNameForOID reverses catalog.LanguageNameToOID (the four languages
// goopg models). "" when the OID is not one of them.
func languageNameForOID(oid uint32) string {
	for _, name := range []string{"internal", "c", "sql", "plpgsql"} {
		if catalog.LanguageNameToOID(name) == oid {
			return name
		}
	}
	return ""
}

// reloadUserEventTriggersFromHeap is B3.2's event-trigger reload — the
// generic heap-scan replacement for the retired replayEventTriggerDDLRecords
// scanner (RecordKinds 56-60). Six scalar columns map 1:1 onto EventTrigger;
// the evttags text[] column decodes to the canonical "{a,b}" text, which
// ParseTextArrayLiteral splits back to the registry's Tags slice (NULL → nil,
// no WHEN TAG filter). Seeds the TID cache so a post-restart ALTER updates
// the row in place.
func reloadUserEventTriggersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	return reloadUserEventTriggersFromHeapMode(mgr, cat, clog, false)
}

// reloadUserEventTriggersFromHeapMode is reloadUserEventTriggersFromHeap with
// sync: a running standby's refresh (RefreshCatalogAfterReplay) reads only
// rows of committed transactions and replaces the whole user event trigger
// registry with them, so a replayed CREATE, ALTER (ENABLE/RENAME/OWNER) or
// DROP EVENT TRIGGER shows in pg_event_trigger without a restart — on PG the
// standby reads the replayed pg_event_trigger heap directly. M0149-0077h.
func reloadUserEventTriggersFromHeapMode(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, sync bool) error {
	cols := executor.PGEventTriggerColumnsPG18()
	type etRow struct {
		et  catalog.EventTrigger
		tid storage.ItemPointer
	}
	decode := func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
		natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
		decoded := make(executor.Row, len(cols))
		if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
			return nil, false, derr
		}
		if uint32(decoded[0].Int) < catalog.FirstUserOID {
			return nil, false, errSkipBuiltinRow
		}
		var tags []string
		if lit := decoded[6].StringValue(); lit != "" && lit != "{}" {
			tags = executor.ParseTextArrayLiteral(lit)
		}
		return etRow{
			et: catalog.EventTrigger{
				OID:     uint32(decoded[0].Int),
				Name:    decoded[1].StringValue(),
				Event:   decoded[2].StringValue(),
				Owner:   uint32(decoded[3].Int),
				FuncOID: uint32(decoded[4].Int),
				Enabled: decoded[5].StringValue(),
				Tags:    tags,
			},
			tid: tid,
		}, sync, nil
	}
	var rows []any
	err := forEachCatalogDB(cat, func(heapDBOid uint32) error {
		rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3466, Fork: storage.MainFork}
		dbRows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_event_trigger", decode)
		for _, raw := range dbRows {
			cat.CatalogRowDB(raw.(etRow).et.OID, catalog.NamespaceDBOid(heapDBOid))
		}
		rows = append(rows, dbRows...)
		return err
	})
	if err != nil {
		return err
	}
	if sync {
		ets := make([]catalog.EventTrigger, 0, len(rows))
		tids := make(map[uint32]catalog.SchemaHeapTID, len(rows))
		for _, raw := range rows {
			er := raw.(etRow)
			ets = append(ets, er.et)
			tids[er.et.OID] = catalog.SchemaHeapTID{Block: uint32(er.tid.Block), Offset: er.tid.Offset}
		}
		cat.ReplaceEventTriggersDuringRecovery(ets, tids)
		return nil
	}
	for _, raw := range rows {
		er := raw.(etRow)
		cat.RegisterEventTriggerDuringRecovery(&er.et)
		cat.SetEventTriggerHeapTID(er.et.OID, catalog.SchemaHeapTID{Block: uint32(er.tid.Block), Offset: er.tid.Offset})
	}
	return nil
}

// reloadPoliciesFromHeap puts the pg_policy rows back on their tables. A
// policy whose expression cannot be read is an error: dropping it silently
// would lose an access rule. M0149-0122.
func reloadPoliciesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGPolicyColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3256, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_policy",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return d, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		d := raw.(executor.Row)
		tbl, ok := cat.LookupTableByOID(uint32(d[2].Int), catalog.NamespaceDBOid(heapDBOid))
		if !ok || tbl == nil {
			continue
		}
		pol := catalog.PolicyInfo{
			OID:        uint32(d[0].Int),
			Name:       d[1].StringValue(),
			Command:    '*',
			Permissive: d[4].BoolValue(),
		}
		if cmd := d[3].StringValue(); cmd != "" {
			pol.Command = cmd[0]
		}
		for _, r := range executor.ParseTextArrayLiteral(d[5].StringValue()) {
			oid, perr := strconv.ParseUint(r, 10, 32)
			if perr != nil {
				return fmt.Errorf("policy %q: polroles %q: %w", pol.Name, d[5].StringValue(), perr)
			}
			pol.Roles = append(pol.Roles, uint32(oid))
		}
		colnames := make([]string, len(tbl.Columns))
		for _, c := range tbl.Columns {
			if c.Ordinal < len(colnames) {
				colnames[c.Ordinal] = c.Name
			}
		}
		for _, q := range []struct {
			col int
			e   *parser.Expr
			src *string
		}{{6, &pol.Using, &pol.UsingSQL}, {7, &pol.WithCheck, &pol.WithCheckSQL}} {
			if d[q.col].IsNull() {
				continue
			}
			if *q.e, *q.src, err = nodes.DecodeTableQual(d[q.col].StringValue(), colnames); err != nil {
				return fmt.Errorf("policy %q on table %q: %w", pol.Name, tbl.Name, err)
			}
		}
		tbl.Policies = append(tbl.Policies, pol)
	}
	return nil
}

// reloadTriggersFromHeap puts the pg_trigger rows on their tables, in place of
// what is there: a running standby calls it again.
func reloadTriggersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, committedOnly bool) error {
	cols := executor.PGTriggerColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2620, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_trigger",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil); derr != nil {
				slog.Warn("a trigger cannot be read and will not fire", "database", heapDBOid, "tid", tid, "err", derr)
				return nil, false, derr
			}
			return d, committedOnly, nil
		})
	if err != nil {
		return err
	}
	nsDBOid := catalog.NamespaceDBOid(heapDBOid)
	triggers, internal := map[uint32][]catalog.Trigger{}, map[uint32][]catalog.Trigger{}
	var withRows []*catalog.Table
rows:
	for _, raw := range rows {
		d := raw.(executor.Row)
		oid := func(i int) uint32 { return uint32(d[i].Int) }
		tbl, ok := cat.LookupTableByOID(oid(1), nsDBOid)
		if !ok || tbl == nil {
			continue
		}
		withRows = append(withRows, tbl)
		t := catalog.Trigger{OID: oid(0), TableOID: tbl.OID, ParentOID: oid(2), Name: d[3].StringValue(), FuncOID: oid(4),
			Internal: d[7].BoolValue(), ConstrRelOID: oid(8), ConstrIndOID: oid(9), ConstraintOID: oid(10),
			IsConstraint: oid(10) != 0 && !d[7].BoolValue(), Deferrable: d[11].BoolValue(), InitDeferred: d[12].BoolValue()}
		t.SetTGType(int(d[5].Int))
		if mode := d[6].StringValue(); mode != "" {
			t.Enabled = mode[0]
		}
		for _, a := range int2VectorDatumAttnums(d[14]) {
			if a < 1 || int(a) > len(tbl.Columns) {
				slog.Warn("a trigger names a column that does not exist and will not fire", "trigger", t.Name, "table", tbl.Name, "column", a)
				continue rows
			}
			t.UpdateColumns = append(t.UpdateColumns, tbl.Columns[a-1].Name)
		}
		if n := int(d[13].Int); n > 0 {
			args := d[15].StringValue()
			if d[15].Kind == executor.KindBytes {
				args = string(d[15].BytesValue())
			}
			t.Args = strings.SplitN(args, "\x00", n+1)
			t.Args = t.Args[:min(n, len(t.Args))]
		}
		if !d[17].IsNull() {
			t.OldTransitionTable = d[17].StringValue()
		}
		if !d[18].IsNull() {
			t.NewTransitionTable = d[18].StringValue()
		}
		if !d[16].IsNull() {
			t.StoredWhen = d[16].StringValue()
			names := make([]string, len(tbl.Columns))
			for i, c := range tbl.Columns {
				names[i] = c.Name
			}
			if t.WhenExpr, t.WhenSQL, err = nodes.DecodeTriggerQual(t.StoredWhen, names); err != nil {
				t.WhenExpr = nil
				slog.Warn("the WHEN condition of a trigger is not supported; firing it raises an error", "trigger", t.Name, "table", tbl.Name, "err", err)
			}
		}
		if t.Internal && executor.IsConstraintTriggerFunction(t.FuncOID) {
			internal[tbl.OID] = append(internal[tbl.OID], t)
			continue
		}
		if r := cat.Routines().LookupByOID(t.FuncOID); r != nil {
			t.FuncName, t.FuncSchema = r.Name, r.Schema
		} else if t.FuncName = executor.BuiltinTriggerFunctionName(t.FuncOID); t.FuncName == "" {
			t.FuncName = strconv.Itoa(int(t.FuncOID))
			slog.Warn("the function of a trigger does not exist; firing the trigger raises an error", "trigger", t.Name, "table", tbl.Name, "function", t.FuncOID)
		}
		triggers[tbl.OID] = append(triggers[tbl.OID], t)
	}
	for _, tbl := range append(cat.TablesWithTriggers(nsDBOid), withRows...) {
		tbl.Triggers, tbl.InternalTriggers = triggers[tbl.OID], internal[tbl.OID]
	}
	return nil
}

// reloadUserPublicationsFromHeap is B3.3's publication reload — the generic
// heap-scan replacement for the pg_publication half of the retired
// replayPubSubDDLRecords scanner (kinds 50-52; subscription kinds 53-55 stay
// bespoke, pg_subscription being a SHARED catalog for B4). It scans
// pg_publication for base rows and pg_publication_rel for FOR TABLE members
// (prrelid → the qualified table name via cat.LookupTableByOID), then
// registers each into the PubSub registry. Seeds the InMemory TID cache so a
// post-restart ALTER PUBLICATION OWNER updates the base row in place.
func reloadUserPublicationsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, pubsub *catalog.PubSub, clog *transam.CLog, heapDBOid uint32) error {
	return reloadUserPublicationsFromHeapMode(mgr, cat, pubsub, clog, heapDBOid, false)
}

// reloadUserPublicationsFromHeapMode is reloadUserPublicationsFromHeap; with
// prune (a running standby's refresh after replay) it also forgets
// publications the replayed heap no longer holds, so a DROP PUBLICATION on the
// primary reaches the standby's walsenders. M0149-0039.
func reloadUserPublicationsFromHeapMode(mgr *storage.Manager, cat *catalog.InMemory, pubsub *catalog.PubSub, clog *transam.CLog, heapDBOid uint32, prune bool) error {
	nsDBOid := catalog.NamespaceDBOid(heapDBOid)
	// Pass 1: member rows, grouped by publication OID.
	membersByPub := map[uint32][]string{}
	colsByPub := map[uint32]map[string][]string{}
	qualsByPub := map[uint32]map[string]string{}
	tableOIDs := map[uint32]map[string]uint32{}
	schemaOIDs := map[uint32]map[string]uint32{}
	note := func(m map[uint32]map[string]uint32, pub uint32, name string, oid uint32) {
		if m[pub] == nil {
			m[pub] = map[string]uint32{}
		}
		m[pub][name] = oid
	}
	type prMember struct {
		oid, pub, rel uint32
		attnums       []int16
		qual          string
	}
	prCols := executor.PGPublicationRelColumnsPG18()
	prRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 6106, Fork: storage.MainFork}
	prRows, err := scanCatalogHeapRows(mgr, prRel, clog, "pg_publication_rel",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(prCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, prCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			qual := ""
			if !decoded[3].IsNull() {
				qual = decoded[3].StringValue()
			}
			return prMember{oid: uint32(decoded[0].Int), pub: uint32(decoded[1].Int), rel: uint32(decoded[2].Int), attnums: int2VectorDatumAttnums(decoded[4]), qual: qual}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range prRows {
		pr := raw.(prMember)
		tbl, ok := cat.LookupTableByOID(pr.rel, nsDBOid)
		if !ok || tbl == nil {
			continue
		}
		membersByPub[pr.pub] = append(membersByPub[pr.pub], tbl.QualifiedName())
		note(tableOIDs, pr.pub, tbl.QualifiedName(), pr.oid)
		if pr.qual != "" {
			// prqual: the row filter's deparsed text (M0149-0059c).
			if qualsByPub[pr.pub] == nil {
				qualsByPub[pr.pub] = map[string]string{}
			}
			qualsByPub[pr.pub][tbl.QualifiedName()] = pr.qual
		}
		if len(pr.attnums) > 0 {
			// prattrs → the column list by attnum (attnum = Ordinal + 1).
			var cols []string
			for _, n := range pr.attnums {
				for _, c := range tbl.Columns {
					if c.Ordinal+1 == int(n) && !c.Dropped {
						cols = append(cols, c.Name)
					}
				}
			}
			if colsByPub[pr.pub] == nil {
				colsByPub[pr.pub] = map[string][]string{}
			}
			colsByPub[pr.pub][tbl.QualifiedName()] = cols
		}
	}

	// Pass 1b: FOR TABLES IN SCHEMA members (pg_publication_namespace,
	// pnnspid → the schema name). M0149-0053a.
	schemasByPub := map[uint32][]string{}
	type pnMember struct{ oid, pub, nsp uint32 }
	pnCols := executor.PGPublicationNamespaceColumnsPG18()
	pnRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 6237, Fork: storage.MainFork}
	pnRows, err := scanCatalogHeapRows(mgr, pnRel, clog, "pg_publication_namespace",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(pnCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, pnCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return pnMember{oid: uint32(decoded[0].Int), pub: uint32(decoded[1].Int), nsp: uint32(decoded[2].Int)}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range pnRows {
		pn := raw.(pnMember)
		if name := cat.SchemaNameForOID(pn.nsp); name != "" {
			schemasByPub[pn.pub] = append(schemasByPub[pn.pub], name)
			note(schemaOIDs, pn.pub, name, pn.oid)
		}
	}

	// Pass 2: base rows.
	pubCols := executor.PGPublicationColumnsPG18()
	pubRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 6104, Fork: storage.MainFork}
	type pubRow struct {
		pub catalog.Publication
		tid storage.ItemPointer
	}
	rows, err := scanCatalogHeapRows(mgr, pubRel, clog, "pg_publication",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(pubCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, pubCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(decoded[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return pubRow{
				pub: catalog.Publication{
					OID:           uint32(decoded[0].Int),
					Name:          decoded[1].StringValue(),
					Owner:         uint32(decoded[2].Int),
					AllTables:     decoded[3].BoolValue(),
					PublishInsert: decoded[4].BoolValue(),
					PublishUpdate: decoded[5].BoolValue(),
					PublishDelete: decoded[6].BoolValue(),

					PublishTruncate: decoded[7].BoolValue(),
					PublishViaRoot:  decoded[8].BoolValue(),

					PublishGeneratedColumns: pubGenColsFromHeap(decoded[9]),
				},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	// pg_publication is per-database, but the registry key is the NAMESPACE
	// db oid, not the storage db oid: NamespaceDBOid folds a "postgres"
	// connection (PostgresDBOid = 5) back onto DefaultDBOid = 1, which is
	// where every live CREATE PUBLICATION registers (resolveDBOid's default,
	// and what dispatch.go's pg_publication lister queries via
	// NamespaceDBOid(ectx.CurrentDatabaseOid)). Stamping the raw cat.DBOID()
	// here filed reloaded rows under 5 and made every publication vanish
	// after a restart — the same mismatch f1e73ce0 fixed for pg_ts_config.
	for _, raw := range rows {
		pr := raw.(pubRow)
		pr.pub.DBOid = nsDBOid
		pr.pub.Tables = membersByPub[pr.pub.OID]
		pr.pub.Columns = colsByPub[pr.pub.OID]
		pr.pub.RowFilters = qualsByPub[pr.pub.OID]
		pr.pub.Schemas = schemasByPub[pr.pub.OID]
		pr.pub.TableRowOIDs = tableOIDs[pr.pub.OID]
		pr.pub.SchemaRowOIDs = schemaOIDs[pr.pub.OID]
		pubsub.CreatePublicationDuringRecovery(&pr.pub)
		cat.SetPublicationHeapTID(pr.pub.OID, catalog.SchemaHeapTID{Block: uint32(pr.tid.Block), Offset: pr.tid.Offset})
	}
	if prune {
		live := make(map[string]bool, len(rows))
		for _, raw := range rows {
			live[raw.(pubRow).pub.Name] = true
		}
		for _, pub := range pubsub.PublicationsForDBOid(nsDBOid) {
			if pub.OID >= catalog.FirstUserOID && !live[pub.Name] {
				pubsub.DropPublicationDuringRecovery(pub.Name, nsDBOid)
			}
		}
	}
	return nil
}

// reloadForeignDataFromHeap is B3.4's foreign-data reload — the generic
// heap-scan replacement for the retired replayForeignServerDDLRecords /
// replayUserMappingDDLRecords scanners (RecordKinds 126-129). It reloads all
// three catalogs in dependency order: pg_foreign_data_wrapper (gained
// durability in B3.4 — none before) → pg_foreign_server (srvfdw OID reversed
// to the FDW name) → pg_user_mapping (umserver OID → server name, umuser OID
// → role name). Options are text[] columns decoded to "{a,b}" and split via
// ParseTextArrayLiteral. Per-database catalogs, so the reload keys under
// DefaultDBOid (the registries' resolveDBOid default), matching live writes.
func reloadForeignDataFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	if err := reloadFdwsFromHeap(mgr, cat, clog, heapDBOid); err != nil {
		return err
	}
	if err := reloadForeignServersFromHeap(mgr, cat, clog, heapDBOid); err != nil {
		return err
	}
	if err := reloadUserMappingsFromHeap(mgr, cat, clog, heapDBOid); err != nil {
		return err
	}
	return reloadForeignTablesFromHeap(mgr, cat, clog, heapDBOid)
}

// reloadForeignTablesFromHeap restores catalog.Table.ForeignServerName /
// ForeignOptions from the pg_foreign_table heap (M0122-0015). It runs LAST in
// reloadForeignDataFromHeap for two reasons: ftserver is reversed through the
// server registry that reloadForeignServersFromHeap just filled, and ftrelid
// is resolved against the user tables loaded earlier by
// loadUserTablesFromHeapForDB (Open calls that well before this pass).
//
// Restoring the field is what restores the pg_foreign_table VIEW as well —
// catalog.PGForeignTableRowsForDBOid renders it from ForeignServerName rather
// than from this heap — and it is what makes the planner's no-handler refusal
// (optimizer.RequireForeignRoutine) reachable after a restart.
func reloadForeignTablesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGForeignTableColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3118, Fork: storage.MainFork}
	type ftRow struct {
		server  string
		options []string
		relid   uint32
	}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_foreign_table",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			// A server that cannot be found must not turn the table into a
			// plain one: any name that no server has makes every use fail.
			server := fmt.Sprintf("%d", uint32(d[1].Int))
			if srv := cat.LookupForeignServerByOID(uint32(d[1].Int)); srv != nil {
				server = srv.Name
			}
			return ftRow{server: server, options: decodeOptions(d[2]), relid: uint32(d[0].Int)}, false, nil
		})
	if err != nil {
		return err
	}
	nsDBOid := catalog.NamespaceDBOid(heapDBOid)
	for _, raw := range rows {
		fr := raw.(ftRow)
		tbl, ok := cat.LookupTableByOID(fr.relid, nsDBOid)
		if !ok || tbl == nil {
			continue
		}
		tbl.ForeignServerName = fr.server
		tbl.ForeignOptions = fr.options
	}
	return nil
}

func decodeOptions(d executor.Datum) []string {
	if lit := d.StringValue(); lit != "" && lit != "{}" {
		return executor.ParseTextArrayLiteral(lit)
	}
	return nil
}

func reloadFdwsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGForeignDataWrapperColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2328, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_foreign_data_wrapper",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.ForeignDataWrapper{
				OID:          uint32(d[0].Int),
				Name:         d[1].StringValue(),
				Owner:        uint32(d[2].Int),
				HandlerOID:   uint32(d[3].Int),
				ValidatorOID: uint32(d[4].Int),
				Options:      decodeOptions(d[6]),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		fdw := raw.(catalog.ForeignDataWrapper)
		fdw.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.RegisterForeignDataWrapperDuringRecovery(fdw)
	}
	return nil
}

func reloadForeignServersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGForeignServerColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 1417, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_foreign_server",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			fdwName := ""
			if fdw := cat.LookupForeignDataWrapperByOID(uint32(d[3].Int)); fdw != nil {
				fdwName = fdw.Name
			}
			text := func(v executor.Datum) *string {
				if v.Kind == executor.KindNull {
					return nil
				}
				s := v.StringValue()
				return &s
			}
			return catalog.ForeignServer{
				OID:     uint32(d[0].Int),
				Name:    d[1].StringValue(),
				Owner:   uint32(d[2].Int),
				FdwName: fdwName,
				Type:    text(d[4]),
				Version: text(d[5]),
				Options: decodeOptions(d[7]),
				DBOid:   catalog.NamespaceDBOid(heapDBOid),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		cat.RegisterForeignServerDuringRecovery(raw.(catalog.ForeignServer))
	}
	return nil
}

func reloadUserMappingsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGUserMappingColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 1418, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_user_mapping",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			server := ""
			if srv := cat.LookupForeignServerByOID(uint32(d[2].Int)); srv != nil {
				server = srv.Name
			}
			return catalog.UserMapping{
				OID:     uint32(d[0].Int),
				UserOID: uint32(d[1].Int),
				SrvName: server,
				Options: decodeOptions(d[3]),
				DBOid:   catalog.NamespaceDBOid(heapDBOid),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		um := raw.(catalog.UserMapping)
		if um.SrvName == "" {
			continue // server gone — dead mapping
		}
		cat.RegisterUserMappingDuringRecovery(um)
	}
	return nil
}

// reloadUserTSDictsFromHeap is B3.5's text-search-dictionary reload — the
// generic heap-scan replacement for the retired replayTSDictDDLRecords
// scanner (RecordKinds 104/105/114/115/116). All six pg_ts_dict columns map
// 1:1 onto UserTSDict (dicttemplate is already an OID, dictinitoption the
// serialized text), so the reload is fully physical; only dictnamespace
// reverses to a schema name for CreateTSDictDuringRecovery. Seeds the TID
// cache so a post-restart ALTER updates the row in place.
func reloadUserTSDictsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGTSDictColumnsPG18()
	type dictRow struct {
		ud  catalog.UserTSDict
		tid storage.ItemPointer
	}
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3600, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_ts_dict",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return dictRow{
				ud: catalog.UserTSDict{
					OID:          uint32(d[0].Int),
					Name:         d[1].StringValue(),
					NamespaceOID: uint32(d[2].Int),
					Owner:        uint32(d[3].Int),
					Template:     uint32(d[4].Int),
					InitOption:   d[5].StringValue(),
				},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		dr := raw.(dictRow)
		schema := cat.SchemaNameForOID(dr.ud.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		dr.ud.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.CreateTSDictDuringRecovery(&dr.ud, schema)
		cat.SetTSDictHeapTID(dr.ud.OID, catalog.SchemaHeapTID{Block: uint32(dr.tid.Block), Offset: dr.tid.Offset})
	}
	return nil
}

// reloadUserTSConfigsFromHeap is B3.6's text-search-configuration reload —
// the generic heap-scan replacement for the retired replayTSConfigDDLRecords
// scanner (RecordKinds 106-113). It reads the base rows from pg_ts_config and
// the mapping rows from pg_ts_config_map (grouped by mapcfg → the config OID,
// token type reversed via TSTokenTypeAlias, dictionaries in mapseqno order),
// assembles each UserTSConfig with its inline Mappings, and registers it via
// CreateTSConfigDuringRecovery. Runs after the pg_ts_dict reload so a
// mapping's mapdict OID is a dictionary the registry already knows (though
// mapdict stays an OID in the mapping regardless). Seeds the base-row TID
// cache for post-restart ALTER RENAME / SET SCHEMA.
func reloadUserTSConfigsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	// Pass 1: config_map rows, grouped by mapcfg then token type.
	mapRowsByCfg := map[uint32]map[int32]map[int32]uint32{} // cfgOID → tokType → seqno → dictOID
	mapCols := executor.PGTSConfigMapColumnsPG18()
	mapRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3603, Fork: storage.MainFork}
	mapRows, err := scanCatalogHeapRows(mgr, mapRel, clog, "pg_ts_config_map",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(mapCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, mapCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return d, false, nil
		})
	if err != nil {
		return err
	}
	// Only the live rows: the scan decodes a row before it checks it.
	for _, raw := range mapRows {
		d := raw.(executor.Row)
		cfgOID, tokType := uint32(d[0].Int), int32(d[1].Int)
		if mapRowsByCfg[cfgOID] == nil {
			mapRowsByCfg[cfgOID] = map[int32]map[int32]uint32{}
		}
		if mapRowsByCfg[cfgOID][tokType] == nil {
			mapRowsByCfg[cfgOID][tokType] = map[int32]uint32{}
		}
		mapRowsByCfg[cfgOID][tokType][int32(d[2].Int)] = uint32(d[3].Int)
	}

	// Pass 2: base rows.
	cfgCols := executor.PGTSConfigColumnsPG18()
	cfgRel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3602, Fork: storage.MainFork}
	type cfgRow struct {
		uc  catalog.UserTSConfig
		tid storage.ItemPointer
	}
	rows, err := scanCatalogHeapRows(mgr, cfgRel, clog, "pg_ts_config",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cfgCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cfgCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return cfgRow{
				uc: catalog.UserTSConfig{
			OID:          uint32(d[0].Int),
			Name:         d[1].StringValue(),
			NamespaceOID: uint32(d[2].Int),
			Owner:        uint32(d[3].Int),
			Parser:       uint32(d[4].Int),
			Mappings:     buildTSConfigMappings(mapRowsByCfg[uint32(d[0].Int)]),
			DBOid:        catalog.NamespaceDBOid(heapDBOid),
		},
				tid: tid,
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		cr := raw.(cfgRow)
		schema := cat.SchemaNameForOID(cr.uc.NamespaceOID)
		if schema == "" {
			schema = "public"
		}
		cat.CreateTSConfigDuringRecovery(&cr.uc, schema)
		cat.SetTSConfigHeapTID(cr.uc.OID, catalog.SchemaHeapTID{Block: uint32(cr.tid.Block), Offset: cr.tid.Offset})
	}
	return nil
}

// buildTSConfigMappings turns the (tokType → seqno → dictOID) map for one
// configuration into the inline TSConfigMapping slice, ordering dictionaries
// by mapseqno and token types by their numeric value.
func buildTSConfigMappings(byTok map[int32]map[int32]uint32) []catalog.TSConfigMapping {
	if len(byTok) == 0 {
		return nil
	}
	tokTypes := make([]int32, 0, len(byTok))
	for tt := range byTok {
		tokTypes = append(tokTypes, tt)
	}
	sort.Slice(tokTypes, func(i, j int) bool { return tokTypes[i] < tokTypes[j] })
	out := make([]catalog.TSConfigMapping, 0, len(tokTypes))
	for _, tt := range tokTypes {
		alias := catalog.TSTokenTypeAlias(int(tt))
		if alias == "" {
			continue
		}
		bySeq := byTok[tt]
		seqs := make([]int32, 0, len(bySeq))
		for s := range bySeq {
			seqs = append(seqs, s)
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		dicts := make([]uint32, 0, len(seqs))
		for _, s := range seqs {
			dicts = append(dicts, bySeq[s])
		}
		out = append(out, catalog.TSConfigMapping{TokenType: alias, DictOIDs: dicts})
	}
	return out
}

// reloadUserLanguagesFromHeap restores the languages of CREATE LANGUAGE.
func reloadUserLanguagesFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGLanguageColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2612, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_language",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			d := make(executor.Row, len(cols))
			err := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil)
			return d, false, err
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		d := raw.(executor.Row)
		if uint32(d[0].Int) < catalog.FirstUserOID {
			continue
		}
		cat.RestoreUserLanguage(&catalog.UserLanguage{
			DBOid: heapDBOid, OID: uint32(d[0].Int), Name: d[1].StringValue(), Owner: uint32(d[2].Int), Trusted: d[4].BoolValue(),
			Handler: uint32(d[5].Int), Inline: uint32(d[6].Int), Validator: uint32(d[7].Int),
		})
	}
	return nil
}

// reloadUserAccessMethodsFromHeap is B3.7's access-method reload — the
// generic heap-scan replacement for the retired replayAccessMethodDDLRecords
// scanner (RecordKinds 70/71). It seq-scans the pg_am heap (no index exists;
// see sys_pg_am.go), skips the built-in rows (oid < FirstUserOID), and
// re-registers each user access method. amtype and amhandler are stored
// directly (char / pg_proc OID).
func reloadUserAccessMethodsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGAccessMethodColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 2601, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_am",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			d := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			if uint32(d[0].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return catalog.AccessMethod{
				OID:        uint32(d[0].Int),
				Name:       d[1].StringValue(),
				HandlerOID: uint32(d[2].Int),
				AMType:     d[3].StringValue(),
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		am := raw.(catalog.AccessMethod)
		am.DBOid = catalog.NamespaceDBOid(heapDBOid)
		cat.RegisterAccessMethodDuringRecovery(&am)
	}
	return nil
}

// reloadUserExtensionsFromHeap (M0130-S3) is the pg_extension reload —
// reconstructs the in-memory runtime extension registry after a restart.
// pg_extension is per-database, so this scans base/<DBOID()>/3079 (the
// bootstrap postgres/template1 shared scope, attributed "postgres") plus
// base/<oid>/3079 of every registered user database (M0119-0006bs) —
// installs made while connected to a CREATE DATABASE'd database journal
// into that database's own heap dir and would otherwise vanish on
// restart. Runs after reloadDatabasesFromHeap so cat.ListDatabases() is
// populated. Each row maps onto the catalog extensionRow.
func reloadUserExtensionsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	if err := reloadUserExtensionsFromHeapForDB(mgr, cat, clog, cat.DBOID(), "postgres"); err != nil {
		return err
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := reloadUserExtensionsFromHeapForDB(mgr, cat, clog, dbOid, dbName); err != nil {
			return err
		}
	}
	return nil
}

// reloadUserExtensionsFromHeapForDB scans base/<heapDBOid>/3079 and
// re-registers each live row scoped to dbName. A missing/empty heap is a
// no-op.
func reloadUserExtensionsFromHeapForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32, dbName string) error {
	extCols := executor.PGExtensionColumnsPG18()
	rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3079, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_extension",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			decoded := make(executor.Row, len(extCols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, extCols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
				return nil, false, derr
			}
			return catalog.Extension{
				OID:          uint32(decoded[0].Int),
				Name:         decoded[1].StringValue(),
				Owner:        uint32(decoded[2].Int),
				NamespaceOID: uint32(decoded[3].Int),
				Relocatable:  decoded[4].BoolValue(),
				Version:      decoded[5].StringValue(),
				Database:     dbName,
			}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		e := raw.(catalog.Extension)
		if old, ok := cat.LookupExtension(e.Name, dbName); ok {
			// plpgsql, which every database starts with.
			cat.UpdateExtension(old.OID, dbName, func(x *catalog.Extension) { *x = e })
		} else if _, err := cat.CreateExtension(e); err != nil {
			return err
		}
	}
	return reloadExtensionMembersFromHeap(mgr, cat, clog, heapDBOid)
}

// reloadExtensionMembersFromHeap reads the pg_depend rows that make objects
// members of an extension. initdb's own are known to the catalog.
func reloadExtensionMembersFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, heapDBOid uint32) error {
	cols := executor.PGDependColumnsPG18()
	type member struct {
		obj catalog.ObjectAddress
		ext uint32
	}
	rows, err := scanOwnAndLegacyCatalogRows(mgr, cat, clog, heapDBOid, 2608, "pg_depend",
		func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
			decoded := make(executor.Row, len(cols))
			if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil); derr != nil {
				return nil, false, derr
			}
			if decoded[6].StringValue() != "e" || uint32(decoded[1].Int) < catalog.FirstUserOID {
				return nil, false, errSkipBuiltinRow
			}
			return member{catalog.ObjectAddress{Class: uint32(decoded[0].Int), OID: uint32(decoded[1].Int)}, uint32(decoded[4].Int)}, false, nil
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		m := raw.(member)
		cat.SetExtensionMember(catalog.NamespaceDBOid(heapDBOid), m.obj, m.ext)
	}
	return nil
}

// readSequencePageTuple reads a sequence relation's block 0 tuple
// (FormData_pg_sequence_data: last_value int8, log_cnt int8, is_called
// bool), as read_seq_tuple does.
func readSequencePageTuple(mgr *storage.Manager, rel storage.RelFileNode, page storage.Page) (last, logCnt int64, called, ok bool) {
	if n, err := mgr.NBlocks(rel); err != nil || n == 0 {
		return 0, 0, false, false
	}
	if err := mgr.ReadBlock(rel, 0, page); err != nil {
		return 0, 0, false, false
	}
	ht, err := storage.PageGetHeapTuple(page, 1)
	if err != nil || len(ht.Data) < 17 {
		return 0, 0, false, false
	}
	return int64(binary.LittleEndian.Uint64(ht.Data[0:8])), int64(binary.LittleEndian.Uint64(ht.Data[8:16])), ht.Data[16] != 0, true
}

// RefreshSequenceAfterReplay is seq_redo's visible effect on a running
// standby: after XLOG_SEQ_LOG rebuilt the sequence page of rel, the
// sequence's counter is taken from that page, so SELECT * FROM seq and
// pg_sequence_last_value show what PG's standby reads from the buffer. A
// sequence not registered yet (created in a transaction still open) is
// picked up by the catalog refresh at its commit. M0149-0077a.
func (r *Runtime) RefreshSequenceAfterReplay(rel storage.RelFileNode) {
	cat, ok := r.Catalog.(*catalog.InMemory)
	if !ok || cat == nil || r.StorageMgr == nil {
		return
	}
	tbl, dbOid, ok := cat.LookupTableByOIDAllDBs(cat.RelidByRelfilenumber(rel))
	if !ok || tbl == nil || !tbl.IsSequence {
		return
	}
	name := tbl.Name
	if tbl.Schema != "" && tbl.Schema != "public" {
		name = tbl.Schema + "." + tbl.Name
	}
	page := make(storage.Page, storage.BlockSize)
	rel.Fork = storage.MainFork
	if last, logCnt, called, ok := readSequencePageTuple(r.StorageMgr, rel, page); ok {
		executor.SetSequencePageState(name, last, logCnt, called, dbOid)
	}
}

// RefreshFrozenIDsAfterReplay takes over relfrozenxid and relminmxid of the
// pg_class row at line, which a VACUUM on the primary changed in place.
func (r *Runtime) RefreshFrozenIDsAfterReplay(tag storage.BufferTag, line uint16) {
	cat, ok := r.Catalog.(*catalog.InMemory)
	if !ok || cat == nil || r.StorageMgr == nil {
		return
	}
	page := make(storage.Page, storage.BlockSize)
	if err := r.StorageMgr.ReadBlock(tag.Rel, tag.Block, page); err != nil {
		slog.Warn("cannot read pg_class", "err", err)
		return
	}
	row, err := storage.PageGetHeapTuple(page, line)
	if err != nil {
		return // changed since by a later record of the same page
	}
	if oid, ids, ok := executor.ClassFrozenIDs(row.Data); ok {
		if tbl, _, ok := cat.LookupTableByOIDAllDBs(oid); ok {
			tbl.RelFrozenXID, tbl.RelMinMXID = ids.XID, ids.Multi
		}
	}
}

// RefreshAllCatalogsAfterReplay refreshes every database's catalog after
// archive recovery replayed WAL past what initdb.Open loaded: relations
// created after the backup started (042's canary) exist only in the
// replayed catalog heaps. template0 never changes and is skipped. M0149-0021.
func (r *Runtime) RefreshAllCatalogsAfterReplay() error {
	cat, ok := r.Catalog.(*catalog.InMemory)
	if !ok || cat == nil {
		return nil
	}
	for _, name := range cat.ListDatabases() {
		if name == "template0" {
			continue
		}
		oid, ok := cat.ResolveDatabaseOid(name)
		if !ok {
			continue
		}
		if err := r.RefreshCatalogAfterReplay(oid); err != nil {
			return fmt.Errorf("database %q: %w", name, err)
		}
	}
	return r.RefreshCatalogAfterReplay(0)
}

// RefreshCatalogAfterReplay is the running standby's relcache invalidation:
// after a replayed commit changed database dbOid's system catalogs, it reloads
// that database's user tables from the replayed pg_class/pg_attribute heaps,
// registering relations the primary created since the standby started.
// Registration is idempotent (TryRegisterUserTable), so tables already known
// are left as they are. M0149-0010a.
func (r *Runtime) RefreshCatalogAfterReplay(dbOid uint32) error {
	cat, ok := r.Catalog.(*catalog.InMemory)
	if !ok || cat == nil || r.StorageMgr == nil {
		return nil
	}
	var clog *transam.CLog
	if r.TxnMgr != nil {
		clog = r.TxnMgr.CLog()
	}
	// A replayed pg_database change (shared, key 0) refreshes the database
	// list: CREATE DATABASE / DROP DATABASE on the primary (M0149-0032f).
	if dbOid == 0 {
		if err := reloadCommentsFromHeap(r.StorageMgr, cat, clog, 0, true); err != nil {
			return err
		}
		if err := reloadDatabasesFromHeapMode(r.StorageMgr, cat, clog, true); err != nil {
			return err
		}
		return reloadParameterACLs(r.StorageMgr, cat, clog, true)
	}
	heapDB := storage.StorageDBOid(dbOid)
	// Schemas first: a relation the primary created in a new schema
	// resolves its namespace when the table reload registers it
	// (M0149-0032d).
	if err := reloadUserSchemasFromHeapForDBMode(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	nsDB := dbOid
	if heapDB == storage.StorageDBOid(cat.DBOID()) {
		heapDB, nsDB = cat.DBOID(), 0
	} else {
		heapDB = dbOid
	}
	if err := reloadUserTypesFromHeap(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	if err := loadUserTablesFromHeapForDBMode(r.StorageMgr, cat, clog, heapDB, nsDB, true); err != nil {
		return err
	}
	// Event triggers follow the replayed pg_event_trigger heap
	// (M0149-0077h).
	if err := reloadUserEventTriggersFromHeapMode(r.StorageMgr, cat, clog, true); err != nil {
		return err
	}
	// Routines the primary created or dropped (M0149-0032a).
	if err := reloadUserRoutinesFromHeapForDBMode(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	if err := reloadTriggersFromHeap(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	// Publications the primary created or dropped, so the standby's
	// logical walsenders see them (035 subscribes to the standby;
	// M0149-0039).
	if r.PubSub != nil {
		if err := reloadUserPublicationsFromHeapMode(r.StorageMgr, cat, r.PubSub, clog, heapDB, true); err != nil {
			return err
		}
	}
	// Sequences the primary created register here, with their counters
	// from the replayed pages (M0149-0077a); known ones are left to the
	// sequence replay hook.
	if err := reloadSequencesFromHeapMode(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	if err := reloadCommentsFromHeap(r.StorageMgr, cat, clog, heapDB, true); err != nil {
		return err
	}
	// GRANT and REVOKE on the primary (M0146-0161).
	return reloadObjectACLsForDB(r.StorageMgr, cat, clog, heapDB, true)
}

// pubGenColsFromHeap reads pg_publication.pubgencols; a row written before
// goopg journaled it (9 attributes) reads NULL and means 'n'.
func pubGenColsFromHeap(d executor.Datum) byte {
	if d.IsNull() {
		return 'n'
	}
	if v := d.StringValue(); v == "s" {
		return 's'
	}
	return 'n'
}

// int2VectorDatumAttnums decodes an int2vector cell (pg_publication_rel.
// prattrs). The heap decode yields the array body without its varlena
// header — ndim(4) dataoffset(4) elemtype(4) dim(4) lbound(4), then the
// int2 values; a blob that still carries the 4-byte varlena header, or the
// "1 2 3" text form, is accepted too. NULL is nil.
func int2VectorDatumAttnums(d executor.Datum) []int16 {
	if d.IsNull() {
		return nil
	}
	var b []byte
	if d.Kind == executor.KindBytes {
		b = d.BytesValue()
	} else {
		b = []byte(d.StringValue())
	}
	hdr := -1
	switch {
	case len(b) >= 20 && binary.LittleEndian.Uint32(b[0:4]) == 1 && binary.LittleEndian.Uint32(b[8:12]) == 21:
		hdr = 20
	case len(b) >= 24 && binary.LittleEndian.Uint32(b[4:8]) == 1 && binary.LittleEndian.Uint32(b[12:16]) == 21:
		hdr = 24
	}
	if hdr > 0 {
		n := int(binary.LittleEndian.Uint32(b[hdr-8 : hdr-4]))
		out := make([]int16, 0, n)
		for i := 0; i < n && hdr+2*i+2 <= len(b); i++ {
			out = append(out, int16(binary.LittleEndian.Uint16(b[hdr+2*i:])))
		}
		return out
	}
	var out []int16
	for _, f := range strings.Fields(string(b)) {
		if v, err := strconv.Atoi(f); err == nil {
			out = append(out, int16(v))
		}
	}
	return out
}

// oidVectorOf decodes an oidvector value (PG's ArrayType bytes, with or without
// the varlena header).
func oidVectorOf(d executor.Datum) []uint32 {
	if d.IsNull() {
		return nil
	}
	b := []byte(d.StringValue())
	if d.Kind == executor.KindBytes {
		b = d.BytesValue()
	}
	for _, hdr := range []int{20, 24} {
		if len(b) < hdr || binary.LittleEndian.Uint32(b[hdr-20:]) != 1 || binary.LittleEndian.Uint32(b[hdr-12:]) != 26 {
			continue
		}
		n := int(binary.LittleEndian.Uint32(b[hdr-8:]))
		if len(b) < hdr+4*n {
			return nil
		}
		out := make([]uint32, n)
		for i := range out {
			out[i] = binary.LittleEndian.Uint32(b[hdr+4*i:])
		}
		return out
	}
	var out []uint32
	for _, f := range strings.Fields(string(b)) {
		if v, err := strconv.ParseUint(f, 10, 32); err == nil {
			out = append(out, uint32(v))
		}
	}
	return out
}

// loadPartitionKeysFromHeap restores every partitioned table's key from its
// pg_partitioned_table heap row, in each database. M0149-0061k.
func loadPartitionKeysFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	dbs := []uint32{catalog.DefaultDBOid}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid || dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		dbs = append(dbs, dbOid)
	}
	cols := executor.PGPartitionedTableColumnsPG18()
	for _, heapDBOid := range dbs {
		type keyRow struct {
			rel uint32
			key executor.StoredPartitionKey
		}
		rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 3350, Fork: storage.MainFork}
		rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_partitioned_table",
			func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
				natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
				decoded := make(executor.Row, len(cols))
				if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
					return nil, false, derr
				}
				def := ""
				if !decoded[7].IsNull() {
					def = decoded[7].StringValue()
				}
				return keyRow{rel: uint32(decoded[0].Int), key: executor.StoredPartitionKey{
					Strategy: decoded[1].StringValue(), Attnums: int2VectorDatumAttnums(decoded[4]),
					Class: oidVectorOf(decoded[5]), Collation: oidVectorOf(decoded[6]), Exprs: def}}, false, nil
			})
		if err != nil {
			return err
		}
		for _, r := range rows {
			kr := r.(keyRow)
			tbl, _, ok := tableOfHeapRow(cat, kr.rel, heapDBOid)
			if !ok || tbl == nil {
				continue
			}
			executor.LoadPartitionKey(cat, tbl, kr.key)
		}
	}
	return nil
}

// reloadSubscriptionRelsFromHeap restores the tablesync state machine
// (PubSub subscription rels) from pg_subscription_rel (base/<db>/6102),
// scanning each subscription database's heap once. Rows of a subscription
// that no longer exists are ignored. M0149-0061m.
func reloadSubscriptionRelsFromHeap(mgr *storage.Manager, pubsub *catalog.PubSub, clog *transam.CLog) error {
	byOID := map[uint32]*catalog.Subscription{}
	dbs := map[uint32]bool{}
	for _, sub := range pubsub.Subscriptions() {
		byOID[sub.OID] = sub
		dbs[catalog.NamespaceDBOid(sub.DBOid)] = true
	}
	cols := executor.PGSubscriptionRelColumnsPG18()
	for heapDBOid := range dbs {
		rel := storage.RelFileNode{DBOid: heapDBOid, RelOid: 6102, Fork: storage.MainFork}
		rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_subscription_rel",
			func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
				natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
				decoded := make(executor.Row, len(cols))
				if derr := executor.DecodeRowIntoMctxPGTuple(decoded, cols, ht.Data, ht.Bitmap, natts, nil); derr != nil {
					return nil, false, derr
				}
				sr := catalog.SubscriptionRel{
					SubID:  uint32(decoded[0].Int),
					RelOID: uint32(decoded[1].Int),
					State:  decoded[2].StringValue(),
				}
				if !decoded[3].IsNull() {
					sr.LSN = parseTextLSN(decoded[3].StringValue())
				}
				return sr, false, nil
			})
		if err != nil {
			return err
		}
		for _, r := range rows {
			sr := r.(catalog.SubscriptionRel)
			sub, ok := byOID[sr.SubID]
			if !ok || catalog.NamespaceDBOid(sub.DBOid) != heapDBOid {
				continue
			}
			pubsub.RestoreSubscriptionRel(sr)
		}
	}
	return nil
}

// parseTextLSN parses pg_lsn's "X/Y" text form (0 on a malformed value).
func parseTextLSN(s string) uint64 {
	hi, lo, ok := strings.Cut(s, "/")
	if !ok {
		return 0
	}
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if err1 != nil || err2 != nil {
		return 0
	}
	return h<<32 | l
}

// reloadSubOrigin is pg_subscription.suborigin from a reloaded row: "any"
// (the default) is kept as "". M0149-0062a.
func reloadSubOrigin(decoded executor.Row) string {
	if len(decoded) <= 17 || decoded[17].IsNull() {
		return ""
	}
	if o := strings.ToLower(decoded[17].StringValue()); o != "any" {
		return o
	}
	return ""
}
