package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Freezing is the part of a VACUUM of a relation that freezes and keeps account
// of the oldest ids in pg_class.
type Freezing struct {
	store frozenStore
	cat   catalog.Catalog
	dbOid uint32
	tbl   *catalog.Table
	had   FrozenIDs
	inRow bool // pg_class has the relation
}

// StartFreezing sets the cutoffs in opts, which has the horizon, for a VACUUM of
// tbl. The relation's pg_class row is in the database dbOid.
func StartFreezing(opts *vacuum.VacuumOptions, pool *storage.Pool, mgr *transam.Manager, cat catalog.Catalog, dbOid uint32, tbl *catalog.Table, ages vacuum.FreezeAges) (*Freezing, error) {
	f := &Freezing{store: frozenStore{pool: pool, mgr: mgr, mxs: opts.MultiXact}, cat: cat, dbOid: dbOid, tbl: tbl}
	if pool.Exists(classHeap(dbOid)) {
		var err error
		if f.had, f.inRow, err = f.store.relation(dbOid, tbl.OID); err != nil {
			return nil, err
		}
	}
	if !f.inRow {
		f.had = FrozenIDs{XID: tbl.RelFrozenXID, Multi: tbl.RelMinMXID}
	}
	cut, aggressive := vacuum.GetCutoffs(mgr, opts.MultiXact, opts.Horizon, f.had.XID, f.had.Multi, ages)
	opts.Cutoffs = &cut
	opts.Aggressive = opts.Aggressive || aggressive
	// goopg did not write relfrozenxid before P14-34, and had another idea of an
	// all-frozen page.
	opts.IgnoreVisibilityMap = f.had.XID <= storage.FirstNormalTransactionID
	return f, nil
}

// Finish stores the horizons after the VACUUM.
func (f *Freezing) Finish(st vacuum.Stats) error {
	if st.NewRelFrozenXID == storage.InvalidTransactionID {
		return nil // it has skipped pages that can have older ids
	}
	to := FrozenIDs{XID: st.NewRelFrozenXID, Multi: st.NewRelMinMXID}
	if f.inRow {
		var err error
		if to, err = f.store.updateRelation(f.dbOid, f.tbl.OID, to); err != nil {
			return err
		}
	}
	f.tbl.RelFrozenXID, f.tbl.RelMinMXID = to.XID, to.Multi
	// tbl can be a copy.
	if im, ok := underlyingInMemory(f.cat); ok {
		NoteFrozenIDs(im, f.tbl.OID, f.dbOid, to)
	}
	return nil
}

// NoteFrozenIDs keeps the horizons in the pg_class row of a relation, which can be
// a TOAST relation, in memory too.
func NoteFrozenIDs(im *catalog.InMemory, oid, dbOid uint32, ids FrozenIDs) {
	if t, db, ok := im.LookupTableByOIDAllDBs(oid); ok {
		if db == dbOid {
			if t.HasToast && t.Toast.RelFrozenXID == storage.InvalidTransactionID {
				t.Toast.RelFrozenXID, t.Toast.RelMinMXID = t.RelFrozenXID, t.RelMinMXID
			}
			t.RelFrozenXID, t.RelMinMXID = ids.XID, ids.Multi
		}
	} else if t, ok := im.ToastParentTable(oid, dbOid); ok && oid == t.ToastOID() {
		t.Toast.RelFrozenXID, t.Toast.RelMinMXID = ids.XID, ids.Multi
	}
}

// toastTarget is the TOAST relation of a table.
func toastTarget(ctx *Context, tbl *catalog.Table) (t vacuumTarget, ok bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || !tbl.HasToast || tbl.PartitionMethod != "" {
		return t, false
	}
	rel := ToastRelFor(ctx.Catalog.RelFileNode(tbl))
	return vacuumTarget{tbl: im.ToastTable(tbl), heapRel: &rel, toastOf: tbl}, true
}

// vacuumToast is the VACUUM of a TOAST relation. The gate of its table keeps the
// files.
func (o *vacuumOp) vacuumToast(vs *parser.VacuumStmt, t vacuumTarget, skipLocked bool, ages vacuum.FreezeAges) (st vacuum.Stats, ok bool, err error) {
	ctx := o.ctx
	main, release, ok, err := ctx.gateRelation(t.toastOf, lmgr.ShareUpdateExclusiveLock, skipLocked)
	if err != nil || !ok {
		return st, ok, err
	}
	defer release()
	if !relationStillExists(ctx, t.toastOf) {
		return st, true, nil
	}
	now, _ := toastTarget(ctx, t.toastOf)
	now.main = main
	st, err = o.vacuumRelation(vs, now, *now.heapRel, ages)
	return st, true, err
}

// UpdateDatabaseFrozenIDs is what a VACUUM does at its end
// (vac_update_datfrozenxid).
func UpdateDatabaseFrozenIDs(pool *storage.Pool, mgr *transam.Manager, mxs *multixact.Store, cat catalog.Catalog, dbOid uint32) error {
	if !pool.Exists(classHeap(dbOid)) || !pool.Exists(pgDatabaseRel()) {
		return nil
	}
	tempLives := func(uint32) bool { return true }
	if im, ok := underlyingInMemory(cat); ok {
		tempLives = func(oid uint32) bool {
			_, _, ok := im.LookupTableByOIDAllDBs(oid)
			return ok
		}
	}
	return frozenStore{pool: pool, mgr: mgr, mxs: mxs}.updateDatabase(dbOid, tempLives)
}

// freezeAges are the ages for the statement (ExecVacuum).
func (o *vacuumOp) freezeAges(vs *parser.VacuumStmt) vacuum.FreezeAges {
	ages := vacuum.DefaultFreezeAges()
	ages.Read(o.lookupGUCInt)
	if vs.Freeze {
		ages.MinAge, ages.TableAge, ages.MultiMinAge, ages.MultiTableAge = 0, 0, 0, 0
	}
	return ages
}
