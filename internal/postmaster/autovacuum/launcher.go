// Package autovacuum implements goopg's background autovacuum
// launcher and worker infrastructure (M0019).
//
// v0 provides a ticker-driven launcher that periodically scans the
// catalog for user tables and dispatches vacuum/analyze workers.
package autovacuum

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Launcher dispatches autovacuum and autoanalyze workers at a
// configurable interval.
type Launcher struct {
	Pool   *storage.Pool
	TxnMgr *transam.Manager
	Cat    catalog.Catalog
	// FSM, when non-nil, is updated by each autovacuum pass so
	// subsequent INSERT operations can reuse freed pages (M0046-0003).
	FSM *storage.FSM
	// VM, when non-nil, gets ALL_VISIBLE bits set per page after
	// autovacuum so index-only scans can skip heap fetches (M0046-0004).
	VM *storage.VisibilityMap

	// MultiXact is the process-shared MultiXact member store, passed to
	// vacuum.Analyze so its live-row count resolves an updater-bearing multi
	// xmax to its updater rather than undercounting an only-row-locked tuple.
	// nil disables the multi path (single-holder behaviour). M0118-0003.
	MultiXact *multixact.Store

	// NapInterval is the time between launcher wakeups.
	NapInterval time.Duration

	// MinVacuumAge is the minimum time between vacuums of the same table.
	MinVacuumAge time.Duration

	// MinAnalyzeAge is the minimum time between analyzes of the same table.
	MinAnalyzeAge time.Duration

	// WorkerLimit caps the number of concurrent vacuum/analyze workers.
	WorkerLimit int

	// GUCs, when non-nil, supplies autovacuum_* / vacuum_freeze_* values;
	// nil falls back to upstream boot defaults.
	GUCs *misc.Registry

	// OnRunStart / OnRunEnd are optional hooks called at the start
	// and end of Run(), so the caller can register the autovacuum
	// launcher goroutine in the activity registry.
	OnRunStart func()
	OnRunEnd   func()

	lastVacuum  map[string]time.Time // key: qualified table name
	lastAnalyze map[string]time.Time

	logger *slog.Logger
}

// NewLauncher creates a Launcher with the given dependencies.
func NewLauncher(pool *storage.Pool, txnMgr *transam.Manager, cat catalog.Catalog) *Launcher {
	return &Launcher{
		Pool:          pool,
		TxnMgr:        txnMgr,
		Cat:           cat,
		NapInterval:   60 * time.Second,
		MinVacuumAge:  60 * time.Second,
		MinAnalyzeAge: 60 * time.Second,
		WorkerLimit:   1,
		lastVacuum:    make(map[string]time.Time),
		lastAnalyze:   make(map[string]time.Time),
	}
}

// SetLogger attaches a structured logger.
func (l *Launcher) SetLogger(logger *slog.Logger) {
	l.logger = logger
}

// Run starts the launcher loop. It blocks until ctx is cancelled.
func (l *Launcher) Run(ctx context.Context) error {
	if l.OnRunStart != nil {
		l.OnRunStart()
	}
	if l.OnRunEnd != nil {
		defer l.OnRunEnd()
	}
	log := l.logger
	if log == nil {
		log = slog.Default()
	}
	log.Info("autovacuum launcher starting",
		"nap", l.NapInterval,
		"workers", l.WorkerLimit)

	nap := l.napTime()
	ticker := time.NewTicker(nap)
	defer ticker.Stop()
	// A reload can change autovacuum_naptime.
	reread := time.NewTicker(min(nap, time.Second))
	defer reread.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("autovacuum launcher stopped")
			return ctx.Err()
		case <-reread.C:
			if now := l.napTime(); now != nap {
				nap = now
				ticker.Reset(nap)
			}
		case <-ticker.C:
			l.tick(ctx, log)
		}
	}
}

// napTime is autovacuum_naptime, or NapInterval without settings.
func (l *Launcher) napTime() time.Duration {
	if l.GUCs != nil {
		if v, ok := l.GUCs.Get("autovacuum_naptime"); ok {
			if n, err := strconv.Atoi(v.Display()); err == nil && n > 0 {
				return time.Duration(n) * time.Second
			}
		}
	}
	return l.NapInterval
}

func (l *Launcher) tick(ctx context.Context, log *slog.Logger) {
	log.Debug("autovacuum launcher tick")

	p := l.params()
	if err := l.vacuumOldDatabase(log, p); err != nil {
		log.Error("autovacuum: vacuum to prevent wraparound failed", "error", err)
	}
	tables := l.loadTables()
	if len(tables) == 0 {
		return
	}

	now := time.Now()

	// Collect candidates with decisions, then process anti-wraparound
	// relations first (oldest relfrozenxid), matching upstream's
	// wraparound-at-risk priority (autovacuum.c:1145–1195).
	type cand struct {
		tbl   *catalog.Table
		key   string
		rel   storage.RelFileNode
		wrap  bool
		doVac bool
		doAnl bool
	}
	var cands []cand
	for _, tbl := range tables {
		select {
		case <-ctx.Done():
			return
		default:
		}
		key := tbl.Schema + "." + tbl.Name
		rel := l.Cat.RelFileNode(tbl)
		wrap := l.wraparound(tbl, p)
		enabled := !(tbl.AutovacuumEnabledSet && !tbl.AutovacuumEnabled)
		cands = append(cands, cand{tbl: tbl, key: key, rel: rel, wrap: wrap,
			doVac: wrap || (enabled && l.needsVacuum(tbl)),
			doAnl: enabled && l.needsAnalyze(tbl)})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].wrap != cands[j].wrap {
			return cands[i].wrap
		}
		return cands[i].tbl.RelFrozenXID < cands[j].tbl.RelFrozenXID
	})

	for _, c := range cands {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if c.doVac {
			vacWallOK := true
			if !c.wrap {
				if last, ok := l.lastVacuum[c.key]; ok && now.Sub(last) < l.MinVacuumAge {
					vacWallOK = false
				}
			}
			if vacWallOK {
				l.runVacuum(log, c.tbl, c.key, c.rel, c.wrap, p, now)
			}
		}

		if c.doAnl {
			anlWallOK := true
			if last, ok := l.lastAnalyze[c.key]; ok && now.Sub(last) < l.MinAnalyzeAge {
				anlWallOK = false
			}
			if anlWallOK {
				l.runAnalyze(log, c.tbl, c.key, now)
			}
		}
	}
}

// vacuumOldDatabase vacuums the database with the oldest datfrozenxid or
// datminmxid if that is too old, also one that nobody can connect to
// (do_start_worker). Else it would hold back the truncation of pg_xact.
func (l *Launcher) vacuumOldDatabase(log *slog.Logger, p avParams) error {
	if l.TxnMgr == nil || l.Pool == nil {
		return nil
	}
	old, ok, err := executor.OldestFrozenIDs(l.Pool, l.TxnMgr, l.MultiXact)
	if err != nil || !ok {
		return err
	}
	var db uint32
	if int64(int32(l.TxnMgr.NextXID()-old.XID)) > p.freeze.MaxAge {
		db = old.XIDDatabase
	} else if l.MultiXact != nil && int64(int32(l.MultiXact.Next()-old.Multi)) > l.MultiXact.FreezeMaxAge(p.freeze.MultiMaxAge) {
		db = old.MultiDatabase
	} else {
		return nil
	}
	log.Info("autovacuum: vacuuming a database to prevent wraparound", "oid", db, "datfrozenxid", old.XID, "datminmxid", old.Multi)
	ctx := executor.NewContext()
	ctx.Pool, ctx.TxnMgr, ctx.Catalog, ctx.MultiXact = l.Pool, l.TxnMgr, l.Cat, l.MultiXact
	ctx.FSM, ctx.VM, ctx.CurrentDatabaseOid = l.FSM, l.VM, db
	if l.GUCs != nil {
		ctx.GetSetting = func(name string) (string, bool) {
			v, ok := l.GUCs.Get(name)
			return v.Value, ok
		}
	}
	return executor.VacuumDatabase(ctx)
}

// runVacuum executes one autovacuum pass for a table. Anti-wraparound passes
// run aggressively and ignore VM skips; regular passes skip all-visible pages
// and honor the relfrozenxid skip-guard.
func (l *Launcher) runVacuum(log *slog.Logger, tbl *catalog.Table,
	key string, rel storage.RelFileNode, wrap bool, p avParams, now time.Time) {

	// One VACUUM per relation, first heap pass through second (PG's
	// autovacuum takes ShareUpdateExclusiveLock with
	// ConditionalLockRelationOid and skips a table it cannot lock;
	// M0145-0008v).
	release, ok := vacuum.TryLockRelationForVacuum(rel)
	if !ok {
		log.Info("autovacuum: skipping vacuum, relation busy", "table", key)
		return
	}
	defer release()
	if rewriteInProgress(l.Cat, tbl, rel) {
		log.Info("autovacuum: skipping vacuum, relation locked", "table", key)
		return
	}
	log.Info("autovacuum: running vacuum", "table", key, "wraparound", wrap)
	vo := vacuum.VacuumOptions{
		FSM: l.FSM, VM: l.VM, MultiXact: l.MultiXact, Horizon: l.OldestXmin(),
		Truncate: true, FailsafeAge: p.failsafeAge,
		LockForTruncate: executor.TruncateLocker(rel.DBOid, tbl.OID, 0),
	}
	// Cost pacing: autovacuum_vacuum_cost_delay defaults to 2 ms upstream;
	// limit -1 defers to vacuum_cost_limit (200).
	dl := int64(2)
	if v, ok := l.gucInt("autovacuum_vacuum_cost_delay"); ok {
		if v < 0 {
			dl = 0
		} else {
			dl = v
		}
	}
	vo.CostDelayMS = dl
	limit := int64(200)
	if v, ok := l.gucInt("autovacuum_vacuum_cost_limit"); ok && v > 0 {
		limit = v
	} else if v, ok := l.gucInt("vacuum_cost_limit"); ok && v > 0 {
		limit = v
	}
	vo.CostLimit = limit
	vo.CostPageHit, vo.CostPageMiss, vo.CostPageDirty = 1, 2, 20
	ages := p.freeze
	if tbl.AutovacuumFreezeMinAgeSet {
		ages.MinAge = int64(tbl.AutovacuumFreezeMinAge)
	}
	if tbl.AutovacuumMultixactFreezeMinAgeSet {
		ages.MultiMinAge = int64(tbl.AutovacuumMultixactFreezeMinAge)
	}
	dbOid := catalog.NamespaceDBOid(tbl.DBOid)
	freezing, err := executor.StartFreezing(&vo, l.Pool, l.TxnMgr, l.Cat, dbOid, tbl, ages)
	if err != nil {
		log.Error("autovacuum: vacuum failed", "table", key, "error", err)
		return
	}
	for _, w := range vo.Cutoffs.Warnings {
		log.Warn(w, "table", key, "hint", vacuum.HeldBackHint)
	}
	stats, err := vacuum.VacuumWithOptions(l.Pool, l.TxnMgr, rel, vo)
	if err != nil {
		log.Error("autovacuum: vacuum failed", "table", key, "error", err)
		return
	}
	l.lastVacuum[key] = now
	executor.ResetVacuumTriggers(tbl.OID)
	// The index pass autovacuum used to skip, then VACUUM's second heap pass
	// once every index is clean (lazy_vacuum, vacuumlazy.c; M0145-0008v).
	if len(stats.DeadTIDs) > 0 && executor.VacuumRelationIndexes(l.Pool, l.TxnMgr, l.Cat, tbl, stats.DeadTIDs) {
		if _, err := vacuum.VacuumDeadItems(l.Pool, rel, stats.DeadTIDs,
			vacuum.Visibility{VM: l.VM, OldestXmin: stats.OldestXmin}); err != nil {
			log.Error("autovacuum: second heap pass failed", "table", key, "error", err)
		}
	}

	parts := []vacuum.Stats{stats}
	toast, has, err := executor.VacuumToast(l.Pool, l.TxnMgr, rel, vo)
	if has {
		parts = append(parts, toast)
	}
	if err == nil {
		err = freezing.Finish(parts...)
	}
	if err == nil {
		err = executor.UpdateDatabaseFrozenIDs(l.Pool, l.TxnMgr, l.MultiXact, l.Cat, dbOid)
	}
	if err != nil {
		log.Error("autovacuum: vacuum failed", "table", key, "error", err)
	}
	log.Info("autovacuum: vacuum done", "table", key,
		"pages", stats.Pages, "dead", stats.Dead, "live", stats.Live,
		"skipped_visible", stats.SkippedAllVisible,
		"skipped_frozen", stats.SkippedAllFrozen, "frozen", stats.Frozen)
}

// rewriteInProgress reports, once the gate of tbl's file rel is held, that a
// transaction may be giving the table a new file, or has done so.
func rewriteInProgress(cat catalog.Catalog, tbl *catalog.Table, rel storage.RelFileNode) bool {
	return cat.RelFileNode(tbl) != rel || executor.RelationLockedExclusively(rel.DBOid, tbl.OID)
}

// runAnalyze executes one autoanalyze pass using the executor-grade sampled
// analyzer so planner-grade column statistics are produced (parity bundle F5).
// The catalog sidecar TableStats is what the planner reads; pg_statistic heap
// persistence requires a session Context and waits for a manual ANALYZE
// (documented deviation).
func (l *Launcher) runAnalyze(log *slog.Logger, tbl *catalog.Table,
	key string, now time.Time) {

	if tbl.ForeignDroppedColumn {
		return // it cannot read the rows
	}
	rel := l.Cat.RelFileNode(tbl)
	release, ok := vacuum.TryLockRelationForVacuum(rel)
	if !ok {
		log.Info("autovacuum: skipping analyze, relation busy", "table", key)
		return
	}
	defer release()
	if rewriteInProgress(l.Cat, tbl, rel) {
		log.Info("autovacuum: skipping analyze, relation locked", "table", key)
		return
	}
	log.Info("autovacuum: running analyze", "table", key)
	ts, err := executor.AnalyzeRelationSampled(l.Pool, l.TxnMgr, l.Cat, tbl)
	if err != nil {
		log.Error("autovacuum: analyze failed", "table", key, "error", err)
		return
	}
	if tbl.Stats != nil {
		ts.InhColumns = tbl.Stats.InhColumns
	}
	inh, err := executor.AnalyzeTreeSampled(l.Pool, l.TxnMgr, l.Cat, tbl)
	if err != nil {
		log.Error("autovacuum: analyze of the inheritance tree failed", "table", key, "error", err)
	} else if inh != nil {
		ts.InhColumns = inh
	}
	tbl.Stats = ts
	l.lastAnalyze[key] = now
	executor.ResetAnalyzeTriggers(tbl.OID)
	log.Info("autovacuum: analyze done", "table", key,
		"rows", ts.RowCount, "pages", ts.Pages, "columns", len(ts.Columns))
}

// avParams is one tick's snapshot of the trigger/freeze parameters, from GUCs
// when l.GUCs is set, else upstream boot defaults.
type avParams struct {
	vacThresh      int64
	vacScale       float64
	anlThresh      int64
	anlScale       float64
	insThresh      int64
	insScale       float64
	maxThreshold   int64
	freeze         vacuum.FreezeAges
	failsafeAge    int64
}

func (l *Launcher) params() avParams {
	p := avParams{
		vacThresh: 50, vacScale: 0.2,
		anlThresh: 50, anlScale: 0.1,
		insThresh: 1000, insScale: 0.2,
		// autovacuum_vacuum_max_threshold: guc_tables.c boot 100000000;
		// -1 disables the cap (autovacuum.c: vac_max_thresh >= 0).
		maxThreshold: 100_000_000,
		freeze:       vacuum.DefaultFreezeAges(),
		failsafeAge:  1_600_000_000,
	}
	g := func(name string) (int64, bool) {
		if l.GUCs == nil {
			return 0, false
		}
		v, ok := l.GUCs.Get(name)
		if !ok {
			return 0, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v.Value), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	gf := func(name string) (float64, bool) {
		if l.GUCs == nil {
			return 0, false
		}
		v, ok := l.GUCs.Get(name)
		if !ok {
			return 0, false
		}
		fv, err := strconv.ParseFloat(strings.TrimSpace(v.Value), 64)
		if err != nil {
			return 0, false
		}
		return fv, true
	}
	if v, ok := g("autovacuum_vacuum_threshold"); ok {
		p.vacThresh = v
	}
	if v, ok := gf("autovacuum_vacuum_scale_factor"); ok {
		p.vacScale = v
	}
	if v, ok := g("autovacuum_analyze_threshold"); ok {
		p.anlThresh = v
	}
	if v, ok := gf("autovacuum_analyze_scale_factor"); ok {
		p.anlScale = v
	}
	if v, ok := g("autovacuum_vacuum_insert_threshold"); ok {
		p.insThresh = v
	}
	if v, ok := gf("autovacuum_vacuum_insert_scale_factor"); ok {
		p.insScale = v
	}
	if v, ok := g("autovacuum_vacuum_max_threshold"); ok && v >= -1 {
		p.maxThreshold = v
	}
	p.freeze.Read(g)
	if v, ok := g("vacuum_failsafe_age"); ok && v > 0 {
		p.failsafeAge = v
	}
	return p
}

func (l *Launcher) gucInt(name string) (int64, bool) {
	if l.GUCs == nil {
		return 0, false
	}
	v, ok := l.GUCs.Get(name)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v.Value), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// OldestXmin returns the current cluster-wide oldest xmin (nil-safe).
func (l *Launcher) OldestXmin() storage.TransactionID {
	if l.TxnMgr == nil {
		return 0
	}
	return l.TxnMgr.OldestXmin()
}

// wraparound reports whether a table's relfrozenxid or relminmxid is so old that
// it must be vacuumed (relation_needs_vacanalyze).
func (l *Launcher) wraparound(tbl *catalog.Table, p avParams) bool {
	if l.TxnMgr == nil {
		return false
	}
	maxAge, multiMaxAge := p.freeze.MaxAge, p.freeze.MultiMaxAge
	if tbl.AutovacuumFreezeMaxAgeSet {
		maxAge = min(maxAge, int64(tbl.AutovacuumFreezeMaxAge))
	}
	if tbl.AutovacuumMultixactFreezeMaxAgeSet {
		multiMaxAge = min(multiMaxAge, int64(tbl.AutovacuumMultixactFreezeMaxAge))
	}
	if tbl.RelFrozenXID >= storage.FirstNormalTransactionID && int64(int32(l.TxnMgr.NextXID()-tbl.RelFrozenXID)) > maxAge {
		return true
	}
	return l.MultiXact != nil && tbl.RelMinMXID != multixact.InvalidMultiXactId && int64(int32(l.MultiXact.Next()-tbl.RelMinMXID)) > l.MultiXact.FreezeMaxAge(multiMaxAge)
}

// loadTables returns every user table the launcher should consider for
// autovacuum/analyze. l.Cat may be a wrapper (e.g. *catalog.SearchPathCatalog,
// which scopes lookups to a connection's database) rather than the underlying
// *catalog.InMemory. A bare `l.Cat.(*catalog.InMemory)` assertion silently
// fails on such a wrapper and no-ops autovacuum entirely; instead peel the
// Unwrap() chain until the concrete InMemory catalog is reached — the same
// idiom used in internal/server/dispatch.go and internal/planner/planner.go.
func (l *Launcher) loadTables() []*catalog.Table {
	type unwrapper interface{ Unwrap() catalog.Catalog }
	base := l.Cat
	for {
		if c, ok := base.(*catalog.InMemory); ok {
			// The rows of a foreign table are elsewhere.
			return slices.DeleteFunc(c.AllTables(), func(t *catalog.Table) bool { return t.ForeignServerName != "" })
		}
		if u, ok := base.(unwrapper); ok {
			base = u.Unwrap()
		} else {
			return nil
		}
	}
}

// autovacuumFreezeMaxAge is the XID age at which autovacuum is forced for
// anti-wraparound protection. Mirrors autovacuum_freeze_max_age default.
const autovacuumFreezeMaxAge = storage.TransactionID(200_000_000)

// needsVacuum reports whether the table crossed its vacuum trigger:
// dead_tuples > threshold + scale_factor·reltuples (capped by
// autovacuum_vacuum_max_threshold) OR insert-only growth past its pair.
// Anti-wraparound forcing lives in wrap(); the autovacuum_enabled=off bypass
// is handled by the caller so this predicate stays purely numeric
// (autovacuum.c:3082–3087 handles the override ordering).
func (l *Launcher) needsVacuum(tbl *catalog.Table) bool {
	p := l.params()
	if l.wraparound(tbl, p) {
		return true
	}
	dead, ins, _ := executor.TriggerSnapshot(tbl.OID)
	reltuples := float64(0)
	if tbl.Stats != nil && tbl.Stats.RowCount > 0 {
		reltuples = float64(tbl.Stats.RowCount)
	}
	vacthresh := float64(p.vacThresh) + p.vacScale*reltuples
	if p.maxThreshold >= 0 && float64(p.maxThreshold) < vacthresh {
		vacthresh = float64(p.maxThreshold)
	}
	if float64(dead) > vacthresh {
		return true
	}
	insthresh := float64(p.insThresh) + p.insScale*reltuples
	// pcnt_unfrozen factor := 1 (goopg tracks no relallfrozen stat;
	// documented deviation in the parity bundle).
	return float64(ins) > insthresh
}

// needsAnalyze reports whether modifications since the last analyze crossed
// threshold + scale_factor·reltuples.
func (l *Launcher) needsAnalyze(tbl *catalog.Table) bool {
	p := l.params()
	_, _, mod := executor.TriggerSnapshot(tbl.OID)
	reltuples := float64(0)
	if tbl.Stats != nil && tbl.Stats.RowCount > 0 {
		reltuples = float64(tbl.Stats.RowCount)
	}
	return float64(mod) > float64(p.anlThresh)+p.anlScale*reltuples
}
