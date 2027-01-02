package initdb

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
)

// xidStatus is the commit log as the loaders of the catalog heaps ask it.
type xidStatus interface {
	GetStatus(xid storage.TransactionID) transam.TxnStatus
}

// replayedStatus is the commit log of a running standby. Transactions of the
// primary are in progress there: what they have inserted is not in the catalog
// yet, and what they have deleted still is. At a start such a transaction has
// ended, by a crash.
type replayedStatus struct {
	*transam.CLog
	nothing map[skippedPage]storage.LSN
}

func (s replayedStatus) GetStatus(xid storage.TransactionID) transam.TxnStatus {
	if xid != storage.InvalidTransactionID && xid < storage.FirstNormalTransactionID {
		return transam.TxnStatusCommitted
	}
	return s.CLog.GetStatus(xid)
}

// skippedPage is a page of a catalog on which a loader found nothing that it
// needs, at the LSN in replayedStatus.nothing. Most pages hold only what initdb
// has made, and decoding them would take most of the time of a refresh.
type skippedPage struct {
	loader string
	decode uintptr // tells apart two loaders of one name
	rel    storage.RelFileNode
	blk    storage.BlockNumber
}

// settled reports whether the transactions in the header have ended.
func (s replayedStatus) settled(h *storage.HeapTupleHeader) bool {
	ended := func(xid storage.TransactionID) bool {
		st := s.GetStatus(xid)
		return st == transam.TxnStatusCommitted || st == transam.TxnStatusAborted
	}
	return (storage.HeapXminIsFrozen(h.Infomask) || ended(h.Xmin)) && (h.Xmax == storage.InvalidTransactionID || ended(h.Xmax))
}

// catalogLoader fills a new catalog from the catalog heaps: at the start of the
// server and, on a running standby, after a replayed commit that changed them.
type catalogLoader struct {
	dataDir  string
	mgr      *storage.Manager
	pool     *storage.Pool
	cat      *catalog.InMemory
	clog     xidStatus
	pubsub   *catalog.PubSub
	timeZone string

	// sequences is set on a running standby and given the names of all.
	sequences map[uint32]map[string]bool
}

func (l *catalogLoader) running() bool { return l.sequences != nil }

// loadRelations loads schemas, types, relations and what belongs to them, roles
// and databases.
func (l *catalogLoader) loadRelations() error {
	abs, mgr, pool, cat, clog := l.dataDir, l.mgr, l.pool, l.cat, l.clog
	// Register system catalog heap tables (pg_type, pg_attribute) if their
	// relfiles exist. Safe to skip on old clusters without the M0030-0001 relfiles.
	if err := loadSystemCatalogsIfPresent(abs, cat); err != nil {
		return fmt.Errorf("goopg: system catalog load: %w", err)
	}
	// fix-05 (analysis/perf-optimize2): the ~30 catalog-recovery passes below
	// each scan the entire pg_wal for their own record kinds. The WAL is
	// immutable here (the writer starts only after recovery), so memoize the
	// decode: read+decode the WAL once and share it across every pass instead
	// of ~20 full re-reads (the dominant startup allocation). Bracketed tightly
	// around the recovery block; the deferred End is a safety net for the error
	// return paths, and an explicit End (below, after the last pass) frees the
	// decoded records promptly.

	// B1.1 (doc 02c §1): restore user-created schemas from the pg_namespace
	// HEAP — the generic reload replacing the retired replaySchemaDDLRecords
	// scanner (schema DDL now journals real heap rows; RecordKinds
	// 34/35/100/101 are gone). Still runs BEFORE loadUserTablesFromHeap /
	// loadUserIndexesFromHeap so those passes can reverse-map a recovered
	// pg_class.relnamespace OID back to the schema name (cat.SchemaNameForOID).
	if err := reloadUserSchemasFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_namespace reload: %w", err)
	}
	// B4.1e: restore user (in-place) tablespaces from the pg_tablespace SHARED
	// heap (global/1213), replacing the retired replayTablespaceDDLRecords WAL
	// scan (RecordKinds 124/125). Must run before loadUserTablesFromHeap /
	// loadUserIndexesFromHeap reconstruct their (now-durable) reltablespace
	// OIDs, so a table/index pointing at a user tablespace doesn't transiently
	// look orphaned.
	if err := reloadUserTablespacesFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_tablespace reload: %w", err)
	}
	// B3.4: the foreign-data trio (pg_foreign_data_wrapper / pg_foreign_server
	// / pg_user_mapping) reloads from its HEAPS below, near the other
	// B-phase reloads — after the role registry loads, so a user mapping's
	// umuser OID reverses to a role name. Replaced replayForeignServerDDL
	// Records / replayUserMappingDDLRecords (kinds 126-129, retired).
	// B3.1: transforms reload from the pg_transform HEAP (generic scan, doc
	// 02a §2) — replaced replayTransformDDLRecords' bespoke WAL scan (kinds
	// 36/37, retired). Order relative to schema replay does not matter —
	// transforms are keyed by (type, language), not by schema OID.
	if err := reloadUserTransformsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		return fmt.Errorf("goopg: pg_transform reload: %w", err)
	}
	// DU-002 restart-persistence follow-up: restore CREATE/DROP CAST objects
	// (pg_cast) from the WAL the same way. Order relative to transform/schema
	// replay does not matter — casts are keyed by (source type, target
	// type), not by schema OID.
	// B2.2 slice 4: the conversion replay that historically ran here moved
	// to reloadUserConversionsFromHeap (after the routines reload — the
	// conproc name fallback re-derives from the routines registry); kinds
	// 40/41/130-132 retired.
	// B3.5: text search dictionaries reload from the pg_ts_dict HEAP (generic
	// scan, doc 02a §2) — replaced replayTSDictDDLRecords' bespoke WAL scan
	// (kinds 104/105/114/115/116, retired). Schema-scoped, so this runs after
	// replaySchemaDDLRecords above has repopulated the schema OID map. (Text
	// search CONFIGURATION — pg_ts_config/config_map, kinds 106-113 — stays on
	// its bespoke records below until B3.6.)
	// M0110-0001o: user text search parsers and templates, before the
	// dictionaries and configurations that name them.
	if err := reloadUserTSParsersAndTemplatesFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		return fmt.Errorf("goopg: pg_ts_parser / pg_ts_template reload: %w", err)
	}
	if err := reloadUserTSDictsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		return fmt.Errorf("goopg: pg_ts_dict reload: %w", err)
	}
	// B3.6: text search configurations reload from the pg_ts_config +
	// pg_ts_config_map HEAPS (generic scan) — replaced replayTSConfigDDLRecords
	// (kinds 106-113, retired). Runs after the pg_ts_dict reload above so a
	// mapping's mapdict references a known dictionary; schema-scoped, so it
	// also runs after replaySchemaDDLRecords.
	if err := reloadUserTSConfigsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		return fmt.Errorf("goopg: pg_ts_config reload: %w", err)
	}
	// B2.2 slice 4: the collation replay that historically ran here moved to
	// reloadUserCollationsFromHeap (grouped with the other B-phase heap
	// reloads); kinds 42-45/93 retired.
	// B2.2 slice 2: the aggregate replay that historically ran here moved
	// to reloadUserAggregatesFromHeap (after the routines reload below) —
	// kinds 46-49 retired.

	// Load user tables from the pg_class/pg_attribute heap files (M0030-0003).
	// This is the sole catalog recovery path: DDL writes rows here via
	// syncTableToCatalogHeap, and WAL replay restores them after a crash.
	// Safe on old clusters — skips if pg_class relfile is absent.
	// The clog is passed to filter rows whose xmin was never committed (M0030-0007).
	//
	// M0141-S2a-fix2r-c / M0146-0151: the M0114 JSON fast-start cache that
	// used to pre-empt this scan is retired. It stored each column's type
	// as a bare name, so a cache-hit restart registered every table without
	// its typmods, array flags, identity, tablespace or database: an int4[]
	// column read back as a scalar, char(n) lost its length, and the
	// planner sized TPC-DS char(16) at 32 bytes. PG reads user relations
	// from the catalogs every time (pg_internal.init caches only the nailed
	// system relations). A cache file an older binary left is removed.
	if abs != "" && !l.running() {
		UnlinkCatalogCache(abs, cat.DBOID())
	}
	// Role/auth restart persistence (B4.5, was root-0021): reload the catalog
	// role registry from the pg_authid heap (global/1260). Roles now journal
	// as real XLOG_HEAP_INSERT/DELETE on 1260 (redo reconstructs the page
	// before this runs), so a generic heap scan through the buffer pool — the
	// same crash-consistent path B4.1-B4.4 use — replaces the retired raw-file
	// LoadRolesFromAuthidHeap + WAL-tail replayRoleDDLRecords (kinds 67/68/72).
	//
	// Roles come before the user tables.
	if err := reloadRolesFromAuthidHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_authid reload: %w", err)
	}

	// Collations come before the types: an attribute of a composite type names
	// its collation by OID (P0-E26). They need the schemas only.
	if err := reloadUserCollationsFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
		return fmt.Errorf("goopg: pg_collation reload: %w", err)
	}
	if cat != nil {
		if err := reloadUserTypesFromHeap(mgr, cat, clog, cat.DBOID()); err != nil {
			return fmt.Errorf("goopg: user types: %w", err)
		}
	}
	if err := loadUserTablesFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: user table heap load: %w", err)
	}

	// M0106-0013: after loading user tables from heap, advance the OID
	// counter past every OID seen in the heap pages. This ensures the
	// counter never re-uses an OID already present on disk.
	// The pg_control read earlier covers the checkpoint-based advance;
	// this covers the residual gap between the last checkpoint and the crash.
	for _, tbl := range cat.AllTables() {
		if tbl.OID >= catalog.FirstUserOID {
			cat.AdvanceNextOIDPast(tbl.OID)
		}
	}

	// B4.6 Stage 3 (was M0054-0001): reload the database registry from the
	// pg_database heap (global/1262). CREATE/DROP DATABASE now journal a real
	// pg_database heap row (Stage 1) + an RM_DBASE XLOG_DBASE_CREATE_WAL_LOG /
	// DROP record for the physical directory (redo'd by physical replay above),
	// so a generic heap scan through the buffer pool — the same crash-consistent
	// path B4.1-B4.5 use — replaces the retired goopg-private
	// replayDatabaseDDLRecords (RecordKinds 18/19). Must run before
	// loadUserTablesFromHeap (the source of the per-DB dbOid list).
	if err := reloadDatabasesFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_database reload: %w", err)
	}

	// Per-database schemas, as soon as the database list exists. The earlier
	// reloadUserSchemasFromHeap could only read the connecting catalog's own
	// pg_namespace heap, because it has to run before the ts_dict/ts_config
	// passes that resolve schema OIDs — which is before this point. Without
	// this second pass a CREATE SCHEMA inside a CREATE DATABASEd database
	// disappears across a restart.
	if err := ReloadUserDatabaseSchemasFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: per-database pg_namespace reload: %w", err)
	}
	// System relations REINDEX moved to a new relfilenode (M0095-0004n2e1).
	if err := ReloadCatalogRelFileNodes(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: catalog relfilenode reload: %w", err)
	}

	// M0122-0007 4e follow-up 39: load each distinct-dbOid database's user
	// tables from its OWN per-database pg_class/pg_attribute heap
	// (base/<dbOid>/1259|1249, written by syncTableToCatalogHeap's
	// tableCatalogHeapDBOid routing) into that database's catalog namespace.
	// Must run after replayDatabaseDDLRecords (the database registry is the
	// source of the dbOid list) and before the view/matview/column-default
	// replay passes below (they restore state onto these tables by OID).
	// Bootstrap rows (postgres/template0/template1) report DatabaseOid 0 and
	// are skipped, as is the shared DefaultDBOid namespace and the detected
	// mirror DBOID (both already loaded above). Runs regardless of the M0114
	// catalog-cache fast path — the cache only snapshots cat.DBOID()'s tables.
	// template1 owns its own catalog namespace and storage directory
	// (catalog.Template1NamespaceDBOid, base/2) instead of sharing postgres'
	// DefaultDBOid one (0119-0006bv, Option A). A cluster initialised before
	// that has no base/2: lay down the same template0 catalog image a CREATE
	// DATABASE gets. Idempotent — existing files are never overwritten.
	if abs != "" && !l.running() {
		if err := CreatePerDatabaseScaffolding(abs, catalog.Template1NamespaceDBOid); err != nil {
			return fmt.Errorf("goopg: template1 scaffolding: %w", err)
		}
	}
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		// The attributes of a composite type name their collation by OID.
		if err := reloadUserCollationsFromHeap(mgr, cat, clog, dbOid); err != nil {
			return fmt.Errorf("goopg: collations (db %q oid %d): %w", dbName, dbOid, err)
		}
		if err := reloadUserTypesFromHeap(mgr, cat, clog, dbOid); err != nil {
			return fmt.Errorf("goopg: user types (db %q oid %d): %w", dbName, dbOid, err)
		}
		if err := loadUserTablesFromHeapForDB(mgr, cat, clog, dbOid, dbOid); err != nil {
			return fmt.Errorf("goopg: user table heap load (db %q oid %d): %w", dbName, dbOid, err)
		}
	}

	// The kinds read above for the connecting database, before the database list
	// existed. A configuration's mappings name its dictionaries. M0146-0160.
	if err := forEachUserDatabase(cat, func(heapDBOid uint32) error {
		for _, reload := range []func(*storage.Manager, *catalog.InMemory, xidStatus, uint32) error{
			reloadUserTransformsFromHeap, reloadUserTSDictsFromHeap, reloadUserTSConfigsFromHeap,
		} {
			if err := reload(mgr, cat, clog, heapDBOid); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("goopg: per-database catalog reload: %w", err)
	}

	// M0143-0002f: register each distinct-dbOid database's OWN
	// pg_type/pg_attribute heap tables (base/<dbOid>/1247|1249) into that
	// database's catalog namespace, mirroring the loadUserTablesFromHeapForDB
	// loop directly above. Must run here (after reloadDatabasesFromHeap
	// populated cat.ListDatabases(), the source of the per-DB dbOid list) —
	// loadSystemCatalogsIfPresent's call further up in this function only
	// covers the shared DefaultDBOid pass, since ListDatabases() is still
	// empty at that point on every restart.
	for _, dbName := range cat.ListDatabases() {
		dbOid := cat.DatabaseOid(dbName)
		if dbOid == 0 || dbOid == catalog.DefaultDBOid ||
			dbOid == catalog.PostgresDBOid || dbOid == cat.DBOID() {
			continue
		}
		if err := loadSystemCatalogsIfPresentForDB(abs, cat, dbOid, dbOid); err != nil {
			return fmt.Errorf("goopg: system catalog load (db %q oid %d): %w", dbName, dbOid, err)
		}
	}

	// B4.2: restore ALTER DATABASE/ROLE SET overrides from the pg_db_role_setting
	// SHARED heap (global/2964), replacing the retired replayDatabaseConfigRecords
	// + replayRoleConfigRecords WAL scans (RecordKinds 73-78). Each row carries
	// its own (setdatabase, setrole) key, so ordering relative to database/role
	// DDL replay does not matter.
	if err := reloadDbRoleSettingsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_db_role_setting reload: %w", err)
	}

	// Before the indexes: the type of an index's expression, and with it whether its
	// operator class is the default one, comes from functions, casts and operators.
	if err := l.loadFunctionsAndOperators(); err != nil {
		return err
	}

	// M0113 / B5 Slice A: recover user indexes from the pg_index heap (2610) +
	// pg_class (relkind='i'), the PG18-canonical path — reconstructs the full
	// in-memory index (indkey/unique/primary/indrelid/opclass/collation/
	// indoption/predicate). This replaced the goopg-private
	// RecordKindCreateIndex(20)/DropIndex(21)/RenameIndex(94) records (retired in
	// B5 Slice A): CREATE/DROP/RENAME INDEX now journal only real heap
	// inserts/deletes/updates on pg_class + pg_index, which a real PG standby
	// replays. Must run AFTER loadUserTablesFromHeap so the owning table is
	// already registered.
	if err := loadUserIndexesFromHeap(mgr, cat, clog); err != nil {
		slog.Warn("loadUserIndexesFromHeap failed", "err", err)
	}

	// M0112: restore per-column planner statistics from pg_statistic.
	// Non-fatal: if absent or malformed, the planner uses defaults until
	// the next ANALYZE run. After the indexes, whose expressions have
	// statistics too.
	if err := loadStatisticsFromHeap(mgr, cat, clog); err != nil {
		slog.Warn("loadStatisticsFromHeap failed", "err", err)
	}

	// Sequence / SERIAL restart persistence: re-register sequences from
	// RecordKindSequenceState WAL records and restore the owning columns'
	// serial/identity catalog markers. Must run AFTER loadUserTablesFromHeap
	// (the owning tables have to be registered so the column markers can be
	// applied) — the heap-reloaded serial columns read back as their base
	// integer type because pg_attribute stores the PG-canonical atttypid.
	// See internal/initdb/sequence_ddl_recovery.go.
	// B1.3b: sequences reload from the HEAPS + the physical sequence page —
	// definition from pg_sequence, counter from the XLOG_SEQ_LOG-replayed
	// page, OWNED BY from pg_depend, identity from attidentity. Replaced
	// replaySequenceDDLRecords' bespoke WAL scan (kinds 65/66, retired) and
	// folds in the former reloadSequenceHeapTIDs TID seeding.
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadSequencesFromHeap(mgr, cat, clog, heapDBOid, l.sequences) }); err != nil {
			return fmt.Errorf("goopg: sequence heap reload: %w", err)
		}
	}
	// M0149-0003: the reloaded UNLOGGED relations write without WAL again
	// (RelationNeedsWAL), as they did before the restart.
	if cat != nil {
		for _, rel := range cat.UnloggedRelFileNodes() {
			pool.SetRelUnlogged(rel, true)
		}
	}

	// B5 Slice B: column DEFAULT persistence via real pg_attrdef HEAP rows
	// (base/<dbOid>/2604), replacing the retired goopg-private
	// RecordKindColumnDefaults(69) WAL scan (replayColumnDefaultsRecords). The
	// reloaded catalog cannot rebuild DefaultExpr ASTs from pg_attribute (only
	// atthasdef survives), so syncTableToCatalogHeap writes one pg_attrdef row
	// per defaulted column carrying the expression as SQL text; this pass
	// re-parses them. Runs as a STANDALONE UNCONDITIONAL pass (not inside
	// loadUserTablesFromHeap, which the M0114 catalog cache bypasses) AFTER
	// every table-load pass so both the main DB and each user DB's tables are
	// registered. A real PG standby replays the heap inserts (no rmid-128).
	if err := loadColumnDefaultsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_attrdef reload: %w", err)
	}

	// root-0031: table INHERITANCE persistence from the pg_inherits HEAP rows
	// (base/<dbOid>/2611) written by writeInheritsRow. Runs immediately after the
	// pg_attrdef pass and for the same reason — a STANDALONE UNCONDITIONAL pass
	// AFTER every table-load pass, since the parent and the child may reload in
	// either order and both must already be registered before the edge is
	// restored. Without it a restart dropped every inheritance relationship.
	// Partition keys first (pg_partitioned_table), so the pg_inherits pass
	// can tell a partition edge from an inheritance edge. M0149-0061k.
	if err := loadPartitionKeysFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_partitioned_table reload: %w", err)
	}
	if err := loadInheritanceFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_inherits reload: %w", err)
	}

	// R126: FOREIGN KEY persistence from the pg_constraint HEAP rows
	// (base/<dbOid>/2606, contype='f') written by the DDL funnel. Placed here
	// for the SAME reason as the pg_inherits pass above and with the same
	// shape — a foreign key is an EDGE, and the referenced table may reload
	// after the referencing one, so both must already be registered.
	//
	// Until this pass existed, catalog.Table.ForeignKeys was rebuilt by
	// nothing, so every FK vanished at the first restart — and that took
	// runtime referential integrity with it, not just the planner's FK
	// selectivity arm: enforcement reads the same field (operators_fk.go:118,
	// :170), so an orphan INSERT was silently accepted post-restart.
	if err := loadForeignKeysFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_constraint FK reload: %w", err)
	}

	// M0143-0003b: table-level CHECK constraint persistence from the same
	// pg_constraint HEAP (contype='c', conrelid<>0), written by
	// writeCheckConstraintRow. Before this pass, catalog.Table.
	// CheckConstraints/NamedChecks was rebuilt by nothing, so every CHECK
	// constraint on every table silently stopped being ENFORCED — not merely
	// hidden from pg_constraint — after any restart (copy.go/operators_fk.go/
	// operators_storage.go all gate enforcement on len(CheckConstraints) > 0).
	if err := loadCheckConstraintsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_constraint CHECK reload: %w", err)
	}

	// M0143-0003d: named NOT NULL constraint metadata persistence from the
	// same pg_constraint HEAP (contype='n', conrelid<>0), written by
	// writeNotNullConstraintRow. Column.NotNull itself (actual attnotnull
	// ENFORCEMENT) already reloads correctly via pg_attribute above — before
	// this pass, only the pg_constraint 'n' rows (name, conislocal,
	// coninhcount, connoinherit, convalidated) were rebuilt by nothing and so
	// vanished from pg_constraint/pg_dump after every restart.
	if err := loadNotNullConstraintsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_constraint NOT NULL reload: %w", err)
	}
	// M0143-0003c: restore catalog.Index.IsConstraint (and Deferrable/
	// InitiallyDeferred) for UNIQUE (non-PRIMARY-KEY) constraint-backed
	// indexes from the pg_constraint HEAP written by writeUniqueConstraintRow.
	// Before this, an ADD CONSTRAINT ... UNIQUE index was indistinguishable
	// from a bare CREATE UNIQUE INDEX after a restart — both have
	// indisunique=true, and only a pg_constraint row whose conindid points
	// back at the index (real PG's own signal) tells them apart.
	if err := loadUniqueConstraintsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_constraint UNIQUE reload: %w", err)
	}
	// M0143-0003e: restore catalog.Index.IsExclusion (and ExclusionOp/
	// Deferrable/InitiallyDeferred) for EXCLUDE-constraint-backed indexes from
	// the pg_constraint HEAP written by writeExclusionConstraintRow. Same
	// shape as the UNIQUE reload directly above — see
	// loadExclusionConstraintsFromHeap's doc comment for why the flag being
	// lost silently disabled runtime exclusion-check enforcement, not just
	// pg_dump visibility.
	if err := loadExclusionConstraintsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_constraint EXCLUDE reload: %w", err)
	}

	// After the constraints: they decide which index belongs to which.
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error {
			if names := executor.LinkPartitionedIndexes(cat, catalog.NamespaceDBOid(heapDBOid)); len(names) > 0 {
				slog.Warn("indexes of partitioned tables are invalid because an earlier version of the server did not create them on all partitions; look for duplicate keys and attach an index for each partition named",
					"indexes", strings.Join(names, "; "))
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// B5 Slice C: view / materialized-view query persistence from the pg_rewrite
	// HEAP _RETURN rules (base/<dbOid>/2618) written by writeViewRewriteRow,
	// replacing the retired RecordKindCreateMatView(102)/RecordKindCreateView(103)
	// WAL scans (replayMatViewRecords/replayViewRecords). Re-parses each rule's
	// ev_action SQL text to rebuild the view AST. STANDALONE UNCONDITIONAL pass
	// (not inside loadUserTablesFromHeap, which the M0114 cache bypasses) AFTER
	// every table-load pass so the owning relkind-tagged relation is registered.
	// A real PG standby replays the heap inserts (no rmid-128).
	if err := loadViewsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_rewrite reload: %w", err)
	}

	// pg_database.datacl stores role OIDs while the virtual pg_database reader
	// consults the name-keyed ACL registry. Reload it only after pg_authid has
	// restored every role, or grants to a user role would rehydrate as dangling
	// numeric grantees. M0122-0008a.
	if err := reloadDatabaseACLsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_database datacl reload: %w", err)
	}
	if err := reloadTablespaceACLsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_tablespace spcacl reload: %w", err)
	}
	if err := reloadObjectACLsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: object ACL reload: %w", err)
	}

	// M0119-0004-ACLHEAP (GRANT/REVOKE ROLE membership): replay GRANT/REVOKE
	// ROLE WAL records into pg_auth_members. Must run AFTER
	// LoadRolesFromAuthidHeap/replayRoleDDLRecords immediately above: those
	// calls load role OIDs preserved from before the crash (RegisterRoleWithOID)
	// and can advance the catalog's nextOID counter well past its
	// pre-replay value, so running this pass first (which mints a FRESH OID
	// per membership row via GrantRoleMembership -> AllocOID, since
	// pg_auth_members.oid is not dumped by pg_dump/pg_dumpall and so has no
	// stability requirement of its own) risks a numeric OID collision with a
	// role OID loaded afterward.
	// B4.3: restore role memberships from the pg_auth_members SHARED heap
	// (global/1261), replacing the retired replayRoleMembershipRecords WAL scan
	// (RecordKinds 79/80). Unlike the old scan (which minted fresh OIDs via
	// GrantRoleMembership), the heap reload preserves each row's original OID
	// (RegisterRoleMembershipDuringRecovery) — still kept after role load so its
	// nextOID advance cannot collide with a role OID loaded afterward.
	if err := reloadRoleMembershipsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_auth_members reload: %w", err)
	}
	return nil
}

// loadFunctionsAndOperators loads what the expressions and keys of indexes refer to.
func (l *catalogLoader) loadFunctionsAndOperators() error {
	mgr, cat, clog := l.mgr, l.cat, l.clog
	// B3.7: access methods reload from the pg_am HEAP (generic seq-scan, no
	// index) — replaced replayAccessMethodDDLRecords' bespoke WAL scan
	// (kinds 70/71, retired).
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserAccessMethodsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_am reload: %w", err)
	}

	// DU-002 restart-persistence follow-up (M0119-0004, loop #71 ledger
	// resume point): restore CREATE/DROP/ALTER FUNCTION/PROCEDURE objects
	// from the WAL. Like event triggers, routines are keyed by a plain
	// schema name string (no NamespaceOID to resolve), so order relative to
	// schema replay does not matter. Runs after event trigger replay so a
	// restored event trigger's evtfoid can (in principle) be cross-checked
	// against a restored routine, though neither replay path validates the
	// other today.
	// B1.2 (doc 02c §2): routines reload from the pg_proc HEAP — the generic
	// reload replacing the retired replayFunctionDDLRecords scanner
	// (RecordKinds 61-64/121-123 are gone). Same pass slot as the scanner.
	if err := reloadUserRoutinesFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_proc reload: %w", err)
	}

	// B2.2a: casts reload from the pg_cast HEAP (generic scan) — replaced
	// replayCastDDLRecords' bespoke WAL scan (kinds 38/39, retired).
	if cat != nil {
		if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserCastsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
			return fmt.Errorf("goopg: cast heap reload: %w", err)
		}
	}
	// B2.2 slice 3: operators reload from the pg_operator HEAP (generic
	// scan, doc 02a §2) — replaced replayOperatorDDLRecords' bespoke WAL
	// scan (kinds 83/84, retired). Still runs after schema replay (above)
	// since an operator's registry key embeds its schema name.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserOperatorsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_operator reload: %w", err)
	}

	// B2.2 slice 5: operator families/classes and their pg_amop/pg_amproc
	// members reload from their HEAPS (generic scans, doc 02a §2) —
	// replaced replayOperatorClassDDLRecords' bespoke WAL scan (kinds
	// 85-92, retired). Still runs after the operator reload above (schema
	// replay must have already run, and a class's AS-list OPERATOR entries
	// reference user operators by OID).
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadOpClassFamilyFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_opclass/pg_opfamily reload: %w", err)
	}
	return nil
}

// loadOthers loads the objects that refer to relations.
func (l *catalogLoader) loadOthers() error {
	mgr, cat, clog, pubsub := l.mgr, l.cat, l.clog, l.pubsub
	// B3.2: event triggers reload from the pg_event_trigger HEAP (generic
	// scan, doc 02a §2) — replaced replayEventTriggerDDLRecords' bespoke WAL
	// scan (kinds 56-60, retired). Not schema-scoped, so order relative to
	// schema replay does not matter.
	if err := reloadUserEventTriggersFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_event_trigger reload: %w", err)
	}

	// B3.4: foreign-data trio reload (FDW → server → user-mapping); runs
	// after the role reload so umuser reverses to a role name (kinds 126-129
	// retired).
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadForeignDataFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: foreign-data reload: %w", err)
	}

	// Row-level security policies, onto the tables loaded above. M0149-0122.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadPoliciesFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_policy reload: %w", err)
	}

	// B3.3: publications reload from the pg_publication + pg_publication_rel
	// HEAPS (generic scan, doc 02a §2) — replaced the publication half of
	// replayPubSubDDLRecords' bespoke WAL scan (kinds 50-52, retired;
	// subscription 53-55 stays bespoke for B4). Runs after the table reload
	// above so pg_publication_rel.prrelid resolves to a qualified name.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error {
		return reloadUserPublicationsFromHeap(mgr, cat, pubsub, clog, heapDBOid, l.running())
	}); err != nil {
		return fmt.Errorf("goopg: pg_publication reload: %w", err)
	}

	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadTriggersFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_trigger reload: %w", err)
	}

	// B2.2 slice 2: aggregates reload from their prokind='a' pg_proc rows
	// — the generic reload replacing the retired replayAggregateDDLRecords
	// scanner (kinds 46-49). Runs directly after the routines reload (which
	// skips prokind='a' rows) so the two consumers of the pg_proc heap stay
	// adjacent and ordered.
	if err := reloadUserAggregatesFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_aggregate reload: %w", err)
	}

	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserLanguagesFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_language reload: %w", err)
	}
	// B5 Bstat: restore extended-statistics objects from the pg_statistic_ext
	// HEAP rows (base/<dbOid>/3381) written by syncStatisticExtRow, replacing
	// the retired goopg-private RecordKindCreateStatistics(95)/DropStatistics(96)/
	// AlterStatistics{Rename,Owner,SetSchema}(97/98/99) WAL scan
	// (replayStatisticsDDLRecords). Runs as a STANDALONE UNCONDITIONAL pass (not
	// inside loadUserTablesFromHeap, which the M0114 catalog cache bypasses)
	// AFTER every table-load pass so each object's owning table is registered
	// (stxkeys attnums decode back to column names via it). A real PG standby
	// replays the heap inserts (no rmid-128).
	if err := loadStatisticsExtFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_statistic_ext reload: %w", err)
	}

	// M0130-S3: restore runtime CREATE EXTENSION entries from the pg_extension
	// heap so installed extensions are visible after a restart. Per-database
	// since M0119-0006bs (each registered database's base/<oid>/3079 is
	// scanned); runs after reloadDatabasesFromHeap so the database registry
	// is populated. NOTE: this call lived inside the collation error branch
	// above until M0119-0006bs — extension reload never ran on the success
	// path at all.
	if err := reloadUserExtensionsFromHeap(mgr, cat, clog); err != nil {
		return fmt.Errorf("goopg: pg_extension reload: %w", err)
	}
	comments := func(heapDBOid uint32) error { return reloadCommentsFromHeap(mgr, cat, clog, heapDBOid) }
	if err := errors.Join(comments(0), forEachCatalogDB(cat, comments)); err != nil {
		return fmt.Errorf("goopg: pg_description reload: %w", err)
	}
	// B2.2 slice 4: conversions reload from their heap, after the routines (the
	// conproc name fallback) and after the schemas.
	if err := forEachCatalogDB(cat, func(heapDBOid uint32) error { return reloadUserConversionsFromHeap(mgr, cat, clog, heapDBOid) }); err != nil {
		return fmt.Errorf("goopg: pg_conversion reload: %w", err)
	}

	executor.LoadPartitionBounds(cat, l.timeZone)
	if l.running() {
		return nil
	}
	_ = forEachCatalogDB(cat, func(dbOid uint32) error {
		if l := executor.SearchPathDependents(cat, dbOid); len(l) > 0 {
			slog.Default().Warn("objects made by an older version find relations and functions by the search_path of their reader; create them again, see the upgrade notes",
				"database", dbOid, "count", len(l), "objects", strings.Join(l, "; "))
		}
		return nil
	})
	return nil
}
