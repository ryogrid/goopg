// Subscriber-side apply worker for the M0008 logical-decoding
// pipeline. Consumes a stream of decoded pgoutput messages
// (`*wal.DecodedMessage`) and applies each event to local
// storage. One ApplyWorker per active subscription.
//
// See docs/design/0008-0004-apply-worker-and-tablesync.md.
//
// What this file delivers:
//
//   - Per-event apply path: Begin opens a local txn; Relation
//     caches the remote relation descriptor and resolves a local
//     `*catalog.Table` once; Insert encodes the row and writes
//     it via the same storage path the executor's INSERT uses
//     (`writeHeapRow`); Delete scans the relation and stamps
//     xmax on the matching row (M0094-0002); Update finds the
//     old row and replaces with the new (M0094-0002); Commit
//     closes the txn and returns the remote commit LSN.
//
// What's deferred:
//
//   - TCP transport that produces the message stream — tests
//     drive `ApplyMessage` directly today; the next M0008 loop
//     wires this through libpq START_REPLICATION.
//   - Tablesync (`pg_subscription_rel.srsubstate`).

package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// ApplyWorker drives one subscription's apply loop. Construct
// per active subscription; not goroutine-safe. The streaming
// driver feeds it `*wal.DecodedMessage` events one at a time.
type ApplyWorker struct {
	// Streamed transactions (applyworker_stream.go, M0149-0063b): inside a
	// stream segment changes are spooled under streamXid until the stream
	// commits.
	inStream  bool
	streamXid storage.TransactionID
	streams   map[storage.TransactionID][]spooledChange
	// Parallel apply (applyworker_parallel.go, M0149-0063c): streaming =
	// onParallelStart is SetParallelWorkerHook's function.
	onParallelStart func() (*ApplyProc, func())
	// The worker's locks and waits (applyworker_locks.go). heldRels are the
	// relations that the open transaction has locked, by OID.
	proc     *ApplyProc
	// tracksFlush: see SetFlushTracking.
	tracksFlush bool
	ctx      context.Context
	heldRels map[uint32]lmgr.Mode
	// parallel hands streamed transactions to paWorkers.
	parallel  bool
	setting   func(name string) (string, bool)
	paWorkers map[storage.TransactionID]*paWorker
	// leaderHandle (the open transaction's handle) and finishing (the
	// parallel worker being waited for) let wfgNode, this worker's pseudo
	// node in the wait-for graph, name what the worker is waiting on.
	leaderHandle atomic.Uint64
	// Two-phase apply (applyworker_twophase.go, M0149-0068b).
	twoPhase  bool
	prepared  ApplyPreparedHooks
	finishing atomic.Pointer[paWorker]
	wfgNode   storage.TransactionID

	cat    catalog.Catalog
	pool   *storage.Pool
	txnMgr *transam.Manager

	// relations caches `R` messages keyed by remote rel OID,
	// resolved to the local catalog.Table once on first
	// reference. UPDATE / DELETE find their target table here.
	relations map[uint32]*applyRel

	// remoteFinalLSN is the open transaction's final LSN (the Begin
	// message's final_lsn, worker.c remote_final_lsn).
	remoteFinalLSN uint64
	// remoteXID is the open remote transaction's xid (the apply error
	// CONTEXT's "in transaction %u"). M0149-0071b.
	remoteXID uint32
	// skipFinishLSN is skip_xact_finish_lsn: non-zero while the changes of
	// the transaction subskiplsn names are skipped (applyworker_skip.go).
	skipFinishLSN uint64
	// persistSub writes the subscription's pg_subscription row (the
	// subskiplsn clear). paChild marks a parallel apply worker, which
	// neither starts nor clears a skip. M0149-0071b.
	persistSub func(catalog.Subscription)
	paChild    bool
	// onSyncReady asks the launcher to restart the worker (two_phase
	// pending, every table now READY). M0149-0071b.
	onSyncReady func()

	// currentTx is the in-progress local transaction opened on
	// `B` and closed on `C` / abort. Apply work happens inside
	// it. When inXact is false, change events outside an open
	// xact are an apply error.
	currentTx transam.Transaction
	commands  CommandCounter // of currentTx, as comboCIDs
	comboCIDs transam.ComboCIDStore
	inXact    bool

	// Tablesync gating. When pubsub and subName are both set,
	// applyInsert skips changes for relations that aren't at
	// state 'r' yet (tablesync still in progress), and
	// applyCommit promotes 's' → 'r' for relations whose
	// recorded sync-end LSN has been crossed by this commit.
	// Mirrors upstream worker.c's process_syncing_tables_for_apply.
	// Both nil/empty preserves the legacy "apply everything"
	// path that existing tests depend on.
	pubsub  *catalog.PubSub
	// subOID identifies the subscription (MyLogicalRepWorker->subid); a
	// rename does not change it. subName is its name when the worker
	// started, for log messages only. M0149-0080e.
	subOID  uint32
	subName string
	// ownerSuperuser records the subscription owner's superuser status at
	// the last transaction start (applyCheckOwnerSuperuser). M0149-0057a.
	ownerSuperuser, ownerSuperuserKnown bool

	// stat is the pg_stat_subscription handle for this worker.
	// When non-nil, every ApplyMessage records the receipt
	// timestamp + the message's reported end LSN, and every
	// commit advances the worker's received_lsn to the commit
	// LSN. Nil disables observability — the legacy path used by
	// existing tests.
	stat *xlog.Subscriber

	// logger receives structured replication-event lines (apply
	// commits, apply errors, tablesync state promotions). nil
	// falls back to slog.Default(); tests pass a discard logger
	// to silence output. See repllog.go for the event vocabulary.
	logger *slog.Logger
}

// applyRel pairs a remote Relation message with its resolved
// local table. Local Table is nil when the remote rel has no
// matching local table — the apply worker rejects subsequent
// changes on it instead of silently dropping data.
type applyRel struct {
	remote *xlog.DecodedRelation
	local  *catalog.Table
	// localIdx maps each REMOTE attribute to its position in the local
	// table's column list, and claimed marks the local columns some remote
	// attribute names. review/260831 EC-3: both used to be rebuilt from the
	// column NAMES for every replicated row; they depend only on the pair of
	// column lists. The remote one is fixed until the next Relation message;
	// local DDL can change the other, which columnMapValid checks.
	localIdx []int
	claimed  []bool
	close    func()
	// newContext makes the context for receive functions that read the catalog.
	newContext func() *Context
}

// NewApplyWorker wires an apply worker to local storage handles.
func NewApplyWorker(cat catalog.Catalog, pool *storage.Pool, txnMgr *transam.Manager) *ApplyWorker {
	return &ApplyWorker{
		cat:       cat,
		pool:      pool,
		txnMgr:    txnMgr,
		relations: map[uint32]*applyRel{},
	}
}

// dbOid returns the subscription's own database oid so sequence-registry
// calls (autoGenerateSerialValues, fillMissingDefaults's nextval())
// resolve the subscribing database's own sequences instead of always
// DefaultDBOid's — mirrors w.cat's SearchPathCatalog wrapping
// (server.applyWorkerCatalog, M0122-0007 4d-ii-part-2b item 1). w.cat is
// always a *catalog.SearchPathCatalog (every construction site routes
// through applyWorkerCatalog); the type assertion is defensive only.
func (w *ApplyWorker) dbOid() uint32 {
	if spc, ok := w.cat.(*catalog.SearchPathCatalog); ok {
		return catalog.NamespaceDBOid(spc.DBOid)
	}
	return catalog.DefaultDBOid
}

// SetSubscriptionContext binds the worker to a subscription's
// tablesync state in the supplied PubSub registry. With both
// arguments non-zero, the apply path consults
// pg_subscription_rel before applying each change and updates it
// after each commit; passing nil/0 disables gating (the legacy
// path used by tests that don't model tablesync). Idempotent;
// safe to call before the first message arrives.
func (w *ApplyWorker) SetSubscriptionContext(ps *catalog.PubSub, subOID uint32) {
	w.pubsub = ps
	w.subOID, w.subName = subOID, ""
	if sub, ok := w.currentSubscription(); ok {
		w.subName = sub.Name
	}
	// The owner's superuser status as the worker starts (MySubscription's
	// ownersuperuser), for maybe_reread_subscription. M0149-0057a.
	w.ownerSuperuserKnown = false
	_ = w.applyCheckOwnerSuperuser()
}

// CheckSubscription is maybe_reread_subscription between transactions: an
// error means the worker must exit and be restarted (the subscription
// owner lost superuser). M0149-0057a.
func (w *ApplyWorker) CheckSubscription() error {
	if w.inXact {
		return nil
	}
	return w.applyCheckOwnerSuperuser()
}

// SetFlushTracking says that the feedback to the publisher waits for the local
// flush of a commit (LocalCommitLSN, LocalFlushLSN), so that the worker may
// commit as the subscription's synchronous_commit says. Without it a commit
// always waits for its flush.
func (w *ApplyWorker) SetFlushTracking(on bool) { w.tracksFlush = on }

// commitContext commits as the worker's synchronous_commit, subsynccommit, says.
func (w *ApplyWorker) commitContext() *Context {
	c := &Context{TxnMgr: w.txnMgr, Ctx: w.ctx, AsyncCommit: w.asyncCommit()}
	if w.proc == nil || w.pubsub == nil {
		return c
	}
	c.Activity, c.ProcNum, c.SyncRep = w.proc.Activity, w.proc.ProcNum, w.proc.SyncRep
	if sub, ok := w.pubsub.LookupSubscriptionByOID(w.subOID); ok && sub != nil {
		c.SyncCommitMode = xlog.ParseSyncCommitLevel(strings.ToLower(strings.TrimSpace(sub.SubSyncCommit())))
	}
	c.SendNotice = func(severity, code, msg, detail, _, _ string) {
		w.log().Warn(msg, "code", code, "detail", detail)
	}
	return c
}

// asyncCommit is whether subsynccommit, which PG's worker sets as its
// synchronous_commit, is off, the default.
func (w *ApplyWorker) asyncCommit() bool {
	if !w.tracksFlush || w.proc == nil || w.proc.WAL == nil || w.pubsub == nil {
		return false
	}
	sub, ok := w.pubsub.LookupSubscriptionByOID(w.subOID)
	if !ok || sub == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(sub.SubSyncCommit())) {
	case "off", "false", "no", "0":
		return true
	}
	return false
}

// LocalCommitLSN is the end of the commit record of the last remote transaction
// applied (XactLastCommitEnd).
func (w *ApplyWorker) LocalCommitLSN() uint64 {
	if w == nil || w.txnMgr == nil || w.subOID == 0 {
		return 0
	}
	return w.txnMgr.ReplOriginLocalLSN(ReplOriginID(w.subOID))
}

// LocalFlushLSN is GetFlushRecPtr; without WAL nothing is ever pending.
func (w *ApplyWorker) LocalFlushLSN() uint64 {
	if w == nil || w.proc == nil || w.proc.WAL == nil {
		return math.MaxUint64
	}
	return w.proc.WAL.FlushedLSN()
}

// SetStatHandle attaches a pg_stat_subscription handle to this
// worker. When set, every ApplyMessage records receipt
// timestamp + reported end LSN via MarkMessage, and every
// commit advances received_lsn via AdvanceReceivedLSN. Nil
// disables observability. Caller owns the handle's lifecycle
// (Register before, Unregister after the apply loop). Idempotent.
func (w *ApplyWorker) SetStatHandle(sub *xlog.Subscriber) {
	w.stat = sub
}

// SetLogger attaches a structured replication-event logger.
// nil falls back to slog.Default(). Idempotent.
func (w *ApplyWorker) SetLogger(l *slog.Logger) {
	w.logger = l
}

// log returns the configured logger or slog.Default() when
// none was set. Centralised so call sites don't repeat the
// nil-check.
func (w *ApplyWorker) log() *slog.Logger {
	if w.logger != nil {
		return w.logger
	}
	return slog.Default()
}

// ApplyMessage handles one decoded pgoutput event. The second
// return value is non-zero only for `C` (commit) messages — it
// carries the remote commit LSN so the caller can advance the
// slot's `confirmed_flush_lsn`. Errors abort the apply and
// rollback the in-progress txn (if any).
func (w *ApplyWorker) ApplyMessage(m *xlog.DecodedMessage) (uint64, error) {
	if m == nil {
		return 0, errors.New("applyworker: nil message")
	}
	if w.stat != nil {
		// Record this frame's arrival timestamp. EndLSN comes from
		// the publisher's reported end-of-WAL on B/C messages
		// (zero on R/I/D, which leaves latest_end_lsn untouched).
		w.stat.MarkMessage(time.Now(), m.EndLSN)
	}
	var (
		commitLSN uint64
		err       error
	)
	if w.inStream && xlog.IsStreamedChangeKind(m.Kind) {
		// handle_streamed_transaction: a change inside a stream segment
		// is spooled until the stream commits. M0149-0063b.
		return 0, w.spoolStreamChange(m)
	}
	if w.skippingChange(m.Kind) {
		// is_skipping_changes: the change of a skipped transaction is
		// dropped. M0149-0071b.
		return 0, nil
	}
	switch m.Kind {
	case 'S', 'E', 'A':
		err = w.applyStreamControl(m)
	case 'c':
		// apply_handle_stream_commit: the spooled changes replay as one
		// transaction; end_lsn is the applied position. M0149-0063b.
		commitLSN = m.EndLSN
		err = w.applyStreamCommit(m)
	case 'p':
		// apply_handle_stream_prepare (two_phase with streaming): the
		// prepare's end_lsn is the applied position. M0149-0069.
		commitLSN = m.EndLSN
		err = w.applyStreamPrepare(m)
	case 'O':
		// ORIGIN (apply_handle_origin): the transaction's changes came to
		// the publisher from a replication origin. PG only checks that it
		// arrives inside a transaction; nothing is applied.
		err = nil
	case 'B':
		err = w.applyBegin(m)
	case 'b':
		// Two-phase (M0149-0068b): begin_prepare / prepare /
		// commit_prepared / rollback_prepared; the prepare's and the
		// finish's end_lsn are the applied position.
		err = w.applyBeginPrepare(m)
	case 'P':
		commitLSN = m.EndLSN
		err = w.applyPrepare(m)
	case 'K':
		commitLSN = m.EndLSN
		err = w.applyFinishPrepared(m, true)
	case 'r':
		commitLSN = m.EndLSN
		err = w.applyFinishPrepared(m, false)
	case 'R':
		err = w.applyRelation(m)
	case 'I':
		err = w.applyInsert(m)
	case 'D':
		err = w.applyDelete(m)
	case 'U':
		err = w.applyUpdate(m)
	case 'T':
		err = w.applyTruncate(m)
	case 'Y':
		// TYPE (logicalrep_write_typ): the publisher names a non-built-in
		// column type before the Relation message that uses it. PG's
		// apply worker only records it in its type map (for error
		// messages, logicalrep_typmap_update); values are applied as
		// text through the LOCAL column's type, as here. M0149-0046g.
		err = nil
	case 'M':
		// MESSAGE is a logical-decoding plugin/extension channel, not a
		// table mutation. PostgreSQL forwards it through pgoutput when the
		// publisher enabled messages; accepting it here keeps an otherwise
		// valid stream and its surrounding transaction intact.
		err = nil
	case 'C':
		// The commit's end_lsn is the position the subscriber has applied
		// up to (apply_handle_commit: store_flush_position(end_lsn));
		// commit_lsn is the record's start. M0149-0061b.
		commitLSN = m.EndLSN
		if commitLSN == 0 {
			commitLSN = m.CommitLSN
		}
		err = w.applyCommit(m)
	default:
		err = fmt.Errorf("applyworker: unsupported pgoutput kind %q", m.Kind)
	}
	err = w.stopped(err)
	var ee *ExecError
	if errors.As(err, &ee) && ee.Context == "" {
		// apply_error_callback: the CONTEXT naming the remote transaction
		// and its finish LSN, which ALTER SUBSCRIPTION ... SKIP takes.
		// M0149-0071b.
		ee.Context = w.applyErrorContext(m)
	}
	if errors.As(err, &ee) {
		// The apply error as PG's server log shows it (ReportApplyConflict,
		// the SET ROLE / privilege / RLS refusals, ...).
		w.log().Error(pgServerLogText(ee))
	}
	if err != nil {
		w.log().Error("logical apply: per-message failure",
			"event", xlog.EventApplyError,
			"sub", w.subName, "kind", string(m.Kind),
			"rel_oid", m.RelOID, "lsn", m.EndLSN, "err", err)
	}
	return commitLSN, err
}

func (w *ApplyWorker) applyBegin(m *xlog.DecodedMessage) error {
	if w.inXact {
		// Defensive: a B inside an open xact means the previous
		// transaction was never finalised. Roll it back to keep
		// state consistent before opening the new one.
		w.rollbackTx()
	}
	if err := w.applyCheckOwnerSuperuser(); err != nil {
		return err
	}
	tx, err := w.txnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return fmt.Errorf("applyworker: begin txn (xid=%d): %w", m.XID, err)
	}
	w.currentTx = tx
	w.commands.Reset()
	w.comboCIDs.Reset()
	w.leaderHandle.Store(uint64(tx.Handle))
	w.inXact = true
	w.reportState("active")
	// replorigin_session_origin: the apply worker's transactions carry
	// its subscription's replication origin into their commit
	// timestamps (track_commit_timestamp), so a later change can tell a
	// row the subscription wrote from one modified locally. M0149-0061j.
	if origin := w.replOrigin(); origin != 0 {
		w.txnMgr.SetTxnOrigin(tx, origin)
	}
	// remote_final_lsn: the Begin message's final_lsn, which
	// should_apply_changes_for_rel compares with a SYNCDONE rel's sync
	// LSN. M0149-0061b.
	w.remoteFinalLSN = m.CommitLSN
	w.remoteXID = uint32(m.XID)
	// maybe_start_skipping_changes(final_lsn / prepare_lsn / the streamed
	// transaction's commit or prepare LSN at replay). M0149-0071b.
	w.maybeStartSkipping(m.CommitLSN)
	return nil
}

func (w *ApplyWorker) applyRelation(m *xlog.DecodedMessage) error {
	if m.Relation == nil {
		return errors.New("applyworker: R message missing relation body")
	}
	rel := m.Relation
	// Resolve the local table by (schema, name). Schema may be
	// empty in v0's pgoutput emit path; treat empty as "default
	// schema" (LookupTable handles unqualified lookup itself).
	local, _ := w.cat.LookupTable(parser.ObjectName{Schema: rel.Schema, Name: rel.Name})
	w.relations[rel.OID] = &applyRel{remote: rel, local: local, newContext: w.newContext}
	return nil
}

// openRel is logicalrep_rel_open (relation.c): the relation map entry of a
// change, with its local table looked up by name again. PG does that after
// any relcache invalidation of the local table; goopg has no such callback,
// so it looks the name up for every change (one map lookup). A table that
// was dropped and re-created, or renamed, is then no longer written through
// the old catalog entry, which lost the rows. columnMap checks the column
// map the same way. M0149-0080c.
//
// The table is locked in mode to the end of the transaction. r.close releases
// the lock early, for a relation that is not to be applied.
func (w *ApplyWorker) openRel(verb string, remoteOID uint32, mode lmgr.Mode) (*applyRel, error) {
	r, ok := w.relations[remoteOID]
	if !ok {
		return nil, fmt.Errorf("applyworker: %s for unknown rel_oid %d (no R message seen)", verb, remoteOID)
	}
	local, release, err := w.lockedRel(mode, func() *catalog.Table {
		t, _ := w.cat.LookupTable(parser.ObjectName{Schema: r.remote.Schema, Name: r.remote.Name})
		return t
	})
	if err != nil {
		return nil, err
	}
	r.close = release
	if local != r.local {
		r.local, r.localIdx, r.claimed = local, nil, nil
	}
	if r.local == nil {
		return nil, fmt.Errorf("applyworker: %s for relation %s.%s has no local table",
			verb, r.remote.Schema, r.remote.Name)
	}
	return r, nil
}

// shouldApplyChangesForRel is should_apply_changes_for_rel (worker.c) for
// the leader apply worker: a change applies only to a relation whose
// pg_subscription_rel row is READY. Rows still in i / d / s are being (or
// were just) copied by the table sync, and a relation the subscription does
// not track yet — published before the next REFRESH PUBLICATION — is
// SUBREL_STATE_UNKNOWN, so its changes are skipped too (its rows arrive
// with the table sync the refresh starts). Without a subscription context
// (direct ApplyWorker use) every change applies.
func (w *ApplyWorker) shouldApplyChangesForRel(r *applyRel) bool {
	if w.pubsub == nil || w.subOID == 0 {
		return true
	}
	// Resolve the local rel's OID from the catalog so the gate keys off
	// the same identifier the tablesync transport used to seed the row.
	localOID := r.local.OID
	sr, tracked := w.pubsub.LookupSubscriptionRel(w.subOID, localOID)
	if !tracked {
		return false
	}
	// SYNCDONE: the table sync's COPY holds every change committed before
	// its sync LSN (statelsn); a transaction whose final LSN is at or past
	// it is not in the copy and applies. M0149-0061b.
	return sr.State == catalog.SubRelStateReady ||
		(sr.State == catalog.SubRelStateSyncDone && sr.LSN != 0 && sr.LSN <= w.remoteFinalLSN)
}

// PromoteSyncedRels is process_syncing_tables_for_apply on an idle stream:
// a SYNCDONE rel whose sync LSN the stream has passed (a keepalive's
// walEnd) becomes READY. M0149-0061b.
func (w *ApplyWorker) PromoteSyncedRels(lsn uint64) {
	w.promoteSyncedRels(lsn)
}

func (w *ApplyWorker) applyInsert(m *xlog.DecodedMessage) error {
	if !w.inXact {
		return errors.New("applyworker: INSERT outside transaction")
	}
	r, err := w.openRel("INSERT", m.RelOID, lmgr.RowExclusiveLock)
	if err != nil {
		return err
	}
	// Tablesync gate: while the relation is still at state 'i'
	// or 'd' (initial COPY in progress) or 's' (snapshot drained
	// but apply hasn't crossed the sync-end LSN), the row is
	// either already coming through tablesync or we'd be
	// double-applying it. Skip silently — the row will reach
	// the local table via the tablesync worker. State 'r'
	// (ready) is the only state where streaming applies.
	if !w.shouldApplyChangesForRel(r) {
		r.close()
		return nil
	}
	row, unchanged, missing, err := r.decodeTuple(m.NewTuple)
	if err != nil {
		return fmt.Errorf("applyworker: decode insert tuple for %q: %w", r.local.Name, err)
	}
	// Defensive: pgoutput's encoder never emits 'u' for an INSERT
	// (there is no pre-image heap row to inherit from). A corrupt
	// stream that did so would silently install NULL — refuse here.
	for i, u := range unchanged {
		if u {
			return fmt.Errorf("applyworker: INSERT new-tuple for %q col %d: 'u' (unchanged TOAST) status not valid on INSERT",
				r.local.Name, i)
		}
	}
	// writeHeapRow expects a Context carrying Pool / Tx. Build
	// a minimal one — the apply worker doesn't have a session
	// or planner state.
	ctx := w.newContext()
	// The conflict search (applyFindConflicts) reads under the apply
	// transaction's snapshot.
	if w.txnMgr != nil {
		if snap, serr := w.txnMgr.SnapshotFor(w.currentTx); serr == nil {
			ctx.Snap = snap
		}
	}
	// Subscriber-extra columns (missing[i]=true): evaluate the column's
	// DEFAULT clause so logical replication preserves CREATE TABLE
	// DEFAULT semantics across schema-extended subscribers. Mirrors
	// upstream's slot_fill_defaults() in
	// src/backend/replication/logical/worker.c. Columns with no DEFAULT
	// stay NullDatum (matches PG's behaviour when NOT NULL is absent;
	// a NOT NULL column without DEFAULT will fail the heap write).
	// M0103-0007 rung 13 — see docs/design/0103-0036.
	if err := fillMissingDefaults(ctx, r.local, row, missing); err != nil {
		return err
	}
	// A subscriber-only serial or identity column takes its sequence's
	// next value, as slot_fill_defaults' nextval() default does in PG
	// (goopg keeps that nextval out of DefaultExpr). M0149-0044a.
	if err := autoGenerateSerialValues(ctx, r.local, r.local.Columns, row, missing); err != nil {
		return err
	}

	// apply_handle_tuple_routing: a partitioned local table takes the row
	// into the leaf partition it routes to (ExecFindPartition), whose
	// triggers, generated columns, indexes and conflict report apply.
	// M0149-0056b.
	tgt := r.local
	if len(r.local.PartitionKey) > 0 {
		leaf, rerr := w.routeAndLock(ctx, r.local, row)
		if rerr != nil {
			return rerr
		}
		if leaf != r.local {
			row = remapParentRowToChild(row, nil, r.local.Columns, leaf.Columns)
			tgt = leaf
		}
	}

	// SwitchToUntrustedUser + TargetPrivilegesCheck(ACL_INSERT). M0149-0057a.
	if err := applyTableAccess(ctx, w, tgt, "insert"); err != nil {
		return err
	}

	// ExecSimpleRelationInsert: BEFORE ROW triggers may replace the row
	// or skip it (RETURN NULL). M0149-0040c.
	trigCtx := w.triggerContext(ctx)
	row, keep, err := fireTriggers(trigCtx, tgt, "before", "insert", nil, row)
	if err != nil {
		return fmt.Errorf("applyworker: BEFORE INSERT trigger on %q: %w", tgt.Name, err)
	}
	if !keep {
		return nil
	}
	// ExecComputeStoredGenerated after the BEFORE ROW triggers: the
	// subscriber computes its own generated columns (a published column
	// never maps onto one — columnMap rejects that).
	if err := computeStoredGenerated(ctx, tgt, tgt.Columns, row); err != nil {
		return err
	}

	rel := w.cat.RelFileNode(tgt)
	// insert_exists / multiple_unique_conflicts (CheckAndReportConflict).
	// M0149-0056a.
	// FindConflictTuple waits for an in-progress inserter of the same key
	// (XactLockTableWait) — another apply transaction, e.g. a parallel
	// apply worker's — before deciding, so a conflict is never missed
	// while that transaction is open. M0149-0063c.
	if err := applyWaitForUniqueInserters(ctx, tgt, row); err != nil {
		return err
	}
	conflicts, err := applyFindConflicts(ctx, rel, tgt, tgt.Columns, row, nil)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return w.applyConflictError(ctx, tgt, tgt.Columns, "insert_exists", conflicts, row)
	}
	ptr, err := writeHeapRowReturning(ctx, rel, tgt.Columns, row)
	if err != nil {
		return fmt.Errorf("applyworker: writeHeapRow %q: %w", tgt.Name, err)
	}
	// Maintain unique/primary-key indexes so fresh-session queries
	// using equality predicates on indexed columns find the row.
	// Without this, the dispatcher's IndexScan returns 0 rows even
	// though SeqScan still sees the tuple — the M0103-0007 rung-1
	// fresh-session visibility gap surfaced in
	// `TestPubSubClusterSmokePGToGoopgFreshSessionVisibility`.
	if err := maintainUniqueIndexesForInsert(ctx, tgt, tgt.Columns, row, ptr); err != nil {
		return w.applyLateConflict(ctx, rel, tgt, "insert_exists", row, &applyIndexError{err, ptr})
	}
	if err := queueAfterRowTriggers(trigCtx, tgt, "insert", nil, row, nil); err != nil {
		return fmt.Errorf("applyworker: AFTER INSERT trigger on %q: %w", tgt.Name, err)
	}
	return nil
}

// triggerContext is the Context the apply worker fires triggers with:
// the subscriber database's routines resolve, and the session runs with
// session_replication_role = replica, as the apply worker's does
// (SetConfigOption in ApplyWorkerMain), so only REPLICA and ALWAYS
// triggers fire (TriggerEnabled). M0149-0040c.
func (w *ApplyWorker) triggerContext(ctx *Context) *Context {
	ctx.CurrentDatabaseOid = w.dbOid()
	if w.proc == nil || w.proc.Settings == nil {
		ctx.GetSetting = ApplySetting(w.setting)
	}
	return ctx
}

// remoteUpdatedColumns is apply_handle_update's updatedCols: every local
// column the remote new tuple carries a value for (not an unchanged
// TOAST cell, not a subscriber-only column). Logical replication ships
// whole rows, so an UPDATE OF trigger fires for any of them.
func remoteUpdatedColumns(cols []catalog.Column, unchanged, missing []bool) map[string]bool {
	out := make(map[string]bool, len(cols))
	for i, c := range cols {
		if (i < len(unchanged) && unchanged[i]) || (i < len(missing) && missing[i]) {
			continue
		}
		out[c.Name] = true
	}
	return out
}

func (w *ApplyWorker) applyDelete(m *xlog.DecodedMessage) error {
	if !w.inXact {
		return errors.New("applyworker: DELETE outside transaction")
	}
	r, err := w.openRel("DELETE", m.RelOID, lmgr.RowExclusiveLock)
	if err != nil {
		return err
	}
	if !w.shouldApplyChangesForRel(r) {
		r.close()
		return nil
	}
	// Empty old-tuple means we have no key to find the row — skip.
	if len(m.OldTuple) == 0 {
		return nil
	}
	keyRow, err := r.decodeOldTuple(m.OldTuple)
	if err != nil {
		return fmt.Errorf("applyworker: decode delete old-tuple for %q: %w", r.local.Name, err)
	}
	ctx := w.applyContext()
	if len(r.local.PartitionKey) > 0 {
		return w.applyDeletePartitioned(ctx, r, keyRow)
	}
	if err := applyTableAccess(ctx, w, r.local, "delete"); err != nil {
		return err
	}
	rel := w.cat.RelFileNode(r.local)
	// apply_handle_delete_internal: locate ONE row (FindReplTupleInLocalRel,
	// through the identity / usable index when there is one), then delete
	// that row. A missing row is the delete_missing conflict: skipped.
	found, err := applyLockTuple(ctx, rel, r.local, r.local.Columns, keyRow, applyLocalIndex(ctx, r.local, r.remote, r.claimed))
	if err != nil {
		return err
	}
	if found == nil {
		w.logApplyConflict(ctx, r.local, r.local.Columns, "delete_missing", "Could not find the row to be deleted.", nil, nil, keyRow)
		return nil
	}
	w.checkOriginDiffers(ctx, r.local, r.local.Columns, "delete", found, nil, keyRow)
	// ExecSimpleRelationDelete: BEFORE ROW triggers see the located row
	// and may skip the delete; AFTER ROW triggers follow it. M0149-0040c.
	trigCtx := w.triggerContext(ctx)
	if tableHasTrigger(r.local, "before", "delete", true) {
		_, keep, terr := fireTriggers(trigCtx, r.local, "before", "delete", found.row, nil)
		if terr != nil {
			return fmt.Errorf("applyworker: BEFORE DELETE trigger on %q: %w", r.local.Name, terr)
		}
		if !keep {
			return nil
		}
	}
	if err := applyDeleteTuple(ctx, rel, r.local.Columns, found.ptr); err != nil {
		return err
	}
	if tableHasTrigger(r.local, "after", "delete", true) {
		if err := queueAfterRowTriggers(trigCtx, r.local, "delete", found.row, nil, nil); err != nil {
			return fmt.Errorf("applyworker: AFTER DELETE trigger on %q: %w", r.local.Name, err)
		}
	}
	return nil
}

func (w *ApplyWorker) applyUpdate(m *xlog.DecodedMessage) error {
	if !w.inXact {
		return errors.New("applyworker: UPDATE outside transaction")
	}
	r, err := w.openRel("UPDATE", m.RelOID, lmgr.RowExclusiveLock)
	if err != nil {
		return err
	}
	if !w.shouldApplyChangesForRel(r) {
		r.close()
		return nil
	}
	newRow, newUnchanged, newMissing, err := r.decodeTuple(m.NewTuple)
	if err != nil {
		return fmt.Errorf("applyworker: decode update new-tuple for %q: %w", r.local.Name, err)
	}

	// Build the row-locator key. Under REPLICA IDENTITY DEFAULT
	// pgoutput omits OldTuple entirely when no key columns
	// changed (see `logicalrep_write_update` in upstream proto.c):
	// the byte after rel_oid is 'N' directly, so the decoder
	// leaves OldTuple empty. In that case we synthesise the
	// key from the new tuple's PK columns — the key didn't
	// change by definition, so newRow's PK values name the
	// pre-image row.
	var oldKeyRow Row
	if len(m.OldTuple) > 0 {
		// 'u' cells in OldTuple become NullDatum which
		// rowMatchesKey treats as wildcards — correct, since
		// the publisher didn't tell us the pre-image value.
		// missing[] cells (subscriber-extra columns) likewise
		// become NullDatum wildcards in the key — those columns
		// never exist on the publisher side so they can't
		// participate in row-locator matching.
		oldKeyRow, err = r.decodeOldTuple(m.OldTuple)
		if err != nil {
			return fmt.Errorf("applyworker: decode update old-tuple for %q: %w", r.local.Name, err)
		}
	} else {
		// Rung 12: prefer the wire's per-column identity flags
		// (LOGICALREP_IS_REPLICA_IDENTITY, bit 0 of DecodedAttr.Flags)
		// so REPLICA IDENTITY USING INDEX on a non-PK unique index
		// resolves correctly even when the subscriber declares no PK.
		// Falls back to the subscriber-side PK lookup when the stream
		// carries no identity hints (older or corrupt publishers).
		oldKeyRow = replicaIdentityKeyRow(r.remote.Columns, r.local.Columns, newRow)
		if oldKeyRow == nil {
			oldKeyRow = primaryKeyOnlyRow(w.cat, r.local, newRow)
		}
		if oldKeyRow == nil {
			// No identity hint AND no subscriber PK — there's no
			// safe way to locate the pre-image row from a
			// no-old-tuple UPDATE. Same conservative behaviour
			// the prior path took for any empty OldTuple, just
			// made explicit.
			return nil
		}
	}
	ctx := w.applyContext()
	if len(r.local.PartitionKey) > 0 {
		return w.applyUpdatePartitioned(ctx, r, oldKeyRow, newRow, newUnchanged, newMissing)
	}
	if err := applyTableAccess(ctx, w, r.local, "update"); err != nil {
		return err
	}
	rel := w.cat.RelFileNode(r.local)
	// apply_handle_update_internal: locate ONE row through the identity /
	// usable index (or the heap), then update that row.
	found, err := applyLockTuple(ctx, rel, r.local, r.local.Columns, oldKeyRow, applyLocalIndex(ctx, r.local, r.remote, r.claimed))
	if err != nil {
		return err
	}
	if found == nil {
		// update_missing: PG LOGs the conflict and skips the change
		// (apply_handle_update_internal). M0149-0061e.
		w.logApplyConflict(ctx, r.local, r.local.Columns, "update_missing", "Could not find the row to be updated.", nil, newRow, oldKeyRow)
		return nil
	}
	w.checkOriginDiffers(ctx, r.local, r.local.Columns, "update", found, newRow, oldKeyRow)
	// ExecSimpleRelationUpdate: BEFORE ROW triggers see the located old
	// row and the new one (its unchanged-TOAST and subscriber-only cells
	// taken from the old row) and may replace or skip it; AFTER ROW
	// triggers follow. M0149-0040c.
	trigCtx := w.triggerContext(ctx)
	updCols := remoteUpdatedColumns(r.local.Columns, newUnchanged, newMissing)
	if found != nil {
		applyFillFromOld(newRow, found.row, newUnchanged, newMissing)
		if tableHasTrigger(r.local, "before", "update", true) {
			var keep bool
			newRow, keep, err = fireTriggersCols(trigCtx, r.local, "before", "update", found.row, newRow, updCols)
			if err != nil {
				return fmt.Errorf("applyworker: BEFORE UPDATE trigger on %q: %w", r.local.Name, err)
			}
			if !keep {
				return nil
			}
		}
	}
	// update_exists / multiple_unique_conflicts: another local row already
	// holds one of the new row's unique keys. M0149-0056a.
	var skip *storage.ItemPointer
	if found != nil {
		skip = &found.ptr
	}
	if found != nil {
		if err := applyWaitForUniqueUpdaters(ctx, r.local, found.row, newRow); err != nil {
			return err
		}
	}
	conflicts, err := applyFindConflicts(ctx, rel, r.local, r.local.Columns, newRow, skip)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return w.applyConflictError(ctx, r.local, r.local.Columns, "update_exists", conflicts, newRow)
	}
	if err := applyUpdateFound(ctx, rel, r.local, r.local.Columns, found, newRow); err != nil {
		return w.applyLateConflict(ctx, rel, r.local, "update_exists", newRow, err)
	}
	if found != nil && tableHasTrigger(r.local, "after", "update", true) {
		if err := queueAfterRowTriggers(trigCtx, r.local, "update", found.row, newRow, updCols); err != nil {
			return fmt.Errorf("applyworker: AFTER UPDATE trigger on %q: %w", r.local.Name, err)
		}
	}
	return nil
}

// applyTruncate handles pgoutput 'T' frames. The publisher emits one
// 'T' message per TRUNCATE statement, listing every relation in the
// statement (CASCADE expansion is performed publisher-side so the
// relid list already includes the transitive closure of foreign-key
// targets). On the subscriber we treat TRUNCATE as a bulk DELETE:
// for each relid we look up the local table via the relation cache
// and stamp xmax on every visible tuple in the heap so subsequent
// MVCC scans see them as dead. The work happens inside the open
// apply transaction so a rollback before COMMIT discards the marks
// alongside any other apply changes — symmetric with applyDelete.
//
// RESTART IDENTITY (bit 1 of TruncateOption) and CASCADE (bit 0)
// are honoured at the publisher: bit 0 was already used to decide
// which relids to ship, and goopg's apply path has no sequence
// state to reset. We record the option for diagnostics but take no
// extra action.
//
// Unknown relids (no prior 'R' message) are an apply error — same
// policy as applyDelete / applyUpdate: a TRUNCATE for a relation
// goopg never saw a relation descriptor for points at a publisher /
// subscriber catalog drift the operator must investigate, not a
// silent data-loss outcome.
func (w *ApplyWorker) applyTruncate(m *xlog.DecodedMessage) error {
	if !w.inXact {
		return errors.New("applyworker: TRUNCATE outside transaction")
	}
	im, _ := underlyingInMemory(w.cat)
	dbOid := catalog.NamespaceDBOid(w.dbOid())
	// Every relation is locked before the first is truncated, and before the
	// snapshot that says which rows there are.
	var named, targets []*catalog.Table
	seen := map[uint32]bool{}
	for _, oid := range m.TruncateRels {
		r, err := w.openRel("TRUNCATE", oid, lmgr.AccessExclusiveLock)
		if err != nil {
			return err
		}
		// apply_handle_truncate: a rel not yet synchronized is skipped
		// (should_apply_changes_for_rel), and a partitioned target is
		// truncated with all its partitions (find_all_inheritors) — a
		// partitioned table has no storage of its own, so truncating only
		// its relfilenode left every row in place. M0149-0061d.
		if !w.shouldApplyChangesForRel(r) {
			r.close()
			continue
		}
		named = append(named, r.local)
		tree := []*catalog.Table{r.local}
		for i := 0; i < len(tree); i++ {
			if t := tree[i]; !seen[t.OID] {
				seen[t.OID] = true
				targets = append(targets, t)
			}
			if im == nil || tree[i].PartitionMethod == "" && len(tree[i].PartitionKey) == 0 {
				continue
			}
			for _, c := range im.PartitionChildren(tree[i].OID, dbOid) {
				if c == nil {
					continue
				}
				child, _, err := w.lockedRel(lmgr.AccessExclusiveLock, func() *catalog.Table {
					t, _ := im.LookupTableByOID(c.OID, dbOid)
					return t
				})
				if err != nil {
					return err
				}
				if child != nil { // dropped during the wait
					tree = append(tree, child)
				}
			}
		}
	}
	if len(targets) == 0 {
		return nil
	}
	ctx := w.applyContext()
	for _, t := range targets {
		if err := truncateRelation(ctx, w.cat.RelFileNode(t)); err != nil {
			return fmt.Errorf("applyworker: truncate %q: %w", t.Name, err)
		}
	}
	// TRUNCATE_RESTART_SEQS (logicalrep_write_truncate's option bit 2):
	// apply_handle_truncate passes restart_seqs to ExecuteTruncateGuts, which
	// resets the tables' owned sequences. M0149-0047.
	if m.TruncateOption&truncateOptRestartSeqs != 0 {
		for _, t := range named {
			restartTruncatedSequences(ctx, t, w.dbOid(), false)
		}
	}
	return nil
}

// truncateOptRestartSeqs is TRUNCATE_RESTART_SEQS in a pgoutput Truncate
// message's option byte (TRUNCATE_CASCADE is 1; the apply worker always
// truncates RESTRICT, as PG's does).
const truncateOptRestartSeqs = 2

// applyContext builds a minimal executor Context for apply-worker
// storage operations. Pool, Catalog, TxnMgr, Tx, and Snap are set.
// The XID is materialised eagerly so xmax stamps are never written
// as InvalidTransactionID (0) — which would be invisible to future
// readers because Xmax=0 means "no deleter".
func (w *ApplyWorker) applyContext() *Context {
	ctx := w.newContext()
	if err := ctx.MaterializeWriterXID(); err == nil && ctx.Tx.XID != w.currentTx.XID {
		// Sync the newly materialized XID back to the apply worker's
		// transaction so subsequent Commit calls use the right XID state.
		w.currentTx.XID = ctx.Tx.XID
	}
	snap, _ := w.txnMgr.SnapshotFor(w.currentTx)
	ctx.Snap = snap
	// Each change is a command of its own (begin_replication_step), and can
	// change rows of those before it.
	ctx.SetCmdCounter(&w.commands)
	ctx.SetComboCIDStore(&w.comboCIDs)
	ctx.GetCurrentCommandId(true)
	ctx.CommandCounterIncrement()
	return ctx
}

// applyFillFromOld copies the located old row's values into newRow for the
// cells the publisher did not send: 'u' (unchanged TOAST) columns and
// subscriber-only columns, which an UPDATE must not reset to NULL.
func applyFillFromOld(newRow, oldRow Row, newUnchanged, newMissing []bool) {
	for i := range newRow {
		if i >= len(oldRow) {
			break
		}
		if (i < len(newUnchanged) && newUnchanged[i]) || (i < len(newMissing) && newMissing[i]) {
			newRow[i] = oldRow[i]
		}
	}
}

// applyUpdateFound replaces the located row found with newRow. found == nil keeps goopg's
// pre-existing behaviour of installing newRow anyway; PG skips the change
// as the update_missing conflict (M0149-0044c).
func applyUpdateFound(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, found *applyFoundTuple, newRow Row) error {
	// The subscriber's generated columns are recomputed from the new row
	// (ExecComputeStoredGenerated in ExecSimpleRelationUpdate), after any
	// BEFORE ROW trigger has run.
	if err := computeStoredGenerated(ctx, tbl, cols, newRow); err != nil {
		return err
	}
	tup, err := prepareHeapTuple(ctx, rel, cols, newRow)
	if err != nil {
		return err
	}
	var replaced []varatt.Pointer
	if found != nil {
		// heap_update: no new index entries if the new version fits on the page
		// and no indexed column changes.
		t := &rowTarget{ctx: ctx, rel: rel, cols: cols, ptr: found.ptr, req: multixact.StatusUpdate}
		if tbl != nil {
			hot, keys := applyColumnsUnchanged(ctx, tbl, found.row, newRow)
			if keys {
				t.req = multixact.StatusNoKeyUpdate
			}
			if hot {
				if used, err := tryApplyHOTUpdate(ctx, rel, cols, found.ptr.Block, found.ptr.Offset, tup, nil); err != nil || used {
					return err
				}
			}
		}
		if err := applyStampTuple(t, "update"); err != nil {
			return err
		}
		replaced = t.external
	}
	ptr, err := placeHeapTuple(ctx, rel, tup)
	if err != nil {
		return err
	}
	if err := toastDeleteReplaced(ctx, rel, cols, replaced, &tup); err != nil {
		return err
	}
	if tbl != nil {
		if err := maintainUniqueIndexesForInsert(ctx, tbl, cols, newRow, ptr); err != nil {
			return &applyIndexError{err, ptr}
		}
	}
	// simple_table_tuple_update is a heap_update: the old version's t_ctid
	// points at the new one, so a concurrent READ COMMITTED DELETE or
	// UPDATE that waited on this apply transaction follows the chain to
	// the new row (EvalPlanQual) instead of skipping it — as updateOp's
	// non-HOT path links it (M0100-0005z). M0149-0062a.
	if found != nil {
		if cerr := stampOldCtid(ctx, rel, found.ptr.Block, found.ptr.Offset, ptr); cerr != nil {
			return cerr
		}
	}
	return nil
}

// applyUpdateByKey locates the first row matching oldKeyRow by heap scan and
// replaces it with newRow, filling 'u' (unchanged TOAST) and subscriber-only
// cells from the located row.
func applyUpdateByKey(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, oldKeyRow, newRow Row, newUnchanged, newMissing []bool) error {
	found, err := applyLockTuple(ctx, rel, tbl, cols, oldKeyRow, nil)
	if err != nil {
		return err
	}
	if found != nil {
		applyFillFromOld(newRow, found.row, newUnchanged, newMissing)
	}
	return applyUpdateFound(ctx, rel, tbl, cols, found, newRow)
}

// rowMatchesKey returns true when every non-null datum in keyRow equals
// the corresponding datum in row. Null datums in keyRow are skipped
// (treated as "don't care").
// primaryKeyOnlyRow returns a partial-key Row aligned with tbl's
// columns: positions belonging to the primary-key index hold their
// value from `full`; every other position is NullDatum. rowMatchesKey
// treats NullDatum cells as "don't care", so the result is a valid
// row-locator key for `applyUpdateByKey` / `applyDeleteByKey`. Returns
// nil when the table has no primary key — callers should treat that
// as "cannot synthesise a key" rather than "no PK columns matter".
//
// Used by applyUpdate when pgoutput omits OldTuple (REPLICA IDENTITY
// DEFAULT + key columns unchanged), where the new tuple's PK values
// also name the pre-image row.
func primaryKeyOnlyRow(cat catalog.Catalog, tbl *catalog.Table, full Row) Row {
	if cat == nil || tbl == nil {
		return nil
	}
	var pkCols []string
	for _, idx := range cat.IndexesOnTable(tbl) {
		if idx.Primary {
			pkCols = idx.Columns
			break
		}
	}
	if len(pkCols) == 0 {
		return nil
	}
	key := make(Row, len(full))
	for i := range key {
		key[i] = NullDatum
	}
	for _, pkName := range pkCols {
		for i, col := range tbl.Columns {
			if col.Name == pkName {
				if i < len(full) {
					key[i] = full[i]
				}
				break
			}
		}
	}
	return key
}

// replicaIdentityKeyRow synthesises a row-locator key from `newRow` using
// the publisher's per-column identity flags carried on each Relation-message
// attribute. It is the rung-12 (M0103-0007) replacement for `primaryKeyOnlyRow`
// in `applyUpdate`'s no-OldTuple branch: where `primaryKeyOnlyRow` looked up
// the subscriber-side PRIMARY KEY columns, this helper consults the wire's
// `LOGICALREP_IS_REPLICA_IDENTITY` bit (Flags & 0x01) so REPLICA IDENTITY
// USING INDEX — where the publisher's identity columns belong to a non-PK
// unique index — resolves correctly even when the subscriber declares no PK
// at all.
//
// Mirrors upstream PG: `logicalrep_write_attrs` sets the bit on each column
// covered by the active REPLICA IDENTITY (PK for DEFAULT, all columns for
// FULL, the chosen unique-index columns for USING INDEX, none for NOTHING).
// `rowMatchesKey` ignores NullDatum cells, so the returned partial-key Row
// matches the heap by exactly the columns the publisher named.
//
// Returns nil when no remote column carries the identity flag — older or
// corrupt streams without identity hints fall back to `primaryKeyOnlyRow` in
// `applyUpdate`. Design doc:
// docs/design/0103-0035-m0103-0007-rung-12-pg-to-goopg-replica-identity-index.md.
func replicaIdentityKeyRow(remoteCols []xlog.DecodedAttr, localCols []catalog.Column, newRow Row) Row {
	if len(newRow) != len(localCols) {
		return nil
	}
	key := make(Row, len(localCols))
	for i := range key {
		key[i] = NullDatum
	}
	any := false
	for _, rc := range remoteCols {
		if rc.Flags&0x01 == 0 {
			continue
		}
		for j, lc := range localCols {
			if lc.Name == rc.Name {
				key[j] = newRow[j]
				any = true
				break
			}
		}
	}
	if !any {
		return nil
	}
	return key
}

func rowMatchesKey(row, keyRow Row) bool {
	for i, k := range keyRow {
		if i >= len(row) {
			return false
		}
		if !applyColumnMatches(row[i], k) {
			return false
		}
	}
	return true
}

// keyNull is a NULL that the row has to have too: that of a REPLICA IDENTITY FULL
// old row. Other NULLs of a key row stand for columns that it does not have.
var keyNull = Datum{Kind: KindNull, Int: 1}

func applyColumnMatches(d, key Datum) bool {
	if key.IsNull() {
		return key.Int == 0 || d.IsNull()
	}
	return applyDatumEqual(d, key)
}

// decodeOldTuple is decodeTuple for an old row, by which the local row is found.
func (r *applyRel) decodeOldTuple(tup []xlog.DecodedColumn) (Row, error) {
	row, _, _, err := r.decodeTuple(tup)
	if err != nil || r.remote.Replident != 'f' {
		return row, err
	}
	for i, col := range tup {
		if col.Status == 'n' {
			row[r.localIdx[i]] = keyNull
		}
	}
	return row, nil
}

// applyDatumEqual compares two Datums for equality by kind and value.
// Used only by the apply worker's key-matching scan.
func applyDatumEqual(a, b Datum) bool {
	if a.Kind != b.Kind {
		if (a.Kind == KindString) &&
			(b.Kind == KindString) {
			return a.StringValue() == b.StringValue()
		}
		return false
	}
	switch a.Kind {
	case KindNull:
		return true
	case KindInt:
		return a.Int == b.Int
	case KindBool:
		return a.BoolValue() == b.BoolValue()
	case KindString:
		return a.StringValue() == b.StringValue()
	case KindToastPointer:
		return false
	}
	c, err := compareDatum(a, b, 0)
	return err == nil && c == 0
}

func (w *ApplyWorker) applyCommit(m *xlog.DecodedMessage) error {
	if w.inXact {
		// apply_handle_commit_internal: replorigin_session_origin_lsn /
		// _timestamp name the remote commit, which the commit record's
		// xl_xact_origin carries. M0149-0062a.
		remoteEnd := m.EndLSN
		if remoteEnd == 0 {
			remoteEnd = m.CommitLSN
		}
		w.txnMgr.SetTxnOriginProgress(w.currentTx, remoteEnd, int64(m.CommitTime))
		w.stopSkipping()
		if err := w.commitContext().CommitTransaction(w.currentTx); err != nil {
			return fmt.Errorf("applyworker: commit (commit_lsn=%d): %w", m.CommitLSN, err)
		}
		w.releaseLocks()
		w.inXact = false
		w.leaderHandle.Store(0)
		w.currentTx = transam.Transaction{}
	}
	// (Idle commit with no Begin observed — v0 pgoutput can emit
	// commit-only sequences when every change was filtered.
	// Falls through to the tablesync promotion check below.)
	endLSN := m.EndLSN
	if endLSN == 0 {
		endLSN = m.CommitLSN
	}
	// process_syncing_tables(commit_data.end_lsn).
	w.promoteSyncedRels(endLSN)
	if w.stat != nil {
		w.stat.AdvanceReceivedLSN(endLSN)
	}
	w.log().Debug("logical apply: commit",
		"event", xlog.EventApplyCommit,
		"sub", w.subName, "xid", m.XID, "lsn", m.CommitLSN)
	// clear_subscription_skip_lsn(commit_lsn). M0149-0071b.
	w.stopSkipping()
	w.clearSkipLSN(m.CommitLSN)
	return nil
}

// promoteSyncedRels advances every subscription_rel in state 's'
// whose recorded sync-end LSN has been crossed by this commit
// to state 'r'. Mirrors the apply-worker side of upstream
// worker.c's process_syncing_tables_for_apply: once the apply
// stream has replayed past the snapshot LSN that tablesync
// captured, it is safe to merge the relation into the streaming
// path without double-applying. v0's tablesync transport records
// LSN=0 (no per-snapshot handoff yet), so the first observed
// commit promotes any 's' rel — conservative but correct given
// the COPY happens on the same publisher/slot timeline as the
// streaming apply.
func (w *ApplyWorker) promoteSyncedRels(commitLSN uint64) {
	if w.pubsub == nil || w.subOID == 0 {
		return
	}
	promoted := false
	for _, sr := range w.pubsub.SubscriptionRels(w.subOID) {
		if sr.State != catalog.SubRelStateSyncDone {
			continue
		}
		if commitLSN < sr.LSN {
			continue
		}
		if _, err := w.pubsub.AdvanceSubscriptionRel(w.subOID, sr.RelOID,
			catalog.SubRelStateReady, commitLSN); err == nil {
			w.log().Info("logical apply: tablesync rel promoted",
				"event", xlog.EventTablesyncStateChange,
				"sub", w.subName, "rel_oid", sr.RelOID,
				"from", catalog.SubRelStateSyncDone,
				"to", catalog.SubRelStateReady,
				"lsn", commitLSN)
			promoted = true
		}
	}
	// process_syncing_tables_for_apply: once every table is READY a
	// subscription whose two_phase is pending has its worker restart at
	// once ("will restart so that two_phase can be enabled"), before it
	// applies anything more — a later prepared transaction then arrives
	// at its PREPARE, with the prepare LSN as its finish LSN. goopg's
	// launcher used to notice only at its next poll. M0149-0071b.
	if promoted && w.onSyncReady != nil {
		if sub, ok := w.currentSubscription(); ok && sub.TwoPhase() == "p" {
			ready := true
			for _, sr := range w.pubsub.SubscriptionRels(w.subOID) {
				if sr.State != catalog.SubRelStateReady {
					ready = false
					break
				}
			}
			if ready {
				w.onSyncReady()
			}
		}
	}
}

// decodePgoutputTupleAsRow parses each pgoutput text-format
// column value to a Datum compatible with the local table's
// column type. Status 'n' becomes NullDatum; status 't' is
// parsed per type; status 'u' (unchanged TOAST) becomes
// NullDatum with the corresponding `unchanged` slot set to
// true so a downstream UPDATE apply can fill the cell from
// the matched heap row before insert. Callers that don't
// expect 'u' (INSERT, DELETE-key, OldTuple key match) can
// ignore the mask — the NullDatum + rowMatchesKey's
// "skip NULL key cells" semantics yield correct behaviour
// for OldTuple/key-row use cases.
// pgoutputColumnMap resolves each remote attribute to its local column
// position by NAME — PG's apply worker resolves attributes by name, not by
// position, so subscriber DDL may order the columns differently or add columns
// the publisher does not have. Both sides emit catalog-normalised lowercase
// names; a quoted-identifier mismatch surfaces as the error below. claimed[j]
// marks the local columns some remote attribute names; the unclaimed positions
// are subscriber-extra (M0103-0007 rung 11).
// review/260831 EC-3: this is the part of the tuple decode that depends only on
// the two column lists, lifted out so an apply relation can resolve it once
// (see applyRel.columnMap) instead of once per replicated row.
func pgoutputColumnMap(remoteCols []xlog.DecodedAttr, localCols []catalog.Column) ([]int, []bool, error) {
	localIdx := make([]int, len(remoteCols))
	claimed := make([]bool, len(localCols))
	for i, rc := range remoteCols {
		found := -1
		for j, lc := range localCols {
			if lc.Name == rc.Name {
				found = j
				break
			}
		}
		if found < 0 {
			return nil, nil, fmt.Errorf("remote col %q has no matching local column", rc.Name)
		}
		localIdx[i] = found
		claimed[found] = true
	}
	return localIdx, claimed, nil
}

// decodeTuple decodes one replicated tuple against this relation, using the
// cached column map. review/260831 EC-3.
func (r *applyRel) decodeTuple(tup []xlog.DecodedColumn) (Row, []bool, []bool, error) {
	localIdx, claimed, err := r.columnMap()
	if err != nil {
		return nil, nil, nil, err
	}
	return decodePgoutputTupleAsRowWith(r.newContext, localIdx, claimed, r.remote.Columns, r.local.Columns, tup)
}

// columnMapValid reports that the cached column map still describes the
// local table: the same number of columns, and every remote attribute's
// position still holds the column of that name, not a generated one. Local
// DDL changes the column list in place, so a position kept across it can be
// past the end (DROP COLUMN) or name another column (DROP then ADD). Column
// names are unique, so this is enough, and it is linear where the rebuild is
// quadratic. M0149-0080c.
func (r *applyRel) columnMapValid() bool {
	cols := r.local.Columns
	if r.localIdx == nil || len(r.localIdx) != len(r.remote.Columns) || len(r.claimed) != len(cols) {
		return false
	}
	for i, j := range r.localIdx {
		if j >= len(cols) || cols[j].Name != r.remote.Columns[i].Name || cols[j].GeneratedExpr != "" {
			return false
		}
	}
	return true
}

// columnMap returns this relation's remote->local column map, resolving it on
// first use and again after local DDL. review/260831 EC-3, M0149-0080c.
func (r *applyRel) columnMap() ([]int, []bool, error) {
	if !r.columnMapValid() {
		idx, claimed, err := pgoutputColumnMap(r.remote.Columns, r.local.Columns)
		if err != nil {
			return nil, nil, err
		}
		var gen []string
		for i, rc := range r.remote.Columns {
			if r.local.Columns[idx[i]].GeneratedExpr != "" {
				gen = append(gen, rc.Name)
			}
		}
		if err := IncompatibleGeneratedColumnsError(r.remote.Schema, r.remote.Name, gen); err != nil {
			return nil, nil, err
		}
		r.localIdx, r.claimed = idx, claimed
	}
	return r.localIdx, r.claimed, nil
}

func decodePgoutputTupleAsRow(remoteCols []xlog.DecodedAttr, localCols []catalog.Column, tup []xlog.DecodedColumn) (Row, []bool, []bool, error) {
	localIdx, claimed, err := pgoutputColumnMap(remoteCols, localCols)
	if err != nil {
		return nil, nil, nil, err
	}
	return decodePgoutputTupleAsRowWith(nil, localIdx, claimed, remoteCols, localCols, tup)
}

// decodePgoutputTupleAsRowWith is decodePgoutputTupleAsRow over a PRE-RESOLVED
// column map (review/260831 EC-3).
func decodePgoutputTupleAsRowWith(newContext func() *Context, localIdx []int, claimed []bool, remoteCols []xlog.DecodedAttr, localCols []catalog.Column, tup []xlog.DecodedColumn) (Row, []bool, []bool, error) {
	if len(tup) != len(remoteCols) {
		return nil, nil, nil, fmt.Errorf("tuple has %d cols, R message described %d", len(tup), len(remoteCols))
	}
	row := make(Row, len(localCols))
	unchanged := make([]bool, len(localCols))
	missing := make([]bool, len(localCols))
	for i := range row {
		row[i] = NullDatum
	}
	// Subscriber-extra columns: local positions with no claiming remote
	// attribute. Stay NullDatum in the returned row; missing[j]=true so
	// applyUpdateByKey can fill from the matched existing heap row
	// (preserving the subscriber-only value across replicated UPDATEs),
	// and the INSERT path leaves them NullDatum (full DEFAULT-expression
	// evaluation is deferred to a later rung).
	for j, c := range claimed {
		if !c {
			missing[j] = true
		}
	}
	var ctx *Context
	for i, col := range tup {
		j := localIdx[i]
		local := localCols[j]
		switch col.Status {
		case 'n':
			row[j] = NullDatum
		case 't':
			d, err := parsePgoutputText(local.Type, col.Bytes)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("col %q: %w", local.Name, err)
			}
			row[j] = d
		case 'b':
			// LOGICALREP_COLUMN_BINARY: the value in the type's binary send
			// format, read with its receive function (slot_store_data).
			if ctx == nil && newContext != nil && (local.DeclaredTypeName != "" || !receivedWithoutCatalog(local.Type)) {
				ctx = newContext()
			}
			d, err := recvValue(ctx, columnDeclaredType(ctx, local), col.Bytes)
			if err != nil {
				return nil, nil, nil, err
			}
			row[j] = d
		case 'u':
			row[j] = NullDatum
			unchanged[j] = true
		default:
			return nil, nil, nil, fmt.Errorf("col %q: unknown status %q", local.Name, col.Status)
		}
	}
	return row, unchanged, missing, nil
}

// parsePgoutputText converts upstream's canonical text format
// for one column value back to a Datum. Mirrors the inverse of
// pgoDecodeValue in the encoder — same v0 type set.
func parsePgoutputText(t catalog.Type, data []byte) (Datum, error) {
	s := string(data)
	// An ARRAY column's catalog.Type names its ELEMENT type (Name "int4",
	// IsArray true); its pgoutput value is array_out's text ("{1,2,3}"),
	// which the heap encoder takes as a string. Matching on t.Name parsed
	// the whole array as one int4 and stopped the apply worker
	// (subscription/t/002_types.pl, M0149-0046g).
	if t.IsArray {
		return NewStringDatum(s), nil
	}
	switch t.Name {
	case "int4", "integer", "int":
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return Datum{}, fmt.Errorf("int4 parse %q: %w", s, err)
		}
		return Datum{Kind: KindInt, Int: v}, nil
	case "int8", "bigint":
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return Datum{}, fmt.Errorf("int8 parse %q: %w", s, err)
		}
		return Datum{Kind: KindInt, Int: v}, nil
	case "bool", "boolean":
		switch s {
		case "t", "true":
			return NewBoolDatum(true), nil
		case "f", "false":
			return NewBoolDatum(false), nil
		}
		return Datum{}, fmt.Errorf("bool parse %q", s)
	}
	// Variable-length text-like fallback — text / varchar /
	// numeric / unknown. Stored as a KindString datum which the
	// encoder roundtrips via the executor codec's varlen frame.
	return NewStringDatum(s), nil
}

// SafeRollback rolls back any in-progress txn. Idempotent.
// Driver code calls this from a defer so a Run loop that errors
// out doesn't leak an open xid.
func (w *ApplyWorker) SafeRollback() {
	w.ResetStreams()
	if w.inXact {
		w.rollbackTx()
	}
}

// IncompatibleGeneratedColumnsError is logicalrep_report_missing_or_gen_attrs'
// generated half: a replicated column that maps onto a generated column of
// the target table is refused (55000), since the subscriber computes its own
// generated values. nil when names is empty. schema "" reads as public.
func IncompatibleGeneratedColumnsError(schema, rel string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if schema == "" {
		schema = "public"
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = `"` + n + `"`
	}
	noun := "column"
	if len(names) > 1 {
		noun = "columns"
	}
	return &ExecError{Code: "55000", Message: fmt.Sprintf(
		"logical replication target relation \"%s.%s\" has incompatible generated %s: %s",
		schema, rel, noun, strings.Join(quoted, ", "))}
}

// BinaryInputUnavailable is getTypeBinaryInputInfo's check for a binary COPY
// into cols (BeginCopyFrom, copyfrom.c): a column whose type is a user base
// type without a receive function is 42883 "no binary input function
// available for type %s". goopg models a user base type as a composite
// registration with no fields; ALTER TYPE … SET (receive = …) records its
// receive function.
func BinaryInputUnavailable(cat catalog.Catalog, cols []catalog.Column, dbOid uint32) error {
	im, ok := underlyingInMemory(cat)
	if !ok {
		return nil
	}
	for _, c := range cols {
		if c.Type.IsArray {
			continue
		}
		ct := im.LookupCompositeType(c.Type.Name, dbOid)
		if ct == nil || ct.Base == nil || ct.Base.Receive != 0 {
			continue
		}
		name := ct.Name
		if schema := im.SchemaNameForOID(ct.NamespaceOID); schema != "" {
			name = schema + "." + name
		}
		return &ExecError{Code: "42883", Message: fmt.Sprintf("no binary input function available for type %s", name)}
	}
	return nil
}
