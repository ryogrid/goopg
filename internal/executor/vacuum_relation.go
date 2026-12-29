package executor

import (
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// The part of vacuum_rel and lazy_vacuum that VACUUM and autovacuum share.

func settingInt(ctx *Context, name string, def int64) int64 {
	return int64(settingFloat(ctx, name, float64(def)))
}

func settingFloat(ctx *Context, name string, def float64) float64 {
	if ctx.GetSetting != nil {
		if raw, ok := ctx.GetSetting(name); ok {
			if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
				return v
			}
		}
	}
	return def
}

func settingBool(ctx *Context, name string, def bool) bool {
	if ctx.GetSetting != nil {
		if raw, ok := ctx.GetSetting(name); ok {
			switch strings.ToLower(strings.TrimSpace(raw)) {
			case "on", "true", "1", "yes":
				return true
			case "off", "false", "0", "no":
				return false
			}
		}
	}
	return def
}

// vacuumDelay is the pacing of a VACUUM or ANALYZE with the settings of ctx.
func vacuumDelay(ctx *Context, costs func() (float64, int), interrupt func() error) *vacuum.Delay {
	return &vacuum.Delay{
		Costs:     costs,
		PageMiss:  int(settingInt(ctx, "vacuum_cost_page_miss", 2)),
		PageDirty: int(settingInt(ctx, "vacuum_cost_page_dirty", 20)),
		Interrupt: interrupt,
	}
}

// commandDelay is vacuumDelay for the commands.
func commandDelay(ctx *Context) *vacuum.Delay {
	return vacuumDelay(ctx, func() (float64, int) {
		return settingFloat(ctx, "vacuum_cost_delay", 0), int(settingInt(ctx, "vacuum_cost_limit", 200))
	}, func() error { return checkInterrupts(ctx) })
}

// indexCleanup is VacOptValue for INDEX_CLEANUP.
type indexCleanup int

const (
	indexCleanupAuto indexCleanup = iota
	indexCleanupOff
	indexCleanupOn
)

// indexCleanupFor takes the option of the command, or else the reloption.
func indexCleanupFor(vs *parser.VacuumStmt, tbl *catalog.Table) indexCleanup {
	switch {
	case vs.NoIndexCleanup:
		return indexCleanupOff
	case vs.ForceIndexCleanup:
		return indexCleanupOn
	case tbl.VacuumIndexCleanupSet:
		switch strings.ToLower(tbl.VacuumIndexCleanup) {
		case "off", "false", "no", "0":
			return indexCleanupOff
		case "on", "true", "yes", "1":
			return indexCleanupOn
		}
	}
	return indexCleanupAuto
}

func (o *vacuumOp) truncates(vs *parser.VacuumStmt, tbl *catalog.Table) bool {
	switch {
	case vs.NoTruncate, vs.ForceTruncate:
		return vs.ForceTruncate
	case tbl.VacuumTruncateSet:
		return tbl.VacuumTruncate
	}
	return settingBool(o.ctx, "vacuum_truncate", true)
}

// vacuumRelation is heap_vacuum_rel for a relation in the file rel. The caller
// holds the VACUUM gate of the relation from here to the end.
func (o *vacuumOp) vacuumRelation(vs *parser.VacuumStmt, vt vacuumTarget, rel storage.RelFileNode, ages vacuum.FreezeAges) (vacuum.Stats, error) {
	ctx, tbl := o.ctx, vt.tbl
	restore, err := restrictSearchPath(ctx)
	if err != nil {
		return vacuum.Stats{}, err
	}
	defer restore()
	start := time.Now()
	opts := vacuum.VacuumOptions{
		FSM: ctx.FSM, VM: ctx.VM, MultiXact: ctx.MultiXact, Delay: ctx.VacuumDelay,
		Truncate:         o.truncates(vs, tbl),
		FailsafeAge:      settingInt(ctx, "vacuum_failsafe_age", 1_600_000_000),
		Horizon:          ctx.TxnMgr.OldestXmin(),
		Aggressive:       vs.Freeze || vs.Full || vs.DisablePageSkipping,
		MaxDeadItemBytes: o.maintenanceWorkMemBytes(),
	}
	if vt.heapRel == nil || vt.toastOf != nil {
		tag := ctx.relLockTag(rel)
		opts.LockForTruncate = TruncateLocker(tag.DB, tag.Rel, ctx.BackendID)
	}
	if tbl.Temp {
		// Only its session sees the rows (GlobalVisTempRels). horizons.spec.
		opts.Horizon = ctx.TxnMgr.OldestXminForProc(int32(ctx.Tx.Handle) - 1)
	}
	if vt.heapRel == nil {
		if err := ctx.lockIndexesOf(tbl, lmgr.RowExclusiveLock); err != nil {
			return vacuum.Stats{}, err
		}
	}
	prog := &vacuum.Progress{}
	defer o.startVacuumProgress(tbl, prog)()
	opts.Progress = prog
	freezing, err := StartFreezing(&opts, ctx.Pool, ctx.TxnMgr, ctx.Catalog, tableCatalogHeapDBOid(ctx), tbl, ages)
	if err != nil {
		return vacuum.Stats{}, err
	}
	for _, w := range opts.Cutoffs.Warnings {
		ctx.AddWarningWithHint("01000", w, vacuum.HeldBackHint)
	}

	cleanup := indexCleanupFor(vs, tbl)
	pass := deadItemsPass{ctx: ctx, tbl: tbl, rel: rel, prog: prog, toastOf: vt.toastOf, main: vt.main,
		vis: vacuum.Visibility{VM: opts.VM, OldestXmin: opts.Horizon}}
	opts.FlushDeadItems = func(tids []storage.ItemPointer) error {
		if cleanup == indexCleanupOff {
			return nil
		}
		return pass.run(tids)
	}
	opts.LastDeadItems = func(stats vacuum.Stats) error {
		if cleanup == indexCleanupOff ||
			cleanup == indexCleanupAuto && pass.passes == 0 && o.bypassIndexes(vt, stats) {
			return nil
		}
		return pass.run(stats.DeadTIDs)
	}
	stats, err := vacuum.VacuumWithOptions(ctx.Pool, ctx.TxnMgr, rel, opts)
	if err != nil {
		return stats, err
	}

	if !vt.idsOnly {
		// vac_update_relstats, and pg_class keeps it over a restart (take2 P1-03).
		oldPages, oldTuples := 0, float64(-1)
		if st := tbl.Stats; st != nil && st.Analyzed {
			oldPages, oldTuples = st.Pages, float64(st.RowCount)
		}
		tuples := vacuum.EstimateRelTuples(oldPages, oldTuples, stats.TotalPages, stats.Pages, float64(stats.LiveTuples))
		if tuples >= 0 {
			ctx.Catalog.UpdateRelStats(tbl, stats.RelPages, int64(tuples))
			snapshotRelAllVisible(ctx, tbl, stats.RelPages)
			// Non-fatal, as for the statistics of ANALYZE: the cleaning is done.
			_ = persistRelSize(ctx, tbl, int64(tuples), stats.RelPages)
		}
		if im, ok := underlyingInMemory(ctx.Catalog); ok && vt.toastOf != nil {
			im.SetToastState(vt.toastOf, tbl)
		}
		reportVacuum(ctx, tbl.OID, int64(max(tuples, 0)), int64(stats.RecentlyDead), start)
	} else {
		reportVacuum(ctx, tbl.OID, int64(stats.LiveTuples), int64(stats.RecentlyDead), start)
	}

	if err := freezing.Finish(stats); err != nil {
		return stats, err
	}
	// The relcache init files of a PostgreSQL that opens the directory contain
	// the nailed relations (RegisterInvalidationMessage). M0106-0010.
	if isNailedCatalogOID(tbl.OID) {
		ctx.TxnMgr.SetRelcacheInvalPending()
	}
	return stats, nil
}

func reportVacuum(ctx *Context, oid uint32, live, dead int64, start time.Time) {
	if shouldTrackCounts(ctx) {
		relStats.reportVacuum(relKey(ctx, oid), live, dead, ctx.Autovacuum, start)
	}
}

// bypassIndexes says that there are so few dead items that the indexes are not
// worth reading (lazy_vacuum). The items stay for a later VACUUM.
func (o *vacuumOp) bypassIndexes(vt vacuumTarget, stats vacuum.Stats) bool {
	const maxItemBytes, pagesFraction = 32 * 1024 * 1024, 0.02
	if vacuum.DeadItemsBytes(stats.DeadTIDs) >= maxItemBytes ||
		vt.toastOf == nil && len(o.ctx.Catalog.IndexesOnTable(vt.tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))) == 0 {
		return false
	}
	return float64(deadItemBlocks(stats.DeadTIDs)) < float64(stats.TotalPages)*pagesFraction
}

func deadItemBlocks(tids []storage.ItemPointer) (n int) {
	for i, t := range tids {
		if i == 0 || t.Block != tids[i-1].Block {
			n++
		}
	}
	return n
}

// deadItemsPass is the part of lazy_vacuum that removes the index entries of
// dead items, and then the items.
type deadItemsPass struct {
	ctx    *Context
	tbl    *catalog.Table
	rel    storage.RelFileNode
	prog   *vacuum.Progress
	vis    vacuum.Visibility
	passes int
	// for a TOAST relation
	toastOf *catalog.Table
	main    storage.RelFileNode
}

func (p *deadItemsPass) run(tids []storage.ItemPointer) error {
	if len(tids) == 0 {
		return nil
	}
	p.passes++
	p.prog.Phase.Store(vacuum.PhaseVacuumIndex)
	clean, err := p.indexes(tids)
	p.prog.IndexVacuumCount.Add(1)
	if err != nil || !clean {
		return err
	}
	p.prog.Phase.Store(vacuum.PhaseVacuumHeap)
	if _, err := vacuum.VacuumDeadItems(p.ctx.Pool, p.rel, tids, p.vis, p.ctx.VacuumDelay); err != nil {
		return err
	}
	p.prog.HeapBlksVacuumed.Add(int64(deadItemBlocks(tids)))
	return nil
}

// indexes removes the entries of tids from the B-trees of the table, and says
// whether no index can have one any more. Only then can the items be used again:
// goopg cleans no other index types, and does not know all indexes that a system
// catalog has on disk (M0145-0008v).
func (p *deadItemsPass) indexes(tids []storage.ItemPointer) (clean bool, err error) {
	ctx, tbl := p.ctx, p.tbl
	vacuumIndex := func(tree *nbtree.BTree) error {
		_, err := tree.VacuumIndexPagesWith(tids, func(dirtied bool) error {
			ctx.VacuumDelay.Page(dirtied)
			return ctx.VacuumDelay.Point()
		})
		return err
	}
	if p.toastOf != nil {
		toast, err := ctx.openToast(p.main)
		if err != nil {
			return false, err
		}
		return true, vacuumIndex(toast.index)
	}
	clean = tbl.OID >= firstNormalObjectOID && tbl.Schema != "pg_toast"
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if idx.Method != "btree" {
			clean = false
			continue
		}
		file := ctx.Catalog.IndexRelFileNode(idx)
		if !ctx.Pool.Exists(file) {
			clean = false // its CREATE INDEX is not that far yet
			continue
		}
		tree, err := openIndexBTree(ctx, idx, file)
		if err != nil {
			return false, err
		}
		if err := vacuumIndex(tree); err != nil {
			return false, err
		}
	}
	return clean, nil
}

// maintenanceWorkMemBytes is maintenance_work_mem, or autovacuum_work_mem in a
// worker if that is set, in bytes; 0 when unknown.
func (o *vacuumOp) maintenanceWorkMemBytes() int64 {
	if kb := settingInt(o.ctx, "autovacuum_work_mem", -1); o.ctx.Autovacuum && kb >= 0 {
		return max(kb, 64) * 1024
	}
	return max(settingInt(o.ctx, "maintenance_work_mem", 0), 0) * 1024
}
