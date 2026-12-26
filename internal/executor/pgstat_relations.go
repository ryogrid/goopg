package executor

// pgstat_relations.go — cumulative per-relation (table) statistics
// (M0118-0009 `stats` spec; designs 0118-0128 rung 6, 0118-0131 rung 7).
//
// This mirrors PostgreSQL's per-relation cumulative counters (pgstat_relation.c).
// PostgreSQL splits a relation's counters into two classes:
//
//   - numscans / tuples_returned / tuples_fetched — NON-transactional. They are
//     accumulated in the backend's PgStat_TableStatus.t_counts as scans run and
//     flushed to shared memory at pgstat_report_stat regardless of whether the
//     surrounding transaction commits or aborts. goopg records these directly
//     into the backend-local `pending` counters at scan time.
//   - tuples_inserted / _updated / _deleted and the live/dead-tuple deltas —
//     TRANSACTIONAL. PostgreSQL accumulates them per (sub)transaction in
//     PgStat_TableXactStatus and only folds them into the backend-local
//     t_counts at AtEOXact_PgStat_Relations, applying different math on commit
//     vs abort (an aborted INSERT/UPDATE leaves dead tuples; an aborted DELETE
//     is a no-op on live/dead). goopg mirrors this with a third `staging` tier:
//     DML records into a per-session, per-transaction staging entry, which is
//     folded into `pending` at commit/abort. TRUNCATE (and in-transaction DROP)
//     set a truncdropped flag that, on commit, forgets all prior live/dead
//     counts. Two-phase commit moves the staged counters into a per-gid
//     `prepared` record at PREPARE; COMMIT/ROLLBACK PREPARED folds that record
//     into the *finalising* backend's pending counters (pgstat_twophase_post*).
//
// As with function stats, goopg has no separate statistics-collector process:
// a single process-global manager holds the shared (flushed) counters, each
// session accumulates pending counters that pg_stat_force_next_flush() merges
// into the shared store, and the staging tier sits in front of pending. The
// pg_stat_get_numscans / _tuples_* / _live_tuples / _dead_tuples getters read
// the shared store. Unlike the function-stats getters (which return SQL NULL
// when no stats exist), the relation-stats getters return 0 for an absent OID —
// matching PostgreSQL, where pg_stat_get_numscans of a dropped relation reads 0.

import (
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// relStatCounters holds the cumulative counters for one relation OID. It is used
// both for the per-session pending counters and the cluster-global shared store.
type relStatCounters struct {
	numScans       int64
	tuplesReturned int64 // visible tuples read by sequential scans
	tuplesInserted int64
	tuplesUpdated  int64
	tuplesDeleted  int64
	deltaLive      int64 // accumulated live-tuple delta (inserted - deleted)
	deltaDead      int64 // accumulated dead-tuple delta (updated + deleted)
	// changedTuples accumulates insert+update+delete events on commit only
	// (PgStat_Counter changed_tuples); the shared tier carries it as
	// mod_since_analyze. An aborted transaction generates no change events.
	changedTuples int64
	// insSinceVacuum / vacuumCount are meaningful only on a shared entry:
	// ins_since_vacuum is fed at flush by the pending entry's attempted
	// tuples_inserted and reset by a committed truncdrop or VACUUM;
	// vacuum_count is bumped by pgstat_report_vacuum (reportVacuum).
	insSinceVacuum int64
	vacuumCount    int64

	autovacuumCount, analyzeCount, autoanalyzeCount                    int64
	lastScan, lastVacuum, lastAutovacuum, lastAnalyze, lastAutoanalyze int64 // TimestampTz
	// in milliseconds
	totalVacuum, totalAutovacuum, totalAnalyze, totalAutoanalyze int64

	// truncDropped is meaningful only on a pending entry: a committed TRUNCATE /
	// in-transaction DROP folded into this entry forgets all prior live/dead
	// counts. It is consumed (and reset) when the pending entry is flushed into
	// the shared store, where it resets the shared live/dead totals to zero
	// before adding this cycle's deltas (pgstat_relation_flush_cb).
	truncDropped bool
}

// relXactCounters holds the transactional counters staged for one relation OID
// within a single (sub)transaction, mirroring PgStat_TableXactStatus. It is
// folded into the pending counters at end of transaction (commit or abort).
type relXactCounters struct {
	tuplesInserted int64
	tuplesUpdated  int64
	tuplesDeleted  int64
	// truncDropped records that a TRUNCATE (or in-txn DROP) happened in this
	// transaction. The pre-truncdrop counts are saved so an abort can restore
	// them (restore_truncdrop_counters): an aborted TRUNCATE must not lose the
	// counts of the rows that existed before it.
	truncDropped         bool
	insertedPreTruncDrop int64
	updatedPreTruncDrop  int64
	deletedPreTruncDrop  int64
}

// relStatKey is PgStat_HashKey for a relation. CREATE DATABASE copies the
// relations of its template with their OIDs, so the OID alone is ambiguous.
type relStatKey struct{ db, oid uint32 }

// relKey is the key of a relation of ctx's database.
func relKey(ctx *Context, oid uint32) relStatKey {
	var db uint32
	if ctx != nil {
		db = ctx.CurrentDatabaseOid
	}
	return relStatKey{catalog.NamespaceDBOid(db), oid}
}

// relationStatsManager is the process-global cumulative relation-stats store.
type relationStatsManager struct {
	mu       sync.Mutex
	shared   map[relStatKey]*relStatCounters            // flushed, cluster-global
	pending  map[uint64]map[relStatKey]*relStatCounters // per-session, not yet flushed
	staging  map[uint64]map[relStatKey]*relXactCounters // per-session current-transaction
	prepared map[string]map[relStatKey]*relXactCounters // per-gid 2PC records
}

func newRelationStatsManager() *relationStatsManager {
	return &relationStatsManager{
		shared:   make(map[relStatKey]*relStatCounters),
		pending:  make(map[uint64]map[relStatKey]*relStatCounters),
		staging:  make(map[uint64]map[relStatKey]*relXactCounters),
		prepared: make(map[string]map[relStatKey]*relXactCounters),
	}
}

var relStats = newRelationStatsManager()

// init gives the counters to the views that catalog renders.
func init() {
	catalog.IndexScanStatsFunc = func(db, oid uint32) int64 {
		c, _ := relStats.get(relStatKey{catalog.NamespaceDBOid(db), oid})
		return c.numScans
	}
	catalog.TableStatsFunc = func(db, oid uint32) catalog.TableActivity {
		c, _ := relStats.get(relStatKey{catalog.NamespaceDBOid(db), oid})
		return c.activity()
	}
}

func (c *relStatCounters) activity() catalog.TableActivity {
	return catalog.TableActivity{
		SeqScan: c.numScans, LastSeqScan: fromTimestampTz(c.lastScan), SeqTupRead: c.tuplesReturned,
		Inserted: c.tuplesInserted, Updated: c.tuplesUpdated, Deleted: c.tuplesDeleted,
		Live: c.deltaLive, Dead: c.deltaDead, ModSinceAnalyze: c.changedTuples, InsSinceVacuum: c.insSinceVacuum,
		LastVacuum: fromTimestampTz(c.lastVacuum), LastAutovacuum: fromTimestampTz(c.lastAutovacuum),
		LastAnalyze: fromTimestampTz(c.lastAnalyze), LastAutoanalyze: fromTimestampTz(c.lastAutoanalyze),
		VacuumCount: c.vacuumCount, AutovacuumCount: c.autovacuumCount,
		AnalyzeCount: c.analyzeCount, AutoanalyzeCount: c.autoanalyzeCount,
	}
}

// pendingFor returns (creating if needed) the pending counter for a session+OID.
// Caller must hold m.mu.
func (m *relationStatsManager) pendingFor(sessionID uint64, key relStatKey) *relStatCounters {
	sess := m.pending[sessionID]
	if sess == nil {
		sess = make(map[relStatKey]*relStatCounters)
		m.pending[sessionID] = sess
	}
	c := sess[key]
	if c == nil {
		c = &relStatCounters{}
		sess[key] = c
	}
	return c
}

// stagingFor returns (creating if needed) the per-transaction staging counter
// for a session+OID. Caller must hold m.mu.
func (m *relationStatsManager) stagingFor(sessionID uint64, key relStatKey) *relXactCounters {
	sess := m.staging[sessionID]
	if sess == nil {
		sess = make(map[relStatKey]*relXactCounters)
		m.staging[sessionID] = sess
	}
	c := sess[key]
	if c == nil {
		c = &relXactCounters{}
		sess[key] = c
	}
	return c
}

// peekStaging reads a session's current-transaction staging counters for one
// OID WITHOUT allocating a session or OID entry. Mirrors find_tabstat_entry,
// which is a pure lookup: reading pg_stat_get_xact_tuples_inserted for an OID
// the session never wrote in this transaction must not materialise a zeroed
// staging entry for it. M0134-0020.
func (m *relationStatsManager) peekStaging(sessionID uint64, key relStatKey) (relXactCounters, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.staging[sessionID]
	if !ok {
		return relXactCounters{}, false
	}
	c, ok := sess[key]
	if !ok {
		return relXactCounters{}, false
	}
	return *c, true
}

// recordScan records one sequential scan over a relation that read `returned`
// visible tuples. Mirrors pgstat_count_heap_scan + per-tuple
// pgstat_count_heap_getnext. Scans are NON-transactional, so this writes
// straight into the pending counters.
func (m *relationStatsManager) recordScan(sessionID uint64, key relStatKey, returned int64) {
	if key.oid == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.pendingFor(sessionID, key)
	c.numScans++
	c.tuplesReturned += returned
}

// recordInsert stages n inserted tuples for the current transaction
// (pgstat_count_heap_insert).
func (m *relationStatsManager) recordInsert(sessionID uint64, key relStatKey, n int64) {
	if key.oid == 0 || n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stagingFor(sessionID, key).tuplesInserted += n
}

// recordUpdate stages n updated tuples for the current transaction
// (pgstat_count_heap_update).
func (m *relationStatsManager) recordUpdate(sessionID uint64, key relStatKey, n int64) {
	if key.oid == 0 || n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stagingFor(sessionID, key).tuplesUpdated += n
}

// recordDelete stages n deleted tuples for the current transaction
// (pgstat_count_heap_delete).
func (m *relationStatsManager) recordDelete(sessionID uint64, key relStatKey, n int64) {
	if key.oid == 0 || n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stagingFor(sessionID, key).tuplesDeleted += n
}

// recordTruncate stages a TRUNCATE (pgstat_count_truncate): it saves the
// pre-truncate insert/update/delete counts so an abort can restore them, marks
// the staging entry truncdropped, then resets the in-transaction counters so the
// post-truncate inserts/updates are counted afresh.
func (m *relationStatsManager) recordTruncate(sessionID uint64, key relStatKey) {
	if key.oid == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	x := m.stagingFor(sessionID, key)
	saveTruncDropCounters(x)
	x.tuplesInserted = 0
	x.tuplesUpdated = 0
	x.tuplesDeleted = 0
}

// saveTruncDropCounters mirrors save_truncdrop_counters: record the current
// tuple counts as the pre-truncate/drop values so an aborting transaction can
// restore them. Only saved on the first truncate/drop in this staging entry.
func saveTruncDropCounters(x *relXactCounters) {
	if x.truncDropped {
		return
	}
	x.insertedPreTruncDrop = x.tuplesInserted
	x.updatedPreTruncDrop = x.tuplesUpdated
	x.deletedPreTruncDrop = x.tuplesDeleted
	x.truncDropped = true
}

// applyXactToPending folds a staged transaction's counters into a pending
// counter, applying PostgreSQL's commit vs abort math
// (AtEOXact_PgStat_Relations / pgstat_twophase_post{commit,abort}). Caller must
// hold m.mu.
func applyXactToPending(c *relStatCounters, x *relXactCounters, isCommit bool) {
	// On abort, restore the counts obliterated by a truncate/drop so the
	// attempted-action totals reflect the pre-truncate work.
	if !isCommit && x.truncDropped {
		x.tuplesInserted = x.insertedPreTruncDrop
		x.tuplesUpdated = x.updatedPreTruncDrop
		x.tuplesDeleted = x.deletedPreTruncDrop
	}
	// Count attempted actions regardless of commit/abort.
	c.tuplesInserted += x.tuplesInserted
	c.tuplesUpdated += x.tuplesUpdated
	c.tuplesDeleted += x.tuplesDeleted
	if isCommit {
		if x.truncDropped {
			// Forget live/dead stats seen by the backend thus far; the flag
			// rides into the shared store at flush to forget already-flushed
			// totals too.
			c.truncDropped = true
			c.deltaLive = 0
			c.deltaDead = 0
		}
		// insert adds a live tuple, delete removes one; update and delete each
		// create a dead tuple.
		c.deltaLive += x.tuplesInserted - x.tuplesDeleted
		c.deltaDead += x.tuplesUpdated + x.tuplesDeleted
		// insert, update, delete each count as one change event (feeds
		// mod_since_analyze at flush); an aborted xact generates none.
		c.changedTuples += x.tuplesInserted + x.tuplesUpdated + x.tuplesDeleted
	} else {
		// Inserted (and updated) tuples are dead; deleted tuples are unaffected
		// (the delete never happened).
		c.deltaDead += x.tuplesInserted + x.tuplesUpdated
	}
}

// commitXact folds a session's staged transaction counters into its pending
// counters using commit math, then clears the staging set. Mirrors
// AtEOXact_PgStat_Relations(commit).
func (m *relationStatsManager) commitXact(sessionID uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.foldStagingLocked(sessionID, true)
}

// abortXact folds a session's staged transaction counters into its pending
// counters using abort math, then clears the staging set. Mirrors
// AtEOXact_PgStat_Relations(abort).
func (m *relationStatsManager) abortXact(sessionID uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.foldStagingLocked(sessionID, false)
}

// foldStagingLocked folds and clears a session's staging set. Caller holds m.mu.
func (m *relationStatsManager) foldStagingLocked(sessionID uint64, isCommit bool) {
	sess := m.staging[sessionID]
	if sess == nil {
		return
	}
	for key, x := range sess {
		applyXactToPending(m.pendingFor(sessionID, key), x, isCommit)
	}
	delete(m.staging, sessionID)
}

// prepareXact moves a session's staged transaction counters into a per-gid 2PC
// record, mirroring AtPrepare_PgStat_Relations + PostPrepare_PgStat_Relations
// (the staged transactional counts are carried in the 2PC state; the backend's
// already-pending non-transactional scan counts stay and report normally). The
// session's staging is cleared.
func (m *relationStatsManager) prepareXact(sessionID uint64, gid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.staging[sessionID]
	delete(m.staging, sessionID)
	if sess == nil {
		sess = make(map[relStatKey]*relXactCounters)
	}
	m.prepared[gid] = sess
}

// finalizePrepared applies a prepared 2PC record's staged counters into the
// finalising backend's pending counters (commit or abort math) and drops the
// record. Mirrors pgstat_twophase_postcommit / pgstat_twophase_postabort, which
// load the saved counts into the *local* backend's pending stats.
func (m *relationStatsManager) finalizePrepared(gid string, sessionID uint64, isCommit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.prepared[gid]
	if !ok {
		return
	}
	delete(m.prepared, gid)
	for key, x := range rec {
		applyXactToPending(m.pendingFor(sessionID, key), x, isCommit)
	}
}

// flush merges a session's pending counters into the shared store and clears the
// pending set. Mirrors pgstat_relation_flush_cb; the `stats` spec triggers it via
// pg_stat_force_next_flush(). A truncdropped pending entry first resets the
// shared live/dead totals to zero (forgetting already-flushed counts).
func (m *relationStatsManager) flush(sessionID uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.pending[sessionID]
	if sess == nil {
		return false
	}
	now := timestampTz(time.Now())
	for key, c := range sess {
		s := m.shared[key]
		if s == nil {
			s = &relStatCounters{}
			m.shared[key] = s
		}
		s.numScans += c.numScans
		if c.numScans > 0 {
			s.lastScan = now
		}
		s.tuplesReturned += c.tuplesReturned
		s.tuplesInserted += c.tuplesInserted
		s.tuplesUpdated += c.tuplesUpdated
		s.tuplesDeleted += c.tuplesDeleted
		if c.truncDropped {
			s.deltaLive = 0
			s.deltaDead = 0
			s.insSinceVacuum = 0
		}
		s.deltaLive += c.deltaLive
		s.deltaDead += c.deltaDead
		// mod_since_analyze accumulates committed change events; ins_since_vacuum
		// accumulates attempted inserts (aborted ones count too — PG notes the
		// extra autovacuum triggers are not worth a separate field).
		s.changedTuples += c.changedTuples
		s.insSinceVacuum += c.tuplesInserted
		s.deltaLive, s.deltaDead = max(s.deltaLive, 0), max(s.deltaDead, 0)
	}
	delete(m.pending, sessionID)
	return true
}

// get returns a copy of the shared counters for an OID. The bool is false when
// no flushed stats exist; the relation getters then return 0 (not NULL).
func (m *relationStatsManager) get(key relStatKey) (relStatCounters, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.shared[key]
	if !ok {
		return relStatCounters{}, false
	}
	return *c, true
}

// dropTable removes all cumulative statistics for a relation OID — the shared
// (flushed) counters, any not-yet-flushed pending counters, and any staged or
// prepared transactional counters across every session/gid. Mirrors
// pgstat_drop_relation: after the drop the getters read 0 and a concurrent
// backend's stale counts for the OID are discarded rather than revived on a
// later flush. M0118-0009 (`stats`).
func (m *relationStatsManager) dropTable(key relStatKey) {
	if key.oid == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.shared, key)
	for _, sess := range m.pending {
		delete(sess, key)
	}
	for _, sess := range m.staging {
		delete(sess, key)
	}
	for _, rec := range m.prepared {
		delete(rec, key)
	}
}

// resetDatabase zeroes the counters of a database's relations
// (pgstat_reset_counters).
func (m *relationStatsManager) resetDatabase(db uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, c := range m.shared {
		if key.db == db {
			*c = relStatCounters{}
		}
	}
}

// dropDatabase removes all statistics of a database's relations.
func (m *relationStatsManager) dropDatabase(db uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.shared {
		if key.db == db {
			delete(m.shared, key)
		}
	}
}

func (m *relationStatsManager) sharedFor(key relStatKey) *relStatCounters {
	s := m.shared[key]
	if s == nil {
		s = &relStatCounters{}
		m.shared[key] = s
	}
	return s
}

// reportVacuum is pgstat_report_vacuum: live and dead are what the VACUUM that
// began at start left in the table.
func (m *relationStatsManager) reportVacuum(key relStatKey, live, dead int64, auto bool, start time.Time) {
	if key.oid == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sharedFor(key)
	s.deltaLive = live
	s.deltaDead = dead
	s.insSinceVacuum = 0
	now := time.Now()
	if auto {
		s.lastAutovacuum = timestampTz(now)
		s.autovacuumCount++
		s.totalAutovacuum += now.Sub(start).Milliseconds()
	} else {
		s.lastVacuum = timestampTz(now)
		s.vacuumCount++
		s.totalVacuum += now.Sub(start).Milliseconds()
	}
}

// reportAnalyze is pgstat_report_analyze. The rows that the open transaction of
// sessionID has changed are left out of live and dead: the transaction reports
// them at its end. A partitioned table has none of its own.
func (m *relationStatsManager) reportAnalyze(sessionID uint64, key relStatKey, live, dead int64, all, auto bool, start time.Time) {
	if key.oid == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if x := m.staging[sessionID][key]; x != nil {
		live -= x.tuplesInserted - x.tuplesDeleted
		dead -= x.tuplesUpdated + x.tuplesDeleted
	}
	s := m.sharedFor(key)
	s.deltaLive, s.deltaDead = max(live, 0), max(dead, 0)
	if all { // not after ANALYZE of some columns
		s.changedTuples = 0
	}
	now := time.Now()
	if auto {
		s.lastAutoanalyze = timestampTz(now)
		s.autoanalyzeCount++
		s.totalAutoanalyze += now.Sub(start).Milliseconds()
	} else {
		s.lastAnalyze = timestampTz(now)
		s.analyzeCount++
		s.totalAnalyze += now.Sub(start).Milliseconds()
	}
}

// shouldTrackCounts reports whether the calling session's track_counts GUC
// enables cumulative relation-stat collection. Default is 'on' (PG's BootVal),
// so an unset or unreadable GUC tracks. Mirrors the pgstat_track_counts guard
// around the pgstat_count_heap_* macros.
func shouldTrackCounts(ctx *Context) bool {
	if ctx == nil || ctx.GetSetting == nil {
		return true
	}
	v, ok := ctx.GetSetting("track_counts")
	if !ok {
		return true
	}
	return v != "off"
}

// inExplicitTxn reports whether the session is inside an explicit transaction
// block (BEGIN … without a terminating COMMIT/ROLLBACK). Autocommit statements
// commit immediately, so their staged transactional stats are folded into
// pending at DML time; explicit-block statements stay staged until COMMIT.
func inExplicitTxn(ctx *Context) bool {
	return ctx != nil && ctx.Session != nil && ctx.Session.InExplicitTransaction()
}

// recordRelScan is the shared seq-scan accounting helper used by seqScanOp and
// the UPDATE/DELETE scanMatching loop: it records one scan reading `returned`
// visible tuples for `oid`, gated by track_counts. A zero OID or stats-disabled
// session is a no-op.
func recordRelScan(ctx *Context, oid uint32, returned int64) {
	if oid == 0 || !shouldTrackCounts(ctx) {
		return
	}
	id := sessionStatsID(ctx)
	relStats.recordScan(id, relKey(ctx, oid), returned)
	flushWithoutSession(ctx, id)
}

// recordApplyIndexScan counts one index scan of index oid made by the
// logical replication apply worker's row lookup (RelationFindReplTupleByIndex
// → pgstat_count_index_scan). The apply worker has no client session, and PG
// reports its counters at each applied commit (pgstat_report_stat in
// apply_handle_commit_internal), so the scan goes straight to the shared
// store that pg_stat_all_indexes.idx_scan reads. M0149-0054a.
func recordApplyIndexScan(ctx *Context, oid uint32) {
	if oid == 0 || !shouldTrackCounts(ctx) {
		return
	}
	relStats.mu.Lock()
	defer relStats.mu.Unlock()
	s := relStats.sharedFor(relKey(ctx, oid))
	s.numScans++
	s.lastScan = timestampTz(time.Now())
}

// recordRelInsert / recordRelUpdate / recordRelDelete / recordRelTruncate stage
// a DML statement's transactional counts for the current transaction, gated by
// track_counts. In autocommit (no explicit transaction block) the statement
// commits immediately, so the staged counters are folded into pending right
// away — matching "applied at commit" for the simple-query path.

func recordRelInsert(ctx *Context, oid uint32, n int64) {
	if oid == 0 || n == 0 || !shouldTrackCounts(ctx) {
		return
	}
	id := sessionStatsID(ctx)
	relStats.recordInsert(id, relKey(ctx, oid), n)
	if !inExplicitTxn(ctx) {
		relStats.commitXact(id)
		flushWithoutSession(ctx, id)
	}
}

func recordRelUpdate(ctx *Context, oid uint32, n int64) {
	if oid == 0 || n == 0 || !shouldTrackCounts(ctx) {
		return
	}
	id := sessionStatsID(ctx)
	relStats.recordUpdate(id, relKey(ctx, oid), n)
	if !inExplicitTxn(ctx) {
		relStats.commitXact(id)
		flushWithoutSession(ctx, id)
	}
}

func recordRelDelete(ctx *Context, oid uint32, n int64) {
	if oid == 0 || n == 0 || !shouldTrackCounts(ctx) {
		return
	}
	id := sessionStatsID(ctx)
	relStats.recordDelete(id, relKey(ctx, oid), n)
	if !inExplicitTxn(ctx) {
		relStats.commitXact(id)
		flushWithoutSession(ctx, id)
	}
}

func recordRelTruncate(ctx *Context, oid uint32) {
	if oid == 0 || !shouldTrackCounts(ctx) {
		return
	}
	id := sessionStatsID(ctx)
	relStats.recordTruncate(id, relKey(ctx, oid))
	if !inExplicitTxn(ctx) {
		relStats.commitXact(id)
		flushWithoutSession(ctx, id)
	}
}

// CommitRelStats / AbortRelStats fold a session's staged relation-stat counters
// into its pending counters at end of an explicit transaction. Exported for the
// transaction-control operators (execCommit / execRollback). A no-op when no
// counters were staged.
func CommitRelStats(ctx *Context) { relStats.commitXact(sessionStatsID(ctx)) }
func AbortRelStats(ctx *Context)  { relStats.abortXact(sessionStatsID(ctx)) }

// PrepareRelStats moves the session's staged relation-stat counters into a
// per-gid 2PC record at PREPARE TRANSACTION (AtPrepare_PgStat_Relations). Called
// only on the detached (RC/RR) prepare path; the same-backend keep-open path
// leaves the staging in place for the finalising COMMIT/ROLLBACK to fold.
func PrepareRelStats(ctx *Context, gid string) { relStats.prepareXact(sessionStatsID(ctx), gid) }

// FinalizePreparedRelStats applies a prepared 2PC record's staged relation-stat
// counters into the finalising backend's pending counters (COMMIT/ROLLBACK
// PREPARED). The finalising backend then flushes them via its own
// pg_stat_force_next_flush(), exactly as pgstat_twophase_post{commit,abort}.
func FinalizePreparedRelStats(ctx *Context, gid string, isCommit bool) {
	relStats.finalizePrepared(gid, sessionStatsID(ctx), isCommit)
}

// tableOIDFromCatalog resolves a catalog.Table's OID, or 0 when unavailable.
func tableOIDFromCatalog(t *catalog.Table) uint32 {
	if t == nil {
		return 0
	}
	return t.OID
}

// FlushSessionStats is pgstat_shutdown_hook's flush at backend exit: a
// session's pending relation and function statistics reach the shared store
// when its connection ends, so other sessions see them (pg_stat_user_tables,
// pg_stat_have_stats). Before this goopg flushed pending stats only on
// pg_stat_force_next_flush(), and a backend that disconnected without calling
// it left the shared counters untouched (030_stats_cleanup_replica,
// M0149-0032e). dbOid is the session's database (pgstat's dboid key).
func FlushSessionStats(sessionID uint64, dbOid uint32) {
	if sessionID == 0 {
		return
	}
	funcs := funcStats.flush(sessionID)
	relStats.flush(sessionID)
	dbStats.noteFlush(dbOid, funcs)
}

// flushWithoutSession reports what a background process counted. It has no
// connection whose idle time reports it.
func flushWithoutSession(ctx *Context, id uint64) {
	if id == 0 && relStats.flush(0) {
		dbStats.noteFlush(ctx.CurrentDatabaseOid, nil)
	}
}

// StatsReporter is pgstat_report_stat of one connection: what its transactions
// counted reaches the shared entries when it waits for a command, but not each
// time.
type StatsReporter struct {
	mu           sync.Mutex
	sessionID    uint64
	dbOid        uint32
	idle, closed bool
	lastFlush    time.Time
	timer        *time.Timer
	timerSet     bool
}

// pgstat.c's PGSTAT_MIN_INTERVAL and PGSTAT_IDLE_INTERVAL. Its
// PGSTAT_MAX_INTERVAL is about entries that somebody else has locked.
const (
	statsMinInterval  = time.Second
	statsIdleInterval = 10 * time.Second
)

func NewStatsReporter(sessionID uint64, dbOid uint32) *StatsReporter {
	return &StatsReporter{sessionID: sessionID, dbOid: dbOid}
}

// Idle is for a connection that waits for a command and has no transaction.
func (r *StatsReporter) Idle() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.idle = true
	if now := time.Now(); now.Sub(r.lastFlush) > statsMinInterval {
		r.lastFlush = now
		FlushSessionStats(r.sessionID, r.dbOid)
		return
	}
	if r.timerSet {
		return
	}
	r.timerSet = true
	if r.timer == nil {
		r.timer = time.AfterFunc(statsIdleInterval, r.timeout)
	} else {
		r.timer.Reset(statsIdleInterval)
	}
}

func (r *StatsReporter) timeout() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timerSet = false
	if r.idle && !r.closed {
		r.lastFlush = time.Now()
		FlushSessionStats(r.sessionID, r.dbOid)
	}
}

// Busy is for a connection that has got a command.
func (r *StatsReporter) Busy() {
	r.mu.Lock()
	r.idle = false
	r.mu.Unlock()
}

// Close reports the rest (pgstat_shutdown_hook).
func (r *StatsReporter) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	FlushSessionStats(r.sessionID, r.dbOid)
}
