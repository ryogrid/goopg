// Package autovacuum is the launcher of autovacuum.c: it gives each database a
// worker once in autovacuum_naptime. What a worker does is in package executor.
package autovacuum

import (
	"cmp"
	"context"
	"log/slog"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

const (
	minSleep = 100 * time.Millisecond // MIN_AUTOVAC_SLEEPTIME
	maxSleep = 300 * time.Second      // MAX_AUTOVAC_SLEEPTIME
	// rereadInterval is how soon a reload is seen.
	rereadInterval = time.Second
)

// Launcher starts autovacuum workers.
type Launcher struct {
	Pool      *storage.Pool
	TxnMgr    *transam.Manager
	Cat       catalog.Catalog
	FSM       *storage.FSM
	VM        *storage.VisibilityMap
	MultiXact *multixact.Store
	// GUCs has the settings; nil stands for the boot values.
	GUCs *misc.Registry
	// NewContext gives a statement context, or nil for a plain one.
	NewContext func() *executor.Context
	// OnRunStart and OnRunEnd surround Run. OnWorkerStart gives a worker of the
	// database its entry in pg_stat_activity.
	OnRunStart, OnRunEnd func()
	OnWorkerStart        func(dbName string) WorkerEntry

	logger *slog.Logger

	// Those that have a worker soon, the next one last (DatabaseList).
	list []dbTurn

	mu          sync.Mutex
	workers     map[*worker]bool
	lastAutovac map[uint32]time.Time
	done        chan struct{}
	wg          sync.WaitGroup
}

// WorkerEntry is a worker in pg_stat_activity.
type WorkerEntry struct {
	// Wire makes a context that of the worker.
	Wire     func(*executor.Context)
	Activity func(query string)
	End      func()
}

type dbTurn struct {
	oid  uint32
	next time.Time
}

type database struct {
	oid      uint32
	name     string
	template bool // or without connections
}

// worker is WorkerInfoData.
type worker struct {
	db      uint32
	table   uint32
	shared  bool
	balance bool
}

// NewLauncher creates a Launcher with the given dependencies.
func NewLauncher(pool *storage.Pool, txnMgr *transam.Manager, cat catalog.Catalog) *Launcher {
	return &Launcher{Pool: pool, TxnMgr: txnMgr, Cat: cat, workers: map[*worker]bool{},
		lastAutovac: map[uint32]time.Time{}, done: make(chan struct{}, 1)}
}

// SetLogger attaches a structured logger.
func (l *Launcher) SetLogger(logger *slog.Logger) { l.logger = logger }

func (l *Launcher) log() *slog.Logger {
	if l.logger == nil {
		return slog.Default()
	}
	return l.logger
}

// Run is AutoVacLauncherMain. It returns when ctx ends and the workers with it.
// While autovacuum is off, it only looks for databases that must be vacuumed to
// prevent wraparound, which in PostgreSQL the postmaster starts a launcher for.
func (l *Launcher) Run(ctx context.Context) error {
	if l.OnRunEnd != nil {
		defer l.OnRunEnd()
	}
	defer l.wg.Wait()
	if l.OnRunStart != nil {
		l.OnRunStart()
	}
	log := l.log()
	log.Info("autovacuum launcher started")
	defer log.Info("autovacuum launcher shutting down")

	l.rebuild(0)
	nap := l.napTime()
	reread := time.NewTicker(rereadInterval)
	defer reread.Stop()
	timer := time.NewTimer(l.sleepTime())
	defer timer.Stop()
	for {
		wake := false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-reread.C:
			if now := l.napTime(); now != nap {
				nap = now
				l.rebuild(0)
				wake = true
			}
		case <-l.done:
			wake = true
		case <-timer.C:
			l.tick(ctx)
			wake = true
		}
		if wake {
			timer.Reset(l.sleepTime())
		}
	}
}

// napTime is autovacuum_naptime.
func (l *Launcher) napTime() time.Duration {
	n, err := strconv.Atoi(l.setting("autovacuum_naptime"))
	if err != nil || n <= 0 {
		n = 60
	}
	return time.Duration(n) * time.Second
}

func (l *Launcher) maxWorkers() int {
	n, err := strconv.Atoi(l.setting("autovacuum_max_workers"))
	if err != nil {
		n = 3
	}
	if slots, err := strconv.Atoi(l.setting("autovacuum_worker_slots")); err == nil {
		n = min(n, slots)
	}
	return max(n, 1)
}

func (l *Launcher) setting(name string) string {
	if l.GUCs != nil {
		if v, ok := l.GUCs.Get(name); ok {
			return strings.TrimSpace(v.Value)
		}
	}
	return ""
}

func (l *Launcher) workerAvailable() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.workers) < l.maxWorkers()
}

// sleepTime is launcher_determine_sleep.
func (l *Launcher) sleepTime() time.Duration {
	nap := l.napTime()
	if l.workerAvailable() && len(l.list) > 0 {
		if nap = time.Until(l.list[len(l.list)-1].next); nap <= 0 {
			l.rebuild(0)
			nap = l.napTime()
			if len(l.list) > 0 {
				nap = time.Until(l.list[len(l.list)-1].next)
			}
		}
	}
	return min(max(nap, minSleep), maxSleep)
}

// tick is the part of the launcher's loop after its sleep.
func (l *Launcher) tick(ctx context.Context) {
	l.log().Debug("autovacuum launcher tick")
	now := time.Now()
	if !l.workerAvailable() {
		return
	}
	if len(l.list) > 0 && l.list[len(l.list)-1].next.After(now) {
		return
	}
	db, ok := l.choose(now)
	if !ok {
		return
	}
	l.start(ctx, db)
	i := slices.IndexFunc(l.list, func(t dbTurn) bool { return t.oid == db.oid })
	if i < 0 {
		l.rebuild(db.oid)
		return
	}
	l.list = slices.Insert(slices.Delete(l.list, i, i+1), 0, dbTurn{db.oid, now.Add(l.napTime())})
}

// rebuild is rebuild_database_list: the databases that somebody has used share
// autovacuum_naptime evenly, newDB as the first of them.
func (l *Launcher) rebuild(newDB uint32) {
	var order []uint32
	add := func(oid uint32) {
		if oid != 0 && executor.DatabaseHasStats(oid) && !slices.Contains(order, oid) {
			order = append(order, oid)
		}
	}
	dbs := l.databases()
	exists := func(oid uint32) bool {
		return slices.ContainsFunc(dbs, func(d database) bool { return d.oid == oid })
	}
	add(newDB)
	for _, t := range l.list {
		if exists(t.oid) {
			add(t.oid)
		}
	}
	for _, d := range dbs {
		add(d.oid)
	}
	l.list = l.list[:0]
	if len(order) == 0 {
		return
	}
	step := l.napTime() / time.Duration(len(order))
	if step <= minSleep {
		step = minSleep * 11 / 10
	}
	next := time.Now()
	for _, oid := range order {
		next = next.Add(step)
		l.list = slices.Insert(l.list, 0, dbTurn{oid, next})
	}
}

// databases is get_database_list.
func (l *Launcher) databases() (out []database) {
	im := l.catalog()
	if im == nil {
		return nil
	}
	for _, name := range im.ListDatabases() {
		if oid, ok := im.DatabaseDisplayOIDByName(name); ok {
			template := strings.EqualFold(name, "template0") || strings.EqualFold(name, "template1")
			out = append(out, database{oid: oid, name: name, template: template || !im.DatabaseAllowsConnections(name)})
		}
	}
	slices.SortFunc(out, func(a, b database) int { return cmp.Compare(a.oid, b.oid) })
	return out
}

// catalog finds the catalog under wrappers, such as one with a search_path.
func (l *Launcher) catalog() *catalog.InMemory {
	base := l.Cat
	for {
		if c, ok := base.(*catalog.InMemory); ok {
			return c
		}
		u, ok := base.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return nil
		}
		base = u.Unwrap()
	}
}

// choose is the part of do_start_worker that picks the database: one that is at
// risk of wraparound, or the one that autovacuum has not seen for longest.
func (l *Launcher) choose(now time.Time) (best database, ok bool) {
	dbs := l.databases()
	if oid, risk := l.atRisk(); risk {
		for _, d := range dbs {
			// One worker is enough for each database at risk.
			if d.oid == oid && !l.working(oid) {
				return d, true
			}
		}
	}
	if !executor.AutovacuumActive(l.newContext()) {
		return best, false
	}
	skipped := false
	var oldest time.Time
	for _, d := range dbs {
		if !executor.DatabaseHasStats(d.oid) {
			continue
		}
		i := slices.IndexFunc(l.list, func(t dbTurn) bool { return t.oid == d.oid })
		if skipped = i >= 0 && l.list[i].next.After(now) && !l.list[i].next.After(now.Add(l.napTime())); skipped {
			continue
		}
		l.mu.Lock()
		last := l.lastAutovac[d.oid]
		l.mu.Unlock()
		if !ok || last.Before(oldest) {
			best, oldest, ok = d, last, true
		}
	}
	if !ok && skipped {
		l.rebuild(0)
	}
	return best, ok
}

// atRisk returns the database with the oldest datfrozenxid, or else datminmxid,
// if that is too old.
func (l *Launcher) atRisk() (db uint32, risk bool) {
	if l.TxnMgr == nil || l.Pool == nil {
		return 0, false
	}
	old, ok, err := executor.OldestFrozenIDs(l.Pool, l.TxnMgr, l.MultiXact)
	if err != nil {
		l.log().Error("autovacuum: cannot read pg_database", "error", err)
	}
	if !ok {
		return 0, false
	}
	ages := vacuum.DefaultFreezeAges()
	ages.Read(func(name string) (int64, bool) {
		v, err := strconv.ParseInt(l.setting(name), 10, 64)
		return v, err == nil
	})
	if int64(int32(l.TxnMgr.NextXID()-old.XID)) > ages.MaxAge {
		return old.XIDDatabase, true
	}
	if l.MultiXact != nil && int64(int32(l.MultiXact.Next()-old.Multi)) > l.MultiXact.FreezeMaxAge(ages.MultiMaxAge) {
		return old.MultiDatabase, true
	}
	return 0, false
}

func (l *Launcher) working(db uint32) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w := range l.workers {
		if w.db == db {
			return true
		}
	}
	return false
}

func (l *Launcher) newContext() *executor.Context {
	var ctx *executor.Context
	if l.NewContext != nil {
		ctx = l.NewContext()
	} else {
		ctx = executor.NewContext()
		ctx.Pool, ctx.TxnMgr, ctx.Catalog = l.Pool, l.TxnMgr, l.Cat
		ctx.MultiXact, ctx.FSM, ctx.VM = l.MultiXact, l.FSM, l.VM
	}
	if im := l.catalog(); im != nil {
		ctx.Catalog = im
	}
	if l.GUCs != nil {
		ctx.GetSetting = func(name string) (string, bool) {
			v, ok := l.GUCs.Get(name)
			return v.Value, ok
		}
	}
	return ctx
}

// start runs a worker for the database.
func (l *Launcher) start(ctx context.Context, db database) {
	me := &worker{db: db.oid, balance: true}
	l.mu.Lock()
	l.workers[me] = true
	l.lastAutovac[db.oid] = time.Now()
	l.mu.Unlock()
	l.wg.Go(func() {
		entry := WorkerEntry{Wire: func(*executor.Context) {}, Activity: func(string) {}, End: func() {}}
		if l.OnWorkerStart != nil {
			entry = l.OnWorkerStart(db.name)
		}
		defer func() {
			if r := recover(); r != nil {
				l.log().Error("autovacuum: panic", "database", db.name, "panic", r, "stack", string(debug.Stack()))
			}
			entry.End()
			l.mu.Lock()
			delete(l.workers, me)
			l.mu.Unlock()
			select {
			case l.done <- struct{}{}:
			default:
			}
		}()
		executor.NoteAutovacuum(db.oid)
		w := executor.AutovacuumWorker{
			NewContext: func() *executor.Context {
				c := l.newContext()
				c.CurrentDatabaseOid, c.CurrentDatabase = db.oid, db.name
				entry.Wire(c)
				return c
			},
			Database: db.oid, Name: db.name, FreezeAll: db.template,
			Log:      l.log(),
			Claim:    func(oid uint32, shared bool) (func(), bool) { return l.claim(me, oid, shared) },
			Balance:  func(on bool) { l.mu.Lock(); me.balance = on; l.mu.Unlock() },
			Sharing:  l.sharing,
			Activity: entry.Activity,
		}
		if err := w.Run(ctx); err != nil && ctx.Err() == nil {
			l.log().Error("autovacuum: "+err.Error(), "database", db.name)
		}
	})
}

// claim makes the table the one that the worker me works on.
func (l *Launcher) claim(me *worker, oid uint32, shared bool) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w := range l.workers {
		if w != me && w.table == oid && (w.shared || w.db == me.db) {
			return nil, false
		}
	}
	me.table, me.shared = oid, shared
	return func() {
		l.mu.Lock()
		me.table, me.shared = 0, false
		l.mu.Unlock()
	}, true
}

// sharing is av_nworkersForBalance.
func (l *Launcher) sharing() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w := range l.workers {
		if w.balance {
			n++
		}
	}
	return n
}
