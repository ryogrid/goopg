package executor

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// defaultAutovacuumFreezeMaxAge mirrors upstream's boot value (200M XIDs);
// used when the GUC is absent from the session registry.
const defaultAutovacuumFreezeMaxAge = int64(200_000_000)

// lookupGUCInt reads an integer GUC's session-effective value via the
// context's setting hook; ok=false when the hook is nil, the name is
// unknown, or the value does not parse.
func (o *vacuumOp) lookupGUCInt(name string) (int64, bool) {
	if o.ctx == nil || o.ctx.GetSetting == nil {
		return 0, false
	}
	raw, ok := o.ctx.GetSetting(name)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// vacuumOp executes a VACUUM statement, running heap page-prune on the
// target relations and updating the FSM, VM, and relfrozenxid with the
// resulting state (M0046-0003/0004/0005). VACUUM without a target list
// vacuums all user tables.
type vacuumOp struct {
	plan *optimizer.Utility
	ctx  *Context
	done bool
}

func newVacuumOp(p *optimizer.Utility) *vacuumOp { return &vacuumOp{plan: p} }

func (o *vacuumOp) Schema() optimizer.Schema { return nil }

func (o *vacuumOp) Open(ctx *Context) error {
	o.ctx = ctx
	// vacuum(): the VACUUM command (not ANALYZE alone) calls
	// PreventInTransactionBlock. M0095-0004i5a.
	if _, ok := o.plan.Stmt.(*parser.VacuumStmt); ok {
		if err := runsOwnTransactions(ctx, "VACUUM"); err != nil {
			return err
		}
	}
	// Allowed in a read-only transaction, refused during recovery
	// (ClassifyUtilityCommandAsReadOnly). M0149-0009a.
	return checkUtilityReadOnly(ctx, o.plan.Stmt, UtilityCommandTag(o.plan.Stmt))
}

func (o *vacuumOp) Close() error { return nil }

// Next runs the VACUUM as a one-shot side effect.
func (o *vacuumOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	o.done = true
	defer catalogGeneration.Add(1)
	if o.ctx == nil || o.ctx.Pool == nil || o.ctx.TxnMgr == nil {
		return nil, EOF
	}

	vs := o.plan.Stmt.(*parser.VacuumStmt)

	// A database-wide VACUUM (no explicit target list) advances the cluster
	// datfrozenxid in pg_database via an in-place update (vac_update_datfrozenxid
	// → heap_inplace_update_scan). That in-place update locks the pg_database
	// tuple and waits for any concurrent uncommitted GRANT/REVOKE … ON DATABASE
	// (whose lock IS that tuple's xmax) to finish first. goopg has no real
	// pg_database heap tuple, so we replay the wait directly: block on the writer
	// XID recorded by the ACL change until it commits/aborts. Design 0118-0098
	// (intra-grant-inplace-db).
	if len(vs.Targets) == 0 {
		if err := o.waitForDatabaseACLChange(); err != nil {
			return nil, err
		}
	}

	if vs.Full && vs.NoProcessToast {
		return nil, &ExecError{Code: "0A000", Message: "PROCESS_TOAST required with VACUUM FULL"}
	}

	o.ctx.VacuumDelay = commandDelay(o.ctx)

	// SKIP_LOCKED governs the per-relation lock taken to begin vacuuming.
	// PostgreSQL takes AccessExclusiveLock for VACUUM FULL and
	// ShareUpdateExclusiveLock otherwise (vacuum.c vacuum_open_relation); with
	// SKIP_LOCKED the acquire is conditional and a contended relation is skipped
	// instead of waited on. M0118-0008 (vacuum-skip-locked).
	lmMode := lmgr.ShareUpdateExclusiveLock
	if vs.Full {
		lmMode = lmgr.AccessExclusiveLock
	}
	targets, terr := o.expandVacuumTargets(vs)
	if terr != nil {
		// A bad column list aborts the whole VACUUM ANALYZE (not suppressed).
		return nil, terr
	}
	for i, vt := range targets {
		if i > 0 {
			if err := o.ctx.commitBetweenRelations(); err != nil {
				return nil, err
			}
		}
		tbl := vt.tbl
		// Maintenance-privilege check (vacuum_is_permitted_to_vacuum), performed
		// here — in the main per-target execution loop over the FLATTENED target
		// list, after partition expansion — rather than in expandVacuumTargets'
		// add() closure. This mirrors vacuum_rel() (vacuum.c:2124), which calls
		// vacuum_is_permitted_for_relation() once per flattened target; PG's
		// expand_vacuum_rel() explicitly does NOT check ownership when it appends
		// partition children to the target list (vacuum.c:1003-1005: "we do not
		// yet check the ownership of the partitions/tables ... Ownership will be
		// checked later on anyway"). So every target — parent or expanded child,
		// explicit or not — gets its own WARNING on denial, independent of the
		// others. Design doc: docs/design/m0134-0021-vacuum-partition-child-permission.md.
		//
		// Gated on an explicit target list: a database-wide `VACUUM;` (no
		// targets) goes through get_all_vacuum_rels upstream, which filters
		// non-owned relations out of the list SILENTLY before this loop even
		// runs (vacuum.c:1082 — a plain `continue`, no WARNING) — a distinct,
		// ledgered asymmetry this case does not touch (design doc "Scope
		// explicitly excluded"). goopg's database-wide arm does no filtering at
		// all yet; this check must not change that.
		if len(vs.Targets) > 0 && !vacuumPermitted(o.ctx, tbl) {
			o.ctx.AddWarning(fmt.Sprintf("permission denied to vacuum %q, skipping it", tbl.Name))
			continue
		}
		rel := o.ctx.Catalog.RelFileNode(tbl)
		if vt.heapRel != nil {
			rel = *vt.heapRel
		}
		if vt.toastOf != nil {
			_, ok, err := o.vacuumToast(vs, vt, vs.SkipLocked, o.freezeAges(vs))
			if err != nil {
				return nil, err
			}
			if !ok {
				o.ctx.AddWarningWithHint("55P03", fmt.Sprintf("skipping vacuum of %q --- lock not available", tbl.Name), "")
			} else if vs.Analyze {
				o.ctx.AddWarningFields("01000", fmt.Sprintf("skipping \"%s\" --- cannot analyze non-tables or special system tables", tbl.Name), "", "", "")
			}
			continue
		}
		if vs.SkipLocked {
			if !o.ctx.tryAcquireMaintenanceLock(rel, lmMode) {
				// Only a relation the user named explicitly produces a WARNING;
				// partition children reached by expanding a partitioned table are
				// skipped silently (vacuum.c get_all_vacuum_rels / expand_vacuum_rel
				// passes a log-skip flag only for explicitly listed relations).
				if vt.explicit {
					o.ctx.AddWarningWithHint("55P03", fmt.Sprintf("skipping vacuum of %q --- lock not available", tbl.Name), "")
				}
				continue
			}
		} else if err := o.ctx.acquireRelLockMaybeTransient(rel, lmMode); err != nil {
			// Without SKIP_LOCKED the per-relation lock is acquired blocking
			// (vacuum.c vacuum_open_relation → LockRelationOid), so VACUUM waits
			// behind a conflicting holder such as LOCK ... IN SHARE MODE.
			return nil, err
		}
		// After taking the lock the relation may have been dropped by a
		// transaction that committed while we waited (PG re-checks via
		// try_relation_open in vacuum_open_relation, logging "skipping ... ---
		// relation no longer exists" for an explicitly named target, silently
		// for an expanded partition child). M0118-0008 (vacuum-concurrent-drop).
		if !vt.idsOnly && !relationStillExists(o.ctx, tbl) {
			if vt.explicit {
				o.ctx.AddWarningWithHint("42P01", fmt.Sprintf("skipping vacuum of %q --- relation no longer exists", tbl.Name), "")
			}
			continue
		}
		if tbl.ForeignServerName != "" {
			o.ctx.AddWarningFields("01000", fmt.Sprintf("skipping \"%s\" --- cannot vacuum non-tables or special system tables", tbl.Name), "", "", "")
			continue
		}
		if tbl.PartitionMethod != "" {
			// It has no storage. ANALYZE takes the statistics of the tree.
			if vs.Analyze {
				if err := analyzeRel(o.ctx, tbl, vt.cols, vs.Verbose); err != nil {
					return nil, analyzeError(err, vs.Pos())
				}
			}
			continue
		}
		// The catalogs that goopg reads are not rewritten: they get a VACUUM. So does
		// a table whose TOAST relation alone is to be written: its file has a
		// number that follows from the table's.
		if vs.Full && !vs.NoProcessMain && vt.heapRel == nil && tbl.OID >= firstNormalObjectOID {
			if err := o.ctx.lockForRewrite(tbl); err != nil {
				return nil, err
			}
			if !vt.idsOnly && !relationStillExists(o.ctx, tbl) {
				continue
			}
			if err := clusterRel(o.ctx, tbl, nil, vs.Verbose); err != nil {
				return nil, err
			}
			if vs.Analyze {
				if err := analyzeRel(o.ctx, tbl, vt.cols, vs.Verbose); err != nil {
					return nil, analyzeError(err, vs.Pos())
				}
			}
			continue
		}
		// One VACUUM per relation from the first heap pass through the second
		// (PG holds ShareUpdateExclusiveLock for the whole run; goopg's lock
		// above is only waited for). SKIP_LOCKED skips a relation another
		// VACUUM or autovacuum is processing.
		var releaseVacuum func()
		if vt.heapRel != nil {
			releaseVacuum = vacuum.LockRelationForVacuum(rel)
		} else {
			var ok bool
			var err error
			if rel, releaseVacuum, ok, err = o.ctx.gateRelation(tbl, lmMode, vs.SkipLocked); err != nil {
				return nil, err
			} else if !ok {
				if vt.explicit {
					o.ctx.AddWarningWithHint("55P03", fmt.Sprintf("skipping vacuum of %q --- lock not available", tbl.Name), "")
				}
				continue
			}
			if !vt.idsOnly && !relationStillExists(o.ctx, tbl) {
				releaseVacuum()
				continue
			}
		}
		if err := func() error {
			defer releaseVacuum()
			if vs.NoProcessMain {
				return nil
			}
			_, err := o.vacuumRelation(vs, vt, rel, o.freezeAges(vs))
			return err
		}(); err != nil {
			return nil, err
		}
		if toast, ok := toastTarget(o.ctx, tbl); ok && !vs.NoProcessToast && !vt.idsOnly {
			if err := o.ctx.commitBetweenRelations(); err != nil {
				return nil, err
			}
			if _, _, err := o.vacuumToast(vs, toast, false, o.freezeAges(vs)); err != nil {
				return nil, err
			}
		}

		// VACUUM (ANALYZE): vacuum() runs analyze_rel on each target right
		// after vacuum_rel (vacuum.c, VACOPT_ANALYZE), so the relation gets
		// its per-column statistics, not only the size pass above. It used
		// to stop at reltuples/relpages, leaving pg_stats empty after
		// regress test_setup.sql's VACUUM ANALYZE. M0146-0009j.
		if vs.Analyze && !vt.idsOnly {
			if err := analyzeRel(o.ctx, tbl, vt.cols, vs.Verbose); err != nil {
				return nil, analyzeError(err, vs.Pos())
			}
		}
	}

	if o.ctx.TxnMgr != nil {
		if err := UpdateDatabaseFrozenIDs(o.ctx.Pool, o.ctx.TxnMgr, o.ctx.MultiXact, o.ctx.Catalog, tableCatalogHeapDBOid(o.ctx)); err != nil {
			return nil, err
		}
	}
	return nil, EOF
}

// waitForDatabaseACLChange blocks until any uncommitted GRANT/REVOKE … ON
// DATABASE transaction has committed or aborted, mirroring PostgreSQL's
// heap_inplace_update_scan waiting on the pg_database tuple's xmax before a
// database-wide VACUUM advances datfrozenxid in place. The writer XID is
// recorded by execCompatNoop when it processes the ACL change. WaitForXID
// returns immediately when the recorded XID has already finished (or none was
// recorded), so this is a no-op in the common case. Design 0118-0098.
func (o *vacuumOp) waitForDatabaseACLChange() error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok || o.ctx.TxnMgr == nil {
		return nil
	}
	xid := im.DatabaseACLChangeXID()
	if xid == storage.InvalidTransactionID || xid == o.ctx.Tx.XID {
		return nil
	}
	qctx := o.ctx.Ctx
	if qctx == nil {
		qctx = context.Background()
	}
	if werr := o.ctx.TxnMgr.WaitForXID(qctx, xid); werr != nil {
		return statementCanceled(werr)
	}
	return nil
}

// vacuumTarget is one relation to vacuum, tagged with whether the user named it
// explicitly (explicit=true ⇒ a SKIP_LOCKED skip emits a WARNING) or whether it
// was reached by expanding a partitioned table (explicit=false ⇒ silent skip).
type vacuumTarget struct {
	tbl      *catalog.Table
	cols     []string // to analyze, nil for all
	explicit bool
	// heapRel, when set, is the on-disk heap of a virtual catalog
	// (virtualCatalogHeap): Catalog.RelFileNode cannot name a shared
	// catalog's global/ file. M0149-0039.
	heapRel *storage.RelFileNode
	// idsOnly is for a catalog that a VACUUM of the database takes along: its
	// statistics stay.
	idsOnly bool
	ids     FrozenIDs
	// toastOf is the table whose TOAST relation tbl is, and main its file.
	toastOf *catalog.Table
	main    storage.RelFileNode
}

func (c *Context) commitBetweenRelations() error {
	if c.CommitBetweenRelations == nil {
		return nil
	}
	return c.CommitBetweenRelations(c)
}

// childTargets are the partitions or inheritance children of tbl, as
// expand_vacuum_rel lists them, whoever owns tbl or them: each is checked when
// it is its turn (vacuum.c:1003-1005; regress vacuum.out, "Only one partition
// owned by other user"). ONLY leaves them out.
func childTargets(ctx *Context, tbl *catalog.Table, cols []string, only bool) []vacuumTarget {
	if only {
		return nil
	}
	var out []vacuumTarget
	for _, child := range relationTree(ctx, tbl)[1:] {
		out = append(out, vacuumTarget{tbl: child, cols: cols})
	}
	return out
}

// expandVacuumTargets resolves the VACUUM target list into relations: each
// named one and its partitions or inheritance children.
func (o *vacuumOp) expandVacuumTargets(vs *parser.VacuumStmt) ([]vacuumTarget, *ExecError) {
	// Named targets resolve through ctxPlanCatalog — the per-connection,
	// DB-scoped catalog SELECT plans against — mirroring expandAnalyzeTargets
	// (sibling paths change together): a raw ctx.Catalog.LookupTable keys off
	// DefaultDBOid, so `VACUUM lineitem` in db tpch silently skipped its
	// target. The database-wide arm below enumerates the same namespace
	// (M0143-0011). M0125-0028.
	cat := ctxPlanCatalog(o.ctx)
	im, _ := o.ctx.Catalog.(*catalog.InMemory)
	nsOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	var out []vacuumTarget
	add := func(tbl *catalog.Table, cols []string, only bool) {
		if tbl == nil {
			return
		}
		var heapRel *storage.RelFileNode
		if tbl.Virtual {
			// A virtual catalog is one in-memory table shared by every
			// database, but its heap is per database (base/<db>/1259 for
			// pg_class) or, for a shared catalog, global/ (global/1260 for
			// pg_authid): vacuum that heap. M0149-0039a, M0149-0039.
			cp := *tbl
			cp.DBOid = nsOid
			rel, ok := o.virtualCatalogHeap(&cp)
			if !ok {
				return
			}
			tbl, heapRel = &cp, &rel
		}
		out = append(out, vacuumTarget{tbl: tbl, cols: cols, explicit: true, heapRel: heapRel})
		if heapRel == nil {
			out = append(out, childTargets(o.ctx, tbl, cols, only)...)
		}
	}
	if len(vs.Targets) > 0 {
		for i, name := range vs.Targets {
			tbl, ok := cat.LookupTable(name)
			if toast, is := catalog.LookupToastTable(cat, name); !ok && is && im != nil && vacuumPermitted(o.ctx, toast) {
				if parent, ok := im.ToastParentTable(toast.OID, nsOid); ok {
					if t, ok := toastTarget(o.ctx, parent); ok {
						t.explicit = true
						out = append(out, t)
					}
				}
				continue
			}
			if !ok {
				return nil, &ExecError{Code: "42P01", Pos: vs.Pos(), Message: fmt.Sprintf("relation %q does not exist", name.String())}
			}
			var cols []string
			if i < len(vs.TargetCols) {
				cols = vs.TargetCols[i]
			}
			only := i < len(vs.TargetOnly) && vs.TargetOnly[i]
			warnOnly := func() {
				if only && len(tbl.PartitionKey) > 0 {
					o.ctx.AddWarning(fmt.Sprintf("VACUUM ONLY of partitioned table \"%s\" has no effect", name.Name))
				}
			}
			if vs.Analyze && tbl.Virtual {
				// It is not analyzed, but the names are checked, as analyzeRel does.
				if cerr := resolveAnalyzeColumns(tbl, cols, vs.Pos()); cerr != nil {
					return nil, cerr
				}
			}
			// Maintenance-privilege check (vacuum_is_permitted_to_vacuum) on the
			// EXPLICITLY named relation, at expansion time — mirrors
			// expand_vacuum_rel's call to vacuum_is_permitted_for_relation()
			// (vacuum.c:974), which is the ONLY site that ever checks this
			// relation's own permission (a denial here excludes it from the
			// flattened target list entirely, so vacuum_rel()'s per-target
			// check — the main loop's maintenancePermitted call in Next() — is
			// never reached for it). The children of the relation are still
			// expanded and independently checked regardless of this result.
			// M0118-0008 (vacuum-conflict); design doc
			// docs/design/m0134-0021-vacuum-partition-child-permission.md.
			if !vacuumPermitted(o.ctx, tbl) {
				o.ctx.AddWarning(fmt.Sprintf("permission denied to vacuum %q, skipping it", tbl.Name))
				out = append(out, childTargets(o.ctx, tbl, cols, only)...)
				warnOnly()
				continue
			}
			add(tbl, cols, only)
			warnOnly()
		}
		return out, nil
	}
	// Database-wide VACUUM: every user table of the CURRENT database
	// (get_all_vacuum_rels, vacuum.c), none "explicitly" named, so a
	// SKIP_LOCKED skip is silent (matches PG's autovacuum-style log
	// suppression). Live handles, not AllTables' DefaultDBOid deep copies:
	// those vacuumed the wrong database from any other one, and the
	// relstats / relfrozenxid writes landed on throwaway copies. M0143-0011.
	if im != nil {
		for _, tbl := range im.UserTableHandles(nsOid) {
			if !tbl.Virtual && tbl.ForeignServerName == "" {
				out = append(out, vacuumTarget{tbl: tbl, explicit: false})
			}
		}
	}
	if o.ctx.Pool.Exists(classHeap(nsOid)) {
		more, err := o.catalogTargets(nsOid, out)
		if err != nil {
			return nil, &ExecError{Code: "XX000", Message: err.Error()}
		}
		out = append(out, more...)
	}
	return out, nil
}

// catalogTargets are the relations of a database that a VACUUM without a target
// list takes too (get_all_vacuum_rels) and that are not in known: the catalogs
// that goopg keeps in memory, their TOAST tables and its own table of sizes.
func (o *vacuumOp) catalogTargets(dbOid uint32, known []vacuumTarget) (out []vacuumTarget, err error) {
	have := map[uint32]bool{}
	for _, t := range known {
		have[t.tbl.OID] = true
	}
	add := func(rel storage.RelFileNode, oid uint32, name string, ids FrozenIDs) {
		if !have[oid] && o.ctx.Pool.Exists(rel) {
			have[oid] = true
			out = append(out, vacuumTarget{tbl: &catalog.Table{OID: oid, Schema: "pg_catalog", Name: name, DBOid: dbOid}, heapRel: &rel, idsOnly: true, ids: ids})
		}
	}
	store := frozenStore{pool: o.ctx.Pool, mgr: o.ctx.TxnMgr}
	err = store.forEach(classHeap(dbOid), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		row, err := catalog.DecodePGClassPhysicalRow(cols)
		if err != nil || !strings.Contains("rmt", row.RelKind) || row.OID >= firstNormalObjectOID {
			return false, err
		}
		rel := storage.RelFileNode{DBOid: dbOid, RelOid: row.RelFileNode, Fork: storage.MainFork}
		if row.RelIsShared {
			rel.DBOid = 0
		}
		if rel.RelOid == 0 { // a mapped relation
			rel.RelOid = row.OID
		}
		_, ids, _ := ClassFrozenIDs(cols)
		add(rel, row.OID, row.RelName, ids)
		return false, nil
	})
	// It has no horizons of its own, but those of the database are not newer.
	add(relSizeHeap(dbOid), catalog.GoopgRelStatsRelationId, "goopg_relstats", DatabaseFrozenIDs(o.ctx.Pool, o.ctx.TxnMgr, dbOid))
	return out, err
}

func relSizeHeap(dbOid uint32) storage.RelFileNode {
	return storage.RelFileNode{DBOid: dbOid, RelOid: catalog.GoopgRelStatsRelationId, Fork: storage.MainFork}
}

// maintenancePermitted reports whether the session's effective role may run a
// maintenance command (VACUUM / ANALYZE / CLUSTER) on tbl. It mirrors
// PostgreSQL's vacuum_is_permitted_to_vacuum (and the equivalent CLUSTER owner
// check): the bootstrap superuser — a session that has NOT done SET ROLE to a
// non-superuser — may always maintain any relation; a non-superuser role may
// only maintain a relation it owns (Table.Owner, set via ALTER TABLE OWNER TO)
// or one on which it holds the MAINTAIN privilege. Owner comparison is
// case-insensitive (NonSuperuserRole is stored verbatim from SET ROLE; Owner
// from the parsed ALTER statement). M0118-0008 (vacuum-conflict / cluster-conflict).
func maintenancePermitted(ctx *Context, tbl *catalog.Table) bool {
	role := ctx.NonSuperuserRole
	if role == "" {
		return true // bootstrap superuser: full privileges
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return false
	}
	oid, ok := im.RoleOID(role)
	return ok && aclAnyHeld(im, oid, relationACLObject(im, tbl, tbl.OID), []privWant{{letter: 'm'}})
}

// vacuumPermitted is vacuum_is_permitted_for_relation: MAINTAIN, or the
// ownership of the database for a relation that is not shared.
func vacuumPermitted(ctx *Context, tbl *catalog.Table) bool {
	if maintenancePermitted(ctx, tbl) {
		return true
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	return ok && tbl.OID >= catalog.FirstUserOID && im.HasPrivsOfRole(currentRoleOID(im, ctx), im.DatabaseOwner(ctx.CurrentDatabase))
}

// relationStillExists reports whether tbl is still present in the catalog,
// looked up by OID. VACUUM/ANALYZE resolve their target list up front, then
// acquire a per-relation lock that may wait behind a conflicting holder; while
// waiting, a concurrent transaction can DROP one of the targets and commit.
// After the lock is taken the relation must be re-checked, mirroring PG's
// try_relation_open inside vacuum_open_relation. M0118-0008
// (vacuum-concurrent-drop).
func relationStillExists(ctx *Context, tbl *catalog.Table) bool {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return true
	}
	// Table OIDs come from the single cluster-wide counter, so the AllDBs
	// variant is exact — and required: the dbOid-pinned LookupTableByOID keys
	// off DefaultDBOid, which never holds a non-default database's tables, so
	// every per-DB ANALYZE/VACUUM target read as "concurrently dropped" and
	// was silently skipped right after taking its lock. M0125-0028.
	_, _, exists := im.LookupTableByOIDAllDBs(tbl.OID)
	return exists
}

// isNailedCatalogOID returns true if oid is one of the four nailed local
// catalog relations whose relcache descriptors are cached in pg_internal.init.
// Vacuuming any of them touches their heap pages in a way that may invalidate
// cached descriptors, so the xact-marker hook must unlink both init files at
// commit time (M0106-0010 batched-31).
func isNailedCatalogOID(oid uint32) bool {
	switch oid {
	case catalog.RelationRelationId, // pg_class = 1259
		catalog.AttributeRelationId, // pg_attribute = 1249
		catalog.TypeRelationId,      // pg_type = 1247
		1255:                        // pg_proc (no catalog constant defined)
		return true
	}
	return false
}

// vacuumTableTargets resolves the *catalog.Table list to vacuum (so we can
// update RelFrozenXID after each pass).
func (o *vacuumOp) vacuumTableTargets(vs *parser.VacuumStmt) []*catalog.Table {
	// Same per-connection DB-scoped resolution as expandVacuumTargets; the two
	// walk the same target list and must agree on what it resolves to.
	// M0125-0028.
	cat := ctxPlanCatalog(o.ctx)
	if len(vs.Targets) > 0 {
		var out []*catalog.Table
		for _, name := range vs.Targets {
			tbl, ok := cat.LookupTable(name)
			if !ok || tbl.Virtual {
				continue
			}
			out = append(out, tbl)
		}
		return out
	}
	// Database-wide: the same live handles of the current database as
	// expandVacuumTargets' no-target arm, so the RelFrozenXID updates made
	// through this list persist (M0143-0011).
	if im, ok := o.ctx.Catalog.(*catalog.InMemory); ok {
		var out []*catalog.Table
		for _, tbl := range im.UserTableHandles(catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
			if !tbl.Virtual && tbl.ForeignServerName == "" {
				out = append(out, tbl)
			}
		}
		return out
	}
	return nil
}

// vacuumTargets keeps backward compatibility (used by FSM tests).
func (o *vacuumOp) vacuumTargets(vs *parser.VacuumStmt) []storage.RelFileNode {
	tbls := o.vacuumTableTargets(vs)
	out := make([]storage.RelFileNode, 0, len(tbls))
	for _, t := range tbls {
		out = append(out, o.ctx.Catalog.RelFileNode(t))
	}
	return out
}

// startVacuumProgress registers this backend's pg_stat_progress_vacuum row
// for tbl (pgstat_progress_start_command(PROGRESS_COMMAND_VACUUM)) and
// returns its end.
func (o *vacuumOp) startVacuumProgress(tbl *catalog.Table, prog *vacuum.Progress) func() {
	pid := o.ctx.backendPID()
	if pid == "" {
		return func() {}
	}
	datid := strconv.FormatUint(uint64(o.ctx.CurrentDatabaseOid), 10)
	datname := o.ctx.CurrentDatabase
	relid := strconv.FormatUint(uint64(tbl.OID), 10)
	return catalog.StartCommandProgress("VACUUM", pid, func() []string {
		i := func(v int64) string { return strconv.FormatInt(v, 10) }
		return []string{
			pid, datid, datname, relid, vacuum.PhaseName(prog.Phase.Load()),
			i(prog.HeapBlksTotal.Load()), i(prog.HeapBlksScanned.Load()), i(prog.HeapBlksVacuumed.Load()),
			i(prog.IndexVacuumCount.Load()), i(prog.MaxDeadTupleBytes.Load()), i(prog.DeadTupleBytes.Load()),
			i(prog.NumDeadItemIDs.Load()), i(prog.IndexesTotal.Load()), i(prog.IndexesProcessed.Load()), "0",
		}
	})
}

// virtualCatalogHeap returns the on-disk heap of a virtual catalog table
// (served from goopg's in-memory catalog) that VACUUM can clean: the
// connection database's own heap (base/<db>/<oid>, pg_class) or, for a
// shared catalog, global/<oid> (pg_authid), whichever exists with blocks.
// goopg appends catalog rows to these heaps and marks them dead on DROP; PG
// vacuums them, and at wal_level logical their prune records carry
// isCatalogRel, which a hot standby turns into logical slot invalidations
// (035's VACUUM pg_class / pg_authid). M0149-0039a, M0149-0039.
func (o *vacuumOp) virtualCatalogHeap(tbl *catalog.Table) (storage.RelFileNode, bool) {
	if tbl.OID == 0 || tbl.OID >= firstNormalObjectOID || o.ctx.Pool == nil {
		return storage.RelFileNode{}, false
	}
	perDB := o.ctx.Catalog.RelFileNode(tbl)
	shared := storage.RelFileNode{DBOid: 0, RelOid: perDB.RelOid, Fork: storage.MainFork}
	for _, rel := range []storage.RelFileNode{perDB, shared} {
		// Exists first: NBlocks on a missing fork would create it empty.
		if !o.ctx.Pool.Exists(rel) {
			continue
		}
		if n, err := o.ctx.Pool.NBlocks(rel); err == nil && n > 0 {
			return rel, true
		}
	}
	return storage.RelFileNode{}, false
}
