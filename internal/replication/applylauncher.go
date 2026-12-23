// ApplyLauncher periodically scans the pg_subscription catalog and
// keeps one per-subscription apply worker running for every enabled
// row. Mirrors upstream's logical-replication launcher (see
// postgres/src/backend/replication/logical/launcher.c::ApplyLauncherMain)
// well enough that `CREATE SUBSCRIPTION ... WITH (enabled = true)`
// brings up an apply worker without operator intervention.
//
// Design: docs/design/0103-0001-apply-worker-launcher.md.

package replication

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// ApplyLauncherConfig parameterises one launcher instance.
type ApplyLauncherConfig struct {
	PubSub  *catalog.PubSub
	Catalog catalog.Catalog
	Pool    *storage.Pool
	TxnMgr  *transam.Manager
	Slots   *xlog.Slots
	Logger  *slog.Logger

	// PollInterval is how often the launcher rescans the catalog when
	// no Wake arrives. Zero falls back to defaultLauncherPoll.
	PollInterval time.Duration

	// LaunchFn is invoked in a freshly-spawned goroutine for every
	// enabled subscription that doesn't currently have a worker.
	// It runs until the per-worker ctx is cancelled or the receiver
	// loop returns. Tests inject a fake; production uses
	// DefaultLaunchApplyWorker.
	LaunchFn LaunchApplyWorkerFunc

	// Setting reads a subscriber GUC (nil: defaults). M0149-0063c.
	Setting func(name string) (string, bool)
	// SettingFor reads them for the worker of a subscription, with the settings
	// of its owner and database, and comes before Setting.
	SettingFor func(sub catalog.Subscription) func(name string) (string, bool)

	// PersistSubscription writes a subscription's pg_subscription row (the
	// apply worker's UpdateTwoPhaseState). nil: registry only. M0149-0068b.
	PersistSubscription func(sub catalog.Subscription)
	// wake is the launcher's Wake, for a worker asking to be restarted
	// (set by NewApplyLauncher). M0149-0071b.
	wake func()
	// ApplyPrepared is the server's two-phase machinery for applying
	// prepared transactions. nil: prepare fails as with
	// max_prepared_transactions = 0. M0149-0068b.
	ApplyPrepared executor.ApplyPreparedHooks

	// Subscribers is the registry behind pg_stat_subscription, and NextPID
	// allocates a worker's pid from the same sequence as the backends'.
	// Workers are registered only when both are set. M0149-0081a.
	Subscribers *xlog.Subscribers
	NextPID     func() uint32
	// OpenProc gives a worker its lock identity and its pg_stat_activity row.
	// nil: it takes no relation locks (tests without a server).
	OpenProc func(sub catalog.Subscription, typ xlog.SubscriberWorkerType, pid uint32) *executor.ApplyProc

	// User overrides the role used when the launcher dials the
	// publisher. Empty falls back to "postgres" so the loopback /
	// trust auth path matches existing replication setups.
	User string
}

// LaunchApplyWorkerFunc is the per-subscription dial+run hook. The
// returned error is logged; the launcher itself does not restart the
// worker — M0103-0003's reconnect loop owns retry policy.
type LaunchApplyWorkerFunc func(ctx context.Context, cfg ApplyLauncherConfig, sub catalog.Subscription) error

const defaultLauncherPoll = 10 * time.Second

// ApplyLauncher is one process-global background worker that tracks
// enabled subscriptions and spawns apply workers on demand. Construct
// with NewApplyLauncher and drive with Run. Close cancels every
// in-flight worker and waits for them to exit.
type ApplyLauncher struct {
	cfg ApplyLauncherConfig

	mu      sync.Mutex
	workers map[uint32]*launchedWorker // keyed by Subscription.OID
	held    map[uint32]int             // HoldWorker calls not yet released, same key

	wake chan struct{}
}

type launchedWorker struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// sub is the subscription as the worker was started with; a change to
	// a parameter in remoteParamsChanged restarts it.
	sub catalog.Subscription
}

// remoteParamsChanged is maybe_reread_subscription's check (worker.c): a
// change to any parameter that affects the publisher connection restarts
// the apply worker. M0149-0080d, M0149-0080e (name), M0149-0116
// (password_required).
func remoteParamsChanged(a, b *catalog.Subscription) bool {
	return a.Conninfo != b.Conninfo ||
		a.Name != b.Name ||
		a.SlotName != b.SlotName ||
		a.Binary != b.Binary ||
		a.Streaming != b.Streaming ||
		a.Origin != b.Origin ||
		a.Owner != b.Owner ||
		a.PasswordNotRequired != b.PasswordNotRequired ||
		!slices.Equal(a.Publications, b.Publications)
}

// NewApplyLauncher wires the launcher to the runtime's catalog +
// storage handles. PubSub must be non-nil — without it the launcher
// has no subscriptions to scan.
func NewApplyLauncher(cfg ApplyLauncherConfig) *ApplyLauncher {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultLauncherPoll
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.LaunchFn == nil {
		cfg.LaunchFn = DefaultLaunchApplyWorker
	}
	if cfg.User == "" {
		cfg.User = "postgres"
	}
	l := &ApplyLauncher{
		cfg:     cfg,
		workers: map[uint32]*launchedWorker{},
		wake:    make(chan struct{}, 1),
	}
	l.cfg.wake = l.Wake
	return l
}

// Wake nudges the launcher to rescan immediately. Safe to call from
// any goroutine; coalesces multiple wakeups into a single rescan.
// Called from execCreateSubscription / execDropSubscription so DDL
// becomes observable in pg_stat_subscription within ≤PollInterval ms
// instead of waiting for the periodic tick.
// CreatePublisherSlot creates slotName on the publisher a subscription's
// conninfo names (CREATE SUBSCRIPTION with connect and create_slot). The
// connection is made the way the apply worker makes it: the conninfo's host,
// port and application_name, and this server's own user.
func (l *ApplyLauncher) CreatePublisherSlot(conninfo, slotName string, failover bool) error {
	return CreateRemoteLogicalSlot(context.Background(), l.publisherConfig(conninfo, slotName), failover)
}

// AlterPublisherSlot changes slotName's two_phase / failover on the
// subscription's publisher (ALTER SUBSCRIPTION SET). M0149-0068b.
func (l *ApplyLauncher) AlterPublisherSlot(conninfo, slotName string, twoPhase, failover *bool) error {
	return AlterRemoteSlot(context.Background(), l.publisherConfig(conninfo, slotName), twoPhase, failover)
}

// DropPublisherSlot drops slotName on the subscription's publisher (DROP
// SUBSCRIPTION).
func (l *ApplyLauncher) DropPublisherSlot(conninfo, slotName string) error {
	return DropRemoteSlot(context.Background(), l.publisherConfig(conninfo, slotName))
}

// CheckPublications dials conninfo as a subscription connection and reports
// which of pubs the publisher lacks (check_publications,
// subscriptioncmds.c:443). pubs empty = connect-only dial
// (AlterSubscription_refresh always connects; DROP PUBLICATION validates no
// names).
func (l *ApplyLauncher) CheckPublications(conninfo string, pubs []string) ([]string, error) {
	return CheckRemotePublications(context.Background(), l.publisherConfig(conninfo, ""), pubs)
}

// FetchPublicationTables returns the tables published by pubs on the
// subscription's publisher — AlterSubscription_refresh's fetch_table_list
// (subscriptioncmds.c:2103-2160).
func (l *ApplyLauncher) FetchPublicationTables(conninfo string, pubs []string) ([]PubTable, error) {
	return FetchPublicationTables(context.Background(), l.publisherConfig(conninfo, ""), pubs)
}

// CheckPublicationsOrigin is CheckPublicationsOrigin against the
// subscription's publisher. M0149-0062a.
func (l *ApplyLauncher) CheckPublicationsOrigin(conninfo string, pubs []string, exclude [][2]string) ([]string, error) {
	return CheckPublicationsOrigin(context.Background(), l.publisherConfig(conninfo, ""), pubs, exclude)
}

// OpenPublisherConn dials one authenticated publisher connection for a
// tablesync COPY (RunTableSyncManager's OpenConn target). appName is the
// application_name unless the conninfo sets one: the table sync worker's is
// its slot name, which tells it from the apply worker.
func (l *ApplyLauncher) OpenPublisherConn(conninfo, appName string) (*PublisherConn, error) {
	cfg := l.publisherConfig(conninfo, "")
	if cfg.ApplicationName == "" {
		cfg.ApplicationName = appName
	}
	return OpenPublisherConn(context.Background(), cfg)
}

// DropPublisherSyncSlots drops the table sync slots a subscription may have
// left on its publisher and returns the names of those that existed. A slot
// that does not exist is no error (DropSubscription, AlterSubscription_refresh).
func (l *ApplyLauncher) DropPublisherSyncSlots(conninfo string, slots []string) ([]string, error) {
	conn, err := l.OpenPublisherConn(conninfo, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	var dropped []string
	for _, slot := range slots {
		ok, err := dropSlotAtPubNode(conn.Reader, conn.Writer, slot, true)
		if err != nil {
			return dropped, err
		}
		if ok {
			dropped = append(dropped, slot)
		}
	}
	return dropped, nil
}

// StopWorker stops the apply worker of the subscription with that OID, if one runs, and
// waits for it to exit (logicalrep_worker_stop). DROP SUBSCRIPTION calls it
// after removing the subscription, so the next reconcile does not restart
// the worker, and before dropping the publisher's slot, which the worker
// would otherwise keep active.
func (l *ApplyLauncher) StopWorker(subOID uint32) {
	l.mu.Lock()
	w := l.workers[subOID]
	delete(l.workers, subOID)
	l.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
	}
}

// HoldWorker stops the subscription's apply worker and keeps the launcher
// from starting one until release is called; the next reconcile after that
// starts it again. A table sync runs under it: the
// apply worker skips the changes of a table that is being copied, and once it
// has confirmed past the copy's sync LSN the publisher does not send them
// again. PG lets the worker run and has the table sync worker stream the
// changes in between from its own slot (SUBREL_STATE_CATCHUP). M0149-0069a2.
func (l *ApplyLauncher) HoldWorker(subOID uint32) (release func()) {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	if l.held == nil {
		l.held = map[uint32]int{}
	}
	l.held[subOID]++
	l.mu.Unlock()
	l.StopWorker(subOID)
	return sync.OnceFunc(func() {
		l.mu.Lock()
		if l.held[subOID]--; l.held[subOID] == 0 {
			delete(l.held, subOID)
		}
		l.mu.Unlock()
	})
}

func (l *ApplyLauncher) publisherConfig(conninfo, slotName string) LogicalReceiverConfig {
	addr, appName := parseSubscriptionConninfo(conninfo)
	return LogicalReceiverConfig{PrimaryAddr: addr, User: l.cfg.User, ApplicationName: appName, SlotName: slotName, Database: subscriptionConninfoDBName(conninfo), Options: subscriptionConninfoOptions(conninfo)}
}

func (l *ApplyLauncher) Wake() {
	if l == nil {
		return
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Run drives the reconcile loop until ctx is cancelled. On exit it
// cancels every per-worker context and waits for each worker
// goroutine to return.
func (l *ApplyLauncher) Run(ctx context.Context) {
	if l == nil || l.cfg.PubSub == nil {
		return
	}
	defer l.stopAll()

	t := time.NewTimer(l.cfg.PollInterval)
	defer t.Stop()

	l.reconcile(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			l.reconcile(ctx)
			t.Reset(l.cfg.PollInterval)
		case <-t.C:
			l.reconcile(ctx)
			t.Reset(l.cfg.PollInterval)
		}
	}
}

// reconcile compares the catalog's enabled-subscription set against
// the running-worker set and launches / stops workers to match.
// Holds the launcher mutex for the duration of the scan; the actual
// per-worker goroutine spawn is deferred until after the lock is
// released so a slow dial cannot stall a CREATE/DROP DDL caller.
func (l *ApplyLauncher) reconcile(ctx context.Context) {
	subs := l.cfg.PubSub.Subscriptions()

	enabled := make(map[uint32]catalog.Subscription, len(subs))
	for _, s := range subs {
		if s == nil || !s.Enabled {
			continue
		}
		enabled[s.OID] = *s
	}

	var toStop []*launchedWorker
	var toStart []*launchedWorker

	l.mu.Lock()
	for oid, w := range l.workers {
		// A worker started while two_phase was pending restarts once every
		// table is ready, so the next start enables two_phase
		// (process_syncing_tables_for_apply: "will restart so that
		// two_phase can be enabled"). M0149-0068b.
		restartForTwoPhase := false
		if sub, ok := enabled[oid]; ok && sub.TwoPhase() == "p" && allTablesyncsReady(l.cfg.PubSub, oid) {
			restartForTwoPhase = true
			l.cfg.Logger.Info(fmt.Sprintf("logical replication apply worker for subscription \"%s\" will restart so that two_phase can be enabled", w.sub.Name))
		}
		sub, ok := enabled[oid]
		changed := ok && remoteParamsChanged(&w.sub, &sub)
		if changed {
			l.cfg.Logger.Info(fmt.Sprintf("logical replication worker for subscription \"%s\" will restart because of a parameter change", w.sub.Name))
		}
		if !ok || restartForTwoPhase || changed {
			toStop = append(toStop, w)
			delete(l.workers, oid)
		}
	}
	for oid, sub := range enabled {
		if _, ok := l.workers[oid]; ok || l.held[oid] > 0 {
			continue
		}
		workerCtx, cancel := context.WithCancel(ctx)
		lw := &launchedWorker{ctx: workerCtx, cancel: cancel, done: make(chan struct{}), sub: sub}
		l.workers[oid] = lw
		toStart = append(toStart, lw)
	}
	l.mu.Unlock()

	for _, w := range toStop {
		w.cancel()
		<-w.done
	}

	// A worker that StopWorker removed meanwhile is started too: StopWorker
	// waits for its done channel, which only runWorker closes.
	for _, lw := range toStart {
		go l.runWorker(lw)
	}
}

func (l *ApplyLauncher) runWorker(lw *launchedWorker) {
	defer close(lw.done)
	sub := lw.sub
	if lw.ctx.Err() != nil {
		return // stopped before it started
	}
	err := l.cfg.LaunchFn(lw.ctx, l.cfg, sub)
	if err != nil && !errors.Is(err, context.Canceled) {
		l.cfg.Logger.Warn("apply worker exited", "subscription", sub.Name, "err", err)
		// start_apply's PG_CATCH: with disable_on_error the worker
		// disables the subscription instead of being relaunched.
		l.DisableOnError(sub.OID)
	}
	// Clear self from the workers map so the next reconcile cycle
	// can re-launch us if the subscription is still enabled. Guard
	// the deletion behind an identity check because a concurrent
	// stop path may have already replaced our entry or unlinked it.
	l.mu.Lock()
	if cur, ok := l.workers[sub.OID]; ok && cur == lw {
		delete(l.workers, sub.OID)
	}
	l.mu.Unlock()
}

// DisableOnError is DisableSubscriptionAndExit (worker.c): when the
// subscription has disable_on_error, a failed apply or table sync worker
// sets subenabled = false, writes the pg_subscription row, and logs
// "subscription ... has been disabled because of an error"; the launcher
// then leaves it alone until ALTER SUBSCRIPTION ... ENABLE. The worker's
// own error has already been logged. It reports whether the subscription
// was disabled. M0149-0071a.
func (l *ApplyLauncher) DisableOnError(subOID uint32) bool {
	ps := l.cfg.PubSub
	if ps == nil {
		return false
	}
	cur, ok := ps.LookupSubscriptionByOID(subOID)
	if !ok || !cur.DisableOnErr || !cur.Enabled {
		return false
	}
	name := cur.Name
	if err := ps.SetSubscriptionEnabled(name, false, cur.DBOid); err != nil {
		return false
	}
	if cur, ok := ps.LookupSubscriptionByOID(subOID); ok && l.cfg.PersistSubscription != nil {
		l.cfg.PersistSubscription(*cur)
	}
	l.cfg.Logger.Info(fmt.Sprintf("subscription \"%s\" has been disabled because of an error", name))
	return true
}

// stopAll cancels every running worker and waits for them to exit.
// Called from Run's defer on ctx cancellation.
func (l *ApplyLauncher) stopAll() {
	l.mu.Lock()
	workers := l.workers
	l.workers = map[uint32]*launchedWorker{}
	l.mu.Unlock()
	for _, w := range workers {
		w.cancel()
	}
	for _, w := range workers {
		<-w.done
	}
}

// ActiveSubscriptions returns the names of subscriptions with a live
// worker. Test-only observability hook; the public pg_stat_subscription
// view reads the same set through PubSub.
func (l *ApplyLauncher) ActiveSubscriptions() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.workers))
	for _, w := range l.workers {
		out = append(out, w.sub.Name)
	}
	return out
}

// DefaultLaunchApplyWorker is the production hook: it parses the
// subscription's conninfo, opens a logical-replication receiver
// against the publisher, and runs the apply loop until ctx is
// cancelled or the link breaks. Per-error retry is M0103-0003's
// concern; this loop's caller (the launcher) will respawn us on the
// next reconcile cycle if the worker exits while the subscription is
// still enabled.
func DefaultLaunchApplyWorker(ctx context.Context, cfg ApplyLauncherConfig, sub catalog.Subscription) error {
	addr, appName := parseSubscriptionConninfo(sub.Conninfo)
	if addr == "" {
		return fmt.Errorf("apply worker %q: conninfo has no host:port", sub.Name)
	}
	appName = resolveApplyWorkerApplicationName(appName, sub.Name)

	apply := executor.NewApplyWorker(applyWorkerCatalog(cfg.Catalog, sub.DBOid), cfg.Pool, cfg.TxnMgr)
	apply.SetSubscriptionContext(cfg.PubSub, sub.OID)
	apply.SetLogger(cfg.Logger)
	apply.SetupReplOrigin()
	// streaming = parallel: parallel apply workers, sized by the
	// subscriber's GUCs. M0149-0063c.
	apply.SetStreamingParallel(sub.StreamingMode() == "parallel")
	setting := cfg.Setting
	if cfg.SettingFor != nil {
		setting = cfg.SettingFor(sub)
	}
	apply.SetSettingFunc(setting)
	apply.SetFlushTracking(true)
	apply.SetContext(ctx)

	slotName := sub.SlotName
	if slotName == "" {
		slotName = sub.Name
	}
	// run_apply_worker: origin_startpos = replorigin_session_get_progress —
	// streaming starts after the last remote transaction this subscriber
	// applied, so a restarted worker (after an apply error or a crash) does
	// not apply it again. An origin with no progress yet falls back to a
	// slot of the same name on this node (a subscription to itself).
	// M0149-0056d.
	var startLSN uint64
	if cfg.TxnMgr != nil {
		if remote, ok := cfg.TxnMgr.ReplOriginProgress(executor.ReplOriginID(sub.OID)); ok {
			startLSN = remote
		}
	}
	if startLSN == 0 && cfg.Slots != nil {
		if slot, err := cfg.Slots.Get(slotName); err == nil {
			startLSN = slot.ConfirmedFlushLSN
		}
	}

	// Use NewLogicalReceiver (not DialLogicalReceiver): the
	// receiver's Run loop owns the entire connect / reconnect
	// lifecycle so a publisher restart or transient network blip
	// no longer terminates the apply worker (M0103-0003).
	// two_phase pending and every table synced: start with two_phase and
	// mark the subscription enabled for it (run_apply_worker →
	// UpdateTwoPhaseState(ENABLED)). Later starts rely on the slot.
	// M0149-0068b.
	twoPhaseStart := false
	if sub.TwoPhase() == "p" {
		apply.PromoteSyncedRels(startLSN)
	}
	if sub.TwoPhase() == "p" && allTablesyncsReady(cfg.PubSub, sub.OID) {
		twoPhaseStart = true
		if cfg.PubSub != nil {
			_ = cfg.PubSub.SetSubscriptionTwoPhaseState(sub.Name, "e", sub.DBOid)
			if cur, ok := cfg.PubSub.LookupSubscription(sub.Name, sub.DBOid); ok && cfg.PersistSubscription != nil {
				cfg.PersistSubscription(*cur)
			}
		}
	}
	apply.SetTwoPhase(twoPhaseStart || sub.TwoPhase() == "e")
	if cfg.ApplyPrepared != nil {
		apply.SetPreparedHooks(cfg.ApplyPrepared)
	}
	// clear_subscription_skip_lsn writes the row. M0149-0071b.
	apply.SetPersistSubscription(cfg.PersistSubscription)
	apply.SetSyncReadyHook(cfg.wake)

	// Each connection is one apply worker, with its own pid. Parallel apply
	// workers start on the receive loop's goroutine, which also runs
	// openStat, so leaderPID needs no lock.
	var leaderPID uint32
	var openStat func() (*xlog.Subscriber, func())
	if cfg.Subscribers != nil && cfg.NextPID != nil {
		openStat = func() (*xlog.Subscriber, func()) {
			h, done := cfg.OpenWorkerStat(sub.OID, xlog.SubscriberWorkerApply, 0, 0)
			leaderPID = h.PID()
			proc, closeProc := cfg.openProc(sub, xlog.SubscriberWorkerApply, h)
			apply.SetProc(proc)
			detach := proc.Attach()
			return h, func() {
				detach()
				apply.SetProc(nil)
				closeProc()
				done()
			}
		}
		apply.SetParallelWorkerHook(func() (*executor.ApplyProc, func()) {
			h, done := cfg.OpenWorkerStat(sub.OID, xlog.SubscriberWorkerParallelApply, 0, leaderPID)
			proc, closeProc := cfg.openProc(sub, xlog.SubscriberWorkerParallelApply, h)
			return proc, func() { closeProc(); done() }
		})
	}

	rec := NewLogicalReceiver(LogicalReceiverConfig{
		OpenStat:        openStat,
		OnApplyError:    func() { executor.ReportSubscriptionError(cfg.PubSub, sub.OID, true) },
		PrimaryAddr:     addr,
		Database:        subscriptionConninfoDBName(sub.Conninfo),
		Options:         subscriptionConninfoOptions(sub.Conninfo),
		User:            cfg.User,
		ApplicationName: appName,
		SlotName:        slotName,
		Publications:    sub.Publications,
		Binary:          sub.Binary,
		Origin:          sub.Origin,
		Streaming:       sub.StreamingMode(),
		TwoPhase:        twoPhaseStart,
		StartLSN:        startLSN,
		Apply:           apply,

		StatusIntervalFunc: statusIntervalOf(setting),
		FlushPollFunc:      walWriterDelayOf(setting),
	})
	defer apply.SafeRollback()
	return rec.Run(ctx)
}

// OpenWorkerStat registers a logical replication worker with a new pid in
// pg_stat_subscription. It returns the worker's handle and the function that
// removes it; the handle is nil without a registry. M0149-0081a.
func (cfg *ApplyLauncherConfig) OpenWorkerStat(subOID uint32, typ xlog.SubscriberWorkerType, relOID, leaderPID uint32) (*xlog.Subscriber, func()) {
	if cfg.Subscribers == nil || cfg.NextPID == nil {
		return nil, func() {}
	}
	h := cfg.Subscribers.Register(xlog.SubscriberState{
		SubID:      subOID,
		WorkerType: typ,
		PID:        cfg.NextPID(),
		LeaderPID:  leaderPID,
		RelOID:     relOID,
	})
	return h, func() { cfg.Subscribers.Unregister(h) }
}

// openProc opens the proc of the worker registered as h, and returns the
// function that closes it.
func (cfg *ApplyLauncherConfig) openProc(sub catalog.Subscription, typ xlog.SubscriberWorkerType, h *xlog.Subscriber) (*executor.ApplyProc, func()) {
	if cfg.OpenProc == nil || h == nil {
		return nil, func() {}
	}
	p := cfg.OpenProc(sub, typ, h.PID())
	p.Open()
	return p, p.Close
}

// OpenTableSyncStat registers a table sync worker of the subscription. As in
// PG, it has no leader_pid, and the copy records no message statistics.
// M0149-0081a. The proc, which the pair closes, can be nil.
func (l *ApplyLauncher) OpenTableSyncStat(sub catalog.Subscription, relOID uint32) (*executor.ApplyProc, *StatPair) {
	h, done := l.cfg.OpenWorkerStat(sub.OID, xlog.SubscriberWorkerTablesync, relOID, 0)
	proc, closeProc := l.cfg.openProc(sub, xlog.SubscriberWorkerTablesync, h)
	detach := proc.Attach()
	return proc, &StatPair{Close: func() error { detach(); closeProc(); done(); return nil }}
}

// applyWorkerCatalog seeds a catalog.SearchPathCatalog bound to subDBOid
// (a subscription's Subscription.DBOid) so an ApplyWorker's un-dbOid-
// threaded LookupTable/LookupIndex/IndexesOnTable calls
// (internal/executor/applyworker.go) resolve the subscribing database's
// own tables instead of always DefaultDBOid's — mirrors
// server.sessionPlanCatalog's real-connection wiring. Safe to wrap
// unconditionally: SearchPathCatalog.effectiveDBOid translates a zero
// DBOid (pre-item-1 subscriptions, or any subscription created before
// M0122-0007 4d-ii-part-2b item 1 shipped) through catalog.NamespaceDBOid
// to DefaultDBOid, identical to the unwrapped catalog's own zero-dbOid
// default — so a legacy single-database subscription's behavior is
// unchanged. M0122-0007 4d-ii-part-2b item 1's applyworker.go corner.
func applyWorkerCatalog(cat catalog.Catalog, subDBOid uint32) catalog.Catalog {
	return &catalog.SearchPathCatalog{Catalog: cat, DBOid: subDBOid}
}

// resolveApplyWorkerApplicationName picks the application_name the
// apply worker should advertise in its libpq startup packet. The
// conninfo's explicit `application_name=...` wins; otherwise we fall
// back to the subscription name itself. Empty subscription names yield
// an empty string — callers may treat that as "no application_name
// parameter sent". Mirrors upstream libpqrcv's
// `walrcv_application_name` semantics so PG's `pg_stat_replication`
// keys on a stable, predictable identifier and any
// `synchronous_standby_names = '<sub>'` rule matches by default.
func resolveApplyWorkerApplicationName(parsedAppName, subName string) string {
	if parsedAppName != "" {
		return parsedAppName
	}
	return subName
}

// subscriptionConninfoDBName is the conninfo's dbname (libpq's dbname
// keyword, sent as the startup packet's database parameter): every
// connection a subscription makes to its publisher — the apply worker's
// replication connection, the table sync's, CREATE SUBSCRIPTION's
// fetch_table_list and publication check — goes to that database. It was
// never read, so a publisher in another database of the same node
// (100_bugs.pl bug #16643) was looked up in the user-name database.
// M0149-0073b.
func subscriptionConninfoDBName(conninfo string) string {
	opts, _ := executor.ParseConninfo(conninfo)
	return opts["dbname"]
}

// subscriptionConninfoOptions is the conninfo's options keyword: the
// command-line options for the publisher's walsender. M0149-0080d.
func subscriptionConninfoOptions(conninfo string) string {
	opts, _ := executor.ParseConninfo(conninfo)
	return opts["options"]
}

// parseSubscriptionConninfo extracts host:port and the application_name
// from a libpq keyword=value conninfo. A string libpq would reject yields
// no address, so the worker reports it instead of dialing a guess.
func parseSubscriptionConninfo(conninfo string) (addr, appName string) {
	opts, _ := executor.ParseConninfo(conninfo)
	appName = opts["application_name"]
	if opts["host"] == "" {
		return "", appName
	}
	port := opts["port"]
	if port == "" {
		port = "5432"
	}
	return opts["host"] + ":" + port, appName
}

// allTablesyncsReady is AllTablesyncsReady: every pg_subscription_rel row of
// the subscription is in state r. M0149-0068b.
func allTablesyncsReady(ps *catalog.PubSub, subOID uint32) bool {
	if ps == nil {
		return true
	}
	for _, sr := range ps.SubscriptionRels(subOID) {
		if sr.State != "r" {
			return false
		}
	}
	return true
}
