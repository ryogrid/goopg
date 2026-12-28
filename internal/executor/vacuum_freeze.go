package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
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

// Finish stores the horizons after the VACUUM, which has frozen the relation's
// TOAST table too if that exists.
func (f *Freezing) Finish(stats ...vacuum.Stats) error {
	to := FrozenIDs{XID: stats[0].NewRelFrozenXID, Multi: stats[0].NewRelMinMXID}
	for _, st := range stats {
		if st.NewRelFrozenXID == storage.InvalidTransactionID {
			return nil // it has skipped pages that can have older ids
		}
		to.lower(FrozenIDs{XID: st.NewRelFrozenXID, Multi: st.NewRelMinMXID})
	}
	if f.inRow {
		var err error
		if to, err = f.store.updateRelation(f.dbOid, f.tbl.OID, to); err != nil {
			return err
		}
		if toast := f.tbl.ToastRows.RelOID; toast != 0 {
			if _, err = f.store.updateRelation(f.dbOid, toast, to); err != nil {
				return err
			}
		}
	}
	f.tbl.RelFrozenXID, f.tbl.RelMinMXID = to.XID, to.Multi
	// tbl can be a copy.
	if im, ok := underlyingInMemory(f.cat); ok {
		if live, db, ok := im.LookupTableByOIDAllDBs(f.tbl.OID); ok && db == f.dbOid {
			live.RelFrozenXID, live.RelMinMXID = to.XID, to.Multi
		}
	}
	return nil
}

// VacuumToast freezes the TOAST table of the relation in the file rel. goopg has
// no pg_class row for it: the relation's horizons are for both.
func VacuumToast(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode, opts vacuum.VacuumOptions) (st vacuum.Stats, ok bool, err error) {
	toast := ToastRelFor(rel)
	if !pool.Exists(toast) {
		return st, false, nil
	}
	defer vacuum.LockRelationForVacuum(toast)()
	opts.Truncate, opts.LockForTruncate = false, nil
	opts.FlushDeadItems, opts.LastDeadItems, opts.MaxDeadItemBytes, opts.Progress = nil, nil, 0, nil
	st, err = vacuum.VacuumWithOptions(pool, mgr, toast, opts)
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
