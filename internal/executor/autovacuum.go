package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// The worker of autovacuum.c: what one database needs, and doing it. The
// launcher in internal/postmaster/autovacuum says when and where.

var errLockNotAvailable = errors.New("lock not available")

// AutovacuumWorker cleans one database once (do_autovacuum).
type AutovacuumWorker struct {
	// NewContext gives a context for a command in the database, with the
	// settings of the configuration file.
	NewContext func() *Context
	Database   uint32
	Name       string
	// FreezeAll is for a database without connections or a template: its
	// rows are frozen at once.
	FreezeAll bool
	Log       *slog.Logger
	// Claim takes the table for this worker, or says that another has it.
	Claim func(oid uint32, shared bool) (release func(), ok bool)
	// Balance says whether the worker shares the cost limit with others, and
	// Sharing how many do.
	Balance func(on bool)
	Sharing func() int
	// Activity gets what pg_stat_activity shows.
	Activity func(query string)
}

// AutovacuumActive is AutoVacuumingActive.
func AutovacuumActive(ctx *Context) bool {
	return settingBool(ctx, "autovacuum", true) && settingBool(ctx, "track_counts", true)
}

// NoteAutovacuum is pgstat_report_autovac.
func NoteAutovacuum(dbOid uint32) {
	dbStats.noteFlush(dbOid, nil)
}

// DatabaseHasStats says whether somebody has used the database since the
// statistics began.
func DatabaseHasStats(dbOid uint32) bool {
	dbStats.mu.Lock()
	defer dbStats.mu.Unlock()
	_, ok := dbStats.databases[catalog.NamespaceDBOid(dbOid)]
	return ok
}

// SetDeadRowsForTest gives a relation of ctx's database statistics.
func SetDeadRowsForTest(ctx *Context, oid uint32, dead int64) {
	relStats.mu.Lock()
	defer relStats.mu.Unlock()
	relStats.shared[relKey(ctx, oid)] = &relStatCounters{deltaDead: dead}
}

// AutovacuumNeed is the result of relation_needs_vacanalyze.
type AutovacuumNeed struct {
	Vacuum, Analyze bool
	// Wraparound says that the VACUUM must not be left out.
	Wraparound bool
}

// AutovacuumNeeds is relation_needs_vacanalyze for a relation of the database of
// ctx, with the horizons ids.
func AutovacuumNeeds(ctx *Context, tbl *catalog.Table, ids FrozenIDs) (need AutovacuumNeed) {
	ages := vacuum.DefaultFreezeAges()
	ages.Read(settingReader(ctx))
	maxAge, multiMaxAge := ages.MaxAge, ages.MultiMaxAge
	if ctx.MultiXact != nil {
		multiMaxAge = ctx.MultiXact.FreezeMaxAge(multiMaxAge)
	}
	if tbl.AutovacuumFreezeMaxAgeSet {
		maxAge = min(maxAge, int64(tbl.AutovacuumFreezeMaxAge))
	}
	if tbl.AutovacuumMultixactFreezeMaxAgeSet {
		multiMaxAge = min(multiMaxAge, int64(tbl.AutovacuumMultixactFreezeMaxAge))
	}
	if ctx.TxnMgr != nil && ids.XID >= storage.FirstNormalTransactionID {
		need.Wraparound = int64(int32(ctx.TxnMgr.NextXID()-ids.XID)) > maxAge
	}
	if !need.Wraparound && ctx.MultiXact != nil && ids.Multi != multixact.InvalidMultiXactId {
		need.Wraparound = int64(int32(ctx.MultiXact.Next()-ids.Multi)) > multiMaxAge
	}
	need.Vacuum = need.Wraparound
	if tbl.AutovacuumEnabledSet && !tbl.AutovacuumEnabled || !AutovacuumActive(ctx) {
		return need
	}
	st, ok := relStats.get(relKey(ctx, tbl.OID))
	if !ok {
		return need
	}

	or := func(set bool, reloption, setting float64) float32 {
		if set {
			return float32(reloption)
		}
		return float32(setting)
	}
	vacBase := or(tbl.AutovacuumVacuumThresholdSet, float64(tbl.AutovacuumVacuumThreshold), settingFloat(ctx, "autovacuum_vacuum_threshold", 50))
	vacScale := or(tbl.AutovacuumVacuumScaleFactorSet, tbl.AutovacuumVacuumScaleFactor, settingFloat(ctx, "autovacuum_vacuum_scale_factor", 0.2))
	vacMax := or(tbl.AutovacuumVacuumMaxThresholdSet, float64(tbl.AutovacuumVacuumMaxThreshold), settingFloat(ctx, "autovacuum_vacuum_max_threshold", 100_000_000))
	insBase := or(tbl.AutovacuumVacuumInsertThresholdSet, float64(tbl.AutovacuumVacuumInsertThreshold), settingFloat(ctx, "autovacuum_vacuum_insert_threshold", 1000))
	insScale := or(tbl.AutovacuumVacuumInsertScaleFactorSet, tbl.AutovacuumVacuumInsertScaleFactor, settingFloat(ctx, "autovacuum_vacuum_insert_scale_factor", 0.2))
	anlBase := or(tbl.AutovacuumAnalyzeThresholdSet, float64(tbl.AutovacuumAnalyzeThreshold), settingFloat(ctx, "autovacuum_analyze_threshold", 50))
	anlScale := or(tbl.AutovacuumAnalyzeScaleFactorSet, tbl.AutovacuumAnalyzeScaleFactor, settingFloat(ctx, "autovacuum_analyze_scale_factor", 0.1))

	var tuples float32
	pages := 0
	if s := tbl.Stats; s != nil && s.Analyzed {
		tuples, pages = float32(max(s.RowCount, 0)), s.Pages
	}
	vacAt := vacBase + vacScale*tuples
	if vacMax >= 0 && vacAt > vacMax {
		vacAt = vacMax
	}
	if float32(st.deltaDead) > vacAt {
		need.Vacuum = true
	}
	if ins := float32(st.insSinceVacuum); !need.Vacuum && insBase >= 0 && ins > insBase {
		unfrozen := float32(1)
		if frozen := int(ctx.VM.CountAllFrozen(ctx.Catalog.RelFileNode(tbl))); pages > 0 && frozen > 0 {
			unfrozen = 1 - float32(min(frozen, pages))/float32(pages)
		}
		need.Vacuum = ins > insBase+insScale*tuples*unfrozen
	}
	need.Analyze = float32(st.changedTuples) > anlBase+anlScale*tuples && tbl.OID != catalog.StatisticRelationId
	return need
}

func settingReader(ctx *Context) func(string) (int64, bool) {
	return func(name string) (int64, bool) {
		v := settingInt(ctx, name, math.MinInt64)
		return v, v != math.MinInt64
	}
}

// autovacuumFreezeAges is what table_recheck_autovac and do_autovacuum choose.
func (w *AutovacuumWorker) freezeAges(ctx *Context, tbl *catalog.Table) vacuum.FreezeAges {
	ages := vacuum.DefaultFreezeAges()
	ages.Read(settingReader(ctx))
	if w.FreezeAll {
		ages.MinAge, ages.TableAge, ages.MultiMinAge, ages.MultiTableAge = 0, 0, 0, 0
	}
	for _, o := range []struct {
		set bool
		v   int
		to  *int64
	}{
		{tbl.AutovacuumFreezeMinAgeSet, tbl.AutovacuumFreezeMinAge, &ages.MinAge},
		{tbl.AutovacuumFreezeTableAgeSet, tbl.AutovacuumFreezeTableAge, &ages.TableAge},
		{tbl.AutovacuumMultixactFreezeMinAgeSet, tbl.AutovacuumMultixactFreezeMinAge, &ages.MultiMinAge},
		{tbl.AutovacuumMultixactFreezeTableAgeSet, tbl.AutovacuumMultixactFreezeTableAge, &ages.MultiTableAge},
	} {
		if o.set {
			*o.to = int64(o.v)
		}
	}
	return ages
}

// Run cleans what needs it. An error with one table does not keep it from the
// others.
func (w *AutovacuumWorker) Run(stop context.Context) error {
	ctx := w.NewContext()
	targets, err := w.targets(ctx)
	if err != nil {
		return err
	}
	did, busy := false, false
	for _, t := range targets {
		if stop.Err() != nil {
			return stop.Err()
		}
		if !w.need(ctx, t).any() {
			continue
		}
		release, ok := w.Claim(t.tbl.OID, t.heapRel != nil && t.heapRel.DBOid == 0)
		if !ok {
			busy = true
			continue
		}
		func() {
			defer release()
			// Another worker can have finished it since.
			ctx := w.NewContext()
			ctx.Ctx = stop
			if ids, ok, err := (frozenStore{pool: ctx.Pool, mgr: ctx.TxnMgr}).relation(tableCatalogHeapDBOid(ctx), t.tbl.OID); err == nil && ok {
				t.ids = ids
			}
			if need := w.need(ctx, t); need.any() && (t.idsOnly || t.toastOf != nil || relationStillExists(ctx, t.tbl)) {
				did = true
				w.process(ctx, t, need)
			}
		}()
	}
	if did || !busy {
		return UpdateDatabaseFrozenIDs(ctx.Pool, ctx.TxnMgr, ctx.MultiXact, ctx.Catalog, tableCatalogHeapDBOid(ctx))
	}
	return nil
}

func (n AutovacuumNeed) any() bool { return n.Vacuum || n.Analyze }

func (w *AutovacuumWorker) need(ctx *Context, t vacuumTarget) AutovacuumNeed {
	need := AutovacuumNeeds(ctx, t.tbl, t.ids)
	need.Analyze = need.Analyze && !t.idsOnly && !t.tbl.ForeignDroppedColumn
	if t.toastOf != nil {
		need.Analyze = false
	}
	return need
}

// targets are the tables and materialized views of the database. Temporary ones
// belong to their session, and a partitioned table has no rows.
func (w *AutovacuumWorker) targets(ctx *Context) ([]vacuumTarget, error) {
	op := &vacuumOp{plan: &optimizer.Utility{Stmt: &parser.VacuumStmt{}}, ctx: ctx}
	all, terr := op.expandVacuumTargets(&parser.VacuumStmt{})
	if terr != nil {
		return nil, terr
	}
	// The table in memory does not have the horizons in every database.
	rows := map[uint32]FrozenIDs{}
	dbOid := tableCatalogHeapDBOid(ctx)
	if ctx.Pool.Exists(classHeap(dbOid)) {
		err := frozenStore{pool: ctx.Pool, mgr: ctx.TxnMgr}.forEach(classHeap(dbOid), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
			if oid, ids, ok := ClassFrozenIDs(cols); ok {
				if has, two := rows[oid]; two {
					ids.lower(has)
				}
				rows[oid] = ids
			}
			return false, nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := all[:0]
	for _, t := range all {
		if t.tbl.Temp || t.tbl.PartitionMethod != "" {
			continue
		}
		if !t.idsOnly {
			var ok bool
			if t.ids, ok = rows[t.tbl.OID]; !ok {
				t.ids = FrozenIDs{XID: t.tbl.RelFrozenXID, Multi: t.tbl.RelMinMXID}
			}
		}
		out = append(out, t)
	}
	for _, t := range out {
		if toast, ok := toastTarget(ctx, t.tbl); ok && !t.idsOnly {
			if len(t.tbl.ToastReloptions) == 0 {
				toast.tbl = withAutovacuumOptions(t.tbl, toast.tbl)
			}
			if toast.ids, ok = rows[toast.tbl.OID]; !ok {
				toast.ids = FrozenIDs{XID: toast.tbl.RelFrozenXID, Multi: toast.tbl.RelMinMXID}
			}
			out = append(out, toast)
		}
	}
	return out, nil
}

// withAutovacuumOptions is toast with the options of its table, which count if it
// has none.
func withAutovacuumOptions(tbl, toast *catalog.Table) *catalog.Table {
	t := *tbl
	t.OID, t.RelFileNodeOID, t.Schema, t.Name = toast.OID, toast.RelFileNodeOID, toast.Schema, toast.Name
	t.Columns, t.Stats, t.RelFrozenXID, t.RelMinMXID = toast.Columns, toast.Stats, toast.RelFrozenXID, toast.RelMinMXID
	return &t
}

// process is autovacuum_do_vac_analyze.
func (w *AutovacuumWorker) process(ctx *Context, t vacuumTarget, need AutovacuumNeed) {
	tbl := t.tbl
	rname := schemaQualify(tbl.QualifiedName())
	name := w.Name + "." + rname
	verb, activity := "vacuum", "autovacuum: VACUUM "
	switch {
	case need.Vacuum && need.Analyze:
		activity += "ANALYZE "
	case !need.Vacuum:
		verb, activity = "analyze", "autovacuum: ANALYZE "
	}
	activity += rname
	if need.Wraparound {
		activity += " (to prevent wraparound)"
	}
	w.Activity(activity)
	defer w.Activity("")

	balance := !(tbl.AutovacuumVacuumCostLimitSet && tbl.AutovacuumVacuumCostLimit > 0) &&
		!(tbl.AutovacuumVacuumCostDelaySet && tbl.AutovacuumVacuumCostDelay >= 0)
	w.Balance(balance)
	defer w.Balance(true)

	ctx.Autovacuum = true
	rel := ctx.Catalog.RelFileNode(tbl)
	wanted := rel
	if t.heapRel != nil {
		rel, wanted = *t.heapRel, *t.heapRel
	}
	if t.toastOf != nil {
		wanted = ctx.Catalog.RelFileNode(t.toastOf)
	}
	canceled := func() bool { return false }
	if !need.Wraparound {
		var done func()
		canceled, done = cancelableAutovacuum(ctx)
		defer done()
	}
	ctx.VacuumDelay = vacuumDelay(ctx, func() (float64, int) { return w.costs(ctx, tbl, balance) }, func() error {
		if canceled() {
			return errAutovacuumCanceled
		}
		if ctx.Ctx.Err() != nil {
			return &ExecError{Code: "57P01", Message: "terminating autovacuum process due to administrator command"}
		}
		// The same for one who waits at the gate, without a lock identity.
		if !need.Wraparound && vacuum.RelationWantedFor(wanted) > w.deadlockTimeout(ctx) {
			return errAutovacuumCanceled
		}
		return nil
	})

	defer func() {
		if r := recover(); r != nil {
			w.Log.Error("autovacuum: panic", "table", name, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	logAfter := settingInt(ctx, "log_autovacuum_min_duration", 600_000)
	if tbl.LogAutovacuumMinDurationSet && tbl.LogAutovacuumMinDuration >= 0 {
		logAfter = int64(tbl.LogAutovacuumMinDuration)
	}
	report := func(err error, verb string, start time.Time, msg func() string) bool {
		if err != nil && canceled() {
			err = errAutovacuumCanceled // it can have stopped at any wait
		}
		switch {
		case errors.Is(err, errLockNotAvailable):
			if logAfter >= 0 {
				w.Log.Info(fmt.Sprintf("skipping %s of \"%s\" --- lock not available", verb, tbl.Name))
			}
			return false
		case err != nil:
			msg, code := err.Error(), "XX000"
			if ee := (*ExecError)(nil); errors.As(err, &ee) {
				msg, code = ee.Message, ee.Code
			}
			w.Log.Error(msg, "sqlstate", code, "context", fmt.Sprintf("automatic %s of table \"%s\"", verb, name))
			return false
		}
		if logAfter == 0 || logAfter > 0 && time.Since(start).Milliseconds() >= logAfter {
			w.Log.Info(msg(), "elapsed", time.Since(start).Round(time.Microsecond))
		}
		return true
	}

	if need.Vacuum {
		start := time.Now()
		stats, err := w.vacuum(ctx, t, rel, need.Wraparound)
		if ok := report(err, verb, start, func() string { return vacuumLog(name, stats, need.Wraparound) }); !ok {
			return
		}
	}
	if need.Analyze {
		start := time.Now()
		err := w.analyze(ctx, tbl)
		report(err, "analyze", start, func() string { return fmt.Sprintf("automatic analyze of table \"%s\"", name) })
	}
	for _, m := range ctx.Warnings {
		w.Log.Warn(m, "table", name)
	}
	for _, m := range ctx.WarningsWithHint {
		w.Log.Warn(m.Message, "table", name, "hint", m.Hint)
	}
}

var errAutovacuumCanceled = &ExecError{Code: "57014", Message: "canceling autovacuum task"}

// autovacuumCancel has, for the lock identity of a worker that works on a table, what
// cancels that work. A worker that prevents wraparound is not in it.
var autovacuumCancel sync.Map // lmgr.BackendID -> func()

// cancelableAutovacuum lets those who wait for a lock of ctx cancel its work, until
// done is called.
func cancelableAutovacuum(ctx *Context) (canceled func() bool, done func()) {
	outer := ctx.Ctx
	inner, cancel := context.WithCancel(outer)
	var flag atomic.Bool
	ctx.Ctx = inner
	if ctx.BackendID != 0 {
		autovacuumCancel.Store(ctx.BackendID, func() {
			flag.Store(true)
			cancel()
		})
	}
	return flag.Load, func() {
		autovacuumCancel.Delete(ctx.BackendID)
		cancel()
		ctx.Ctx = outer
	}
}

// cancelBlockingAutovacuum is what ProcSleep does when the deadlock check found that
// an autovacuum worker holds the lock that b waits for (DS_BLOCKED_BY_AUTOVACUUM).
func cancelBlockingAutovacuum(b lmgr.BackendID, tag lmgr.LockTag, mode lmgr.Mode) {
	for h, held := range tableLockMgr.Holders(tag) {
		if h != b && lmgr.ConflictsWith(mode, held) {
			if cancel, ok := autovacuumCancel.Load(h); ok {
				cancel.(func())()
			}
		}
	}
}

func (w *AutovacuumWorker) deadlockTimeout(ctx *Context) time.Duration {
	return time.Duration(settingFloat(ctx, "deadlock_timeout", 1000) * float64(time.Millisecond))
}

// costs is VacuumUpdateCosts in a worker.
func (w *AutovacuumWorker) costs(ctx *Context, tbl *catalog.Table, balance bool) (delay float64, limit int) {
	delay = settingFloat(ctx, "autovacuum_vacuum_cost_delay", 2)
	if tbl.AutovacuumVacuumCostDelaySet && tbl.AutovacuumVacuumCostDelay >= 0 {
		delay = tbl.AutovacuumVacuumCostDelay
	} else if delay < 0 {
		delay = settingFloat(ctx, "vacuum_cost_delay", 0)
	}
	if tbl.AutovacuumVacuumCostLimitSet && tbl.AutovacuumVacuumCostLimit > 0 {
		return delay, tbl.AutovacuumVacuumCostLimit
	}
	if limit = int(settingInt(ctx, "autovacuum_vacuum_cost_limit", -1)); limit <= 0 {
		limit = int(settingInt(ctx, "vacuum_cost_limit", 200))
	}
	if balance {
		limit = max(limit/max(w.Sharing(), 1), 1)
	}
	return delay, limit
}

func (w *AutovacuumWorker) vacuum(ctx *Context, t vacuumTarget, rel storage.RelFileNode, wraparound bool) (stats vacuum.Stats, err error) {
	defer tableLockMgr.ReleaseAll(ctx.BackendID)
	vs := &parser.VacuumStmt{}
	op := &vacuumOp{plan: &optimizer.Utility{Stmt: vs}, ctx: ctx}
	if t.toastOf != nil {
		stats, ok, err := op.vacuumToast(vs, t, !wraparound, w.freezeAges(ctx, t.tbl))
		if err == nil && !ok {
			err = errLockNotAvailable
		}
		return stats, err
	}
	var release func()
	if t.heapRel != nil {
		ok := true
		if wraparound {
			release = vacuum.LockRelationForVacuum(rel)
		} else if release, ok = vacuum.TryLockRelationForVacuum(rel); !ok {
			return stats, errLockNotAvailable
		}
	} else {
		if wraparound {
			err = ctx.lockForMaintenance(rel, lmgr.ShareUpdateExclusiveLock)
		} else if !ctx.tryAcquireMaintenanceLock(rel, lmgr.ShareUpdateExclusiveLock) {
			err = errLockNotAvailable
		}
		if err != nil {
			return stats, err
		}
		var ok bool
		if rel, release, ok, err = ctx.gateRelation(t.tbl, lmgr.ShareUpdateExclusiveLock, !wraparound); err != nil {
			return stats, err
		} else if !ok {
			return stats, errLockNotAvailable
		}
	}
	defer release()
	return op.vacuumRelation(vs, t, rel, w.freezeAges(ctx, t.tbl))
}

// analyze is analyze_rel in a transaction of its own.
func (w *AutovacuumWorker) analyze(ctx *Context, tbl *catalog.Table) (err error) {
	defer tableLockMgr.ReleaseAll(ctx.BackendID)
	rel := ctx.Catalog.RelFileNode(tbl)
	if !ctx.tryAcquireMaintenanceLock(rel, lmgr.ShareUpdateExclusiveLock) {
		return errLockNotAvailable
	}
	ctx.StatsTarget = int(settingInt(ctx, "default_statistics_target", upstreamDefaultStatsTarget))
	return inOwnTransaction(ctx, func() error { return analyzeRel(ctx, tbl, nil, false) })
}

// vacuumLog is the start of what heap_vacuum_rel logs.
func vacuumLog(name string, st vacuum.Stats, wraparound bool) string {
	var b strings.Builder
	b.WriteString("automatic ")
	if wraparound {
		b.WriteString("vacuum to prevent wraparound of table ")
	} else {
		b.WriteString("vacuum of table ")
	}
	percent := 100.0
	if st.TotalPages > 0 {
		percent = 100 * float64(st.Pages) / float64(st.TotalPages)
	}
	fmt.Fprintf(&b, "\"%s\": pages: %d removed, %d remain, %d scanned (%.2f%% of total); tuples: %d removed, %d remain, %d are dead but not yet removable",
		name, st.TotalPages-st.RelPages, st.RelPages, st.Pages, percent, st.Dead, st.LiveTuples+st.RecentlyDead, st.RecentlyDead)
	return b.String()
}
