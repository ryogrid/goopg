package executor

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// DeferredFKCheck is the event of a deferred foreign key constraint, to be fired
// at COMMIT or by SET CONSTRAINTS. M0096-0011.
type DeferredFKCheck struct {
	ChildOID uint32
	FK             catalog.ForeignKey
	// row is the referencing row that was stored, in the file rel, with the key
	// vals. ref is there instead if a referenced row was updated or deleted.
	row  *fkEvent
	rel  storage.RelFileNode
	vals []Datum
	ref  *fkReference
}

// Session stores per-connection state the Transaction operator needs
// to manage BEGIN/COMMIT/ROLLBACK.
type Session interface {
	IsolationLevel() transam.IsolationLevel
	// SetIsolationLevel updates the session-default isolation level.
	// Used by BEGIN ISOLATION LEVEL and SET TRANSACTION ISOLATION LEVEL.
	SetIsolationLevel(level transam.IsolationLevel) error
	InExplicitTransaction() bool
	// TracksDDLUndo reports whether enum/composite-type DDL (CREATE TYPE ... AS
	// ENUM/composite, ALTER TYPE ... ADD VALUE/RENAME TO) should be tracked in
	// ctx.Pending* for potential undo — true both for a real explicit
	// transaction (InExplicitTransaction()) and for a message-scoped autocommit
	// session (NewAutocommitUndoSession), whose batch can still abort mid-message
	// and needs the same undo. Deliberately NOT the same as
	// InExplicitTransaction(): flipping that would also perturb ~20 unrelated
	// call sites (deferred FK/UNIQUE/EXCLUDE check timing, TRUNCATE/DROP-in-
	// savepoint snapshotting, pg_stat scoping) — root-0024 residual, M0110-0001.
	TracksDDLUndo() bool
	IsReadOnlyTxn() bool // true when the current transaction was started with READ ONLY
	SetReadOnlyTxn(v bool)
	CurrentTransaction() (transam.Transaction, transam.Snapshot, bool)
	BeginExplicitTransaction(tx transam.Transaction, snap transam.Snapshot)
	EndExplicitTransaction()
}

// DDLUndoEntry records one CREATE TABLE or CREATE INDEX performed inside
// an explicit transaction so that ROLLBACK can reverse the catalog mutation
// and remove the physical relfile (M0030-0006).
type DDLUndoEntry struct {
	Name    parser.ObjectName
	RelOID  uint32 // physical relfile OID (= table.OID or index.OID)
	IsIndex bool
	// StorageScheduled marks a relation whose storage the transaction
	// manager removes after the abort record (createdRelationStorage), so
	// ROLLBACK leaves the file alone here.
	StorageScheduled bool
}

// OnCommitAction records one CREATE TEMP TABLE ... ON COMMIT {DELETE ROWS|DROP}
// registration for the commit-time pass. Mirrors tablecmds.c OnCommitItem /
// register_on_commit_action (M0134-0072).
type OnCommitAction struct {
	RelOID uint32 // the temp relation's catalog OID
	Action string // parser.OnCommitDeleteRows or parser.OnCommitDrop
}

// BasicSession is a minimal Session implementation for the v0
// executor path.
type BasicSession struct {
	// accessedTempNamespace is xact.c's XACT_FLAGS_ACCESSEDTEMPNAMESPACE: the
	// transaction opened a temporary relation or created/dropped an object in
	// the temporary namespace. PREPARE TRANSACTION refuses such a transaction
	// (PrepareTransaction). Cleared at BeginExplicitTransaction.
	// AI-20261209-094030-008.
	accessedTempNamespace bool

	isolation           transam.IsolationLevel
	inTx                bool
	tx                  transam.Transaction
	snap                transam.Snapshot
	pendingDDL          []DDLUndoEntry             // DDL creates pending rollback
	savepointUndos      []savepointUndo            // undo for ROLLBACK TO and ROLLBACK, by savepoint depth (M0149-0006)
	undoing             bool                       // RunSavepointUndosToDepth is running
	cursorCloses        []*savepointUndo           // see RecordCursorClose (M0146-0205)
	subxactLocks        []subxactLock              // relation locks taken in subtransactions; activeMu guards it
	subxactStack        transam.SubxactStack          // savepoint stack (M0050-0004)
	currentSubXid       storage.TransactionID      // 0 = use top-level tx.XID
	subXidPending       bool                       // the innermost subtransaction has no id yet; see assignSubXids
	subxactMarks        []subxactMark              // parallel to subxactStack
	usedSubxids         bool                       // the transaction has assigned a subtransaction id
	txFailed            bool                       // in_failed_sql_transaction (25P02)
	modes               xactModes                  // characteristics of the transaction
	deferredFKChecks    []DeferredFKCheck          // INITIALLY DEFERRED FK checks (M0096-0011)
	deferredUniqChecks  []DeferredUniqueCheck      // INITIALLY DEFERRED UNIQUE/PK checks (0119-0004)
	deferredTrigEvents  []DeferredTriggerEvent     // deferred constraint trigger events (P0-E14)
	deferredExclChecks  []DeferredExclusionCheck   // INITIALLY DEFERRED EXCLUDE checks (0119-0004)
	constraintsAllMode  int8                       // SET CONSTRAINTS ALL: 0 unset, 1 DEFERRED, 2 IMMEDIATE (0119-0004)
	constraintDeferral  map[constraintKey]bool     // SET CONSTRAINTS <name>: per-constraint override (0119-0004)
	activeMu            sync.Mutex                 // guards the next two
	activeUses          [][]TableUse               // the tables of each running statement
	activeQueryTables   map[uint32]int             // tables that get rows, with the number of statements
	statsSnapshot       *funcStatSnapshot          // per-txn cumulative-stats snapshot (M0118-0009 stats_fetch_consistency)
	// implicitXact is set for the transaction of a message without BEGIN.
	implicitXact        bool
	autocommitUndoScope bool                       // see NewAutocommitUndoSession / TracksDDLUndo (root-0024 residual, M0110-0001)
	comboCIDs           transam.ComboCIDStore      // combo command ids of the transaction
	cmdCounter          CommandCounter             // per-transaction command counter (M0129-S8.3)
	onCommitActions     []OnCommitAction           // ON COMMIT {DELETE ROWS|DROP} registrations (M0134-0072)
	// createSubids and newFileSubids map a relation created / given a new
	// file (TRUNCATE) in this transaction to the subtransaction that did it:
	// rd_createSubid and rd_newRelfilelocatorSubid. 0 is the top level,
	// otherwise the Id of the savepoint entry. COPY FREEZE needs them
	// (CopyFrom). M0150-0038.
	createSubids, newFileSubids map[uint32]transam.SubTxnId
}

// NewBasicSession constructs an explicit-transaction session state
// holder with READ COMMITTED as default isolation.
func NewBasicSession() *BasicSession {
	return &BasicSession{isolation: transam.IsolationReadCommitted}
}

// NewAutocommitUndoSession constructs a message-scoped, throwaway session for
// an autocommit multi-statement batch (dispatchSimpleQueryViaExecutor), like
// NewBasicSession but with TracksDDLUndo() reporting true. inTx stays false —
// this does NOT make the session an explicit transaction, so the ~20 call
// sites gated on InExplicitTransaction() are unaffected — it only lets
// CREATE TYPE ... AS ENUM/composite and ALTER TYPE ... ADD VALUE/RENAME TO
// record into ctx.Pending* for the duration of this one Query message, so a
// LATER statement's failure in the same message can undo them (mirrors
// RecordDDLCreate's existing unconditional recording for CREATE TABLE/INDEX).
// root-0024 residual, M0110-0001.
func NewAutocommitUndoSession() *BasicSession {
	s := NewBasicSession()
	s.autocommitUndoScope = true
	return s
}

// NewImplicitSession is NewAutocommitUndoSession for a transaction whose commit runs the
// deferred constraint checks of the session.
func NewImplicitSession() *BasicSession {
	s := NewAutocommitUndoSession()
	s.implicitXact = true
	return s
}

// defersChecks reports whether ctx's transaction runs deferred constraint checks when it
// commits.
func (ctx *Context) defersChecks() bool {
	s, ok := ctx.Session.(*BasicSession)
	return ok && (s.inTx || s.implicitXact)
}

// AdoptDeferred takes over the deferred checks of the statements before a BEGIN.
func (s *BasicSession) AdoptDeferred(from *BasicSession) {
	if s == from {
		return
	}
	s.deferredFKChecks, s.deferredUniqChecks = from.deferredFKChecks, from.deferredUniqChecks
	s.deferredExclChecks, s.deferredTrigEvents = from.deferredExclChecks, from.deferredTrigEvents
	s.constraintsAllMode, s.constraintDeferral = from.constraintsAllMode, from.constraintDeferral
}

// SetIsolationLevel updates the default isolation level used by BEGIN.
func (s *BasicSession) SetIsolationLevel(level transam.IsolationLevel) error {
	switch level {
	case transam.IsolationReadCommitted, transam.IsolationRepeatableRead, transam.IsolationSerializable:
	default:
		return fmt.Errorf("executor: unsupported isolation level %v", level)
	}
	s.isolation = level
	return nil
}

func (s *BasicSession) IsolationLevel() transam.IsolationLevel { return s.isolation }

func (s *BasicSession) InExplicitTransaction() bool { return s.inTx }

func (s *BasicSession) TracksDDLUndo() bool { return s.inTx || s.autocommitUndoScope }

func (s *BasicSession) IsReadOnlyTxn() bool   { return s.modes.readOnly }
func (s *BasicSession) SetReadOnlyTxn(v bool) { s.modes.readOnly, s.modes.readOnlySet = v, true }

func (s *BasicSession) CurrentTransaction() (transam.Transaction, transam.Snapshot, bool) {
	if !s.inTx {
		return transam.Transaction{}, transam.Snapshot{}, false
	}
	return s.tx, s.snap.Clone(), true
}

func (s *BasicSession) BeginExplicitTransaction(tx transam.Transaction, snap transam.Snapshot) {
	s.tx = tx
	s.snap = snap.Clone()
	s.inTx = true
	s.modes = xactModes{}
	s.cmdCounter.Reset() // M0129-S8.3: fresh command counter per transaction
	s.comboCIDs.Reset()
	// MyXactFlags is per transaction (StartTransaction clears it); the
	// connection reuses its session across blocks.
	s.accessedTempNamespace = false
}

// CmdCounter returns a pointer to the session's per-transaction command counter
// so dispatch can seed a fresh Context with the correct prior-command state.
// M0129-S8.3.
func (s *BasicSession) CmdCounter() *CommandCounter { return &s.cmdCounter }

// CommandIDs is the state of the command ids of a transaction.
type CommandIDs struct {
	counter CommandCounter
	combo   transam.ComboCIDStore
}

// CommandIDs returns the state of the context's transaction.
func (c *Context) CommandIDs() CommandIDs {
	ids := CommandIDs{counter: c.cmdCounter}
	if c.cmdCounterExt != nil {
		ids.counter = *c.cmdCounterExt
	}
	if c.comboCIDs != nil {
		ids.combo = *c.comboCIDs
	}
	return ids
}

// SetCommandIDs lets the session's transaction go on with ids.
func (s *BasicSession) SetCommandIDs(ids CommandIDs) {
	s.cmdCounter, s.comboCIDs = ids.counter, ids.combo
}

// UseCommandIDs makes the context count with the session.
func (c *Context) UseCommandIDs(s *BasicSession) {
	c.SetCmdCounter(s.CmdCounter())
	c.SetComboCIDStore(s.ComboCIDStore())
}

// ComboCIDStore returns the combo command ids of the session's transaction.
func (s *BasicSession) ComboCIDStore() *transam.ComboCIDStore { return &s.comboCIDs }

// RelocateTransaction updates the session's cached transaction handle after the
// transaction has been moved to a dedicated proc slot (PREPARE TRANSACTION
// detach). The XID, snapshot and pending-work state are unchanged; only the
// Handle (and thus the proc slot the later COMMIT/ROLLBACK PREPARED finalises)
// differs. No-op outside an open explicit transaction. M0118-0009.
func (s *BasicSession) RelocateTransaction(tx transam.Transaction) {
	if !s.inTx {
		return
	}
	s.tx = tx
}

// OnTopLevelXIDAssigned is invoked by Context.MaterializeWriterXID
// after the top-level transaction's XID is lazily materialised
// (M0093 Design B). It keeps the session's cached tx.XID in sync
// so later savepoint AllocateSubXid calls — which consult
// EffectiveWriterXID's top-level fallback — see the real parent
// XID instead of zero. No-op when there's no open explicit
// transaction or when the cached tx.XID is already set (e.g.
// inside an active savepoint whose currentSubXid will mask the
// top-level XID anyway).
func (s *BasicSession) OnTopLevelXIDAssigned(xid storage.TransactionID) {
	if !s.inTx {
		return
	}
	if s.tx.XID == storage.InvalidTransactionID {
		s.tx.XID = xid
	}
}

// RegisterOnCommitAction records the (relation, action) pair for the next
// transaction commit. Only DELETE ROWS / DROP are ever registered — PRESERVE
// ROWS and the no-clause default are collapsed to parser.OnCommitNone ("") in
// the parser and never reach here. Mirrors register_on_commit_action,
// tablecmds.c:19261. M0134-0072.
func (s *BasicSession) RegisterOnCommitAction(relOID uint32, action string) {
	s.onCommitActions = append(s.onCommitActions, OnCommitAction{RelOID: relOID, Action: action})
}

// RemoveOnCommitAction drops a relation's ON COMMIT entry. Called when the temp
// relation itself is dropped so a dropped table's entry stops firing at the
// next commit. Mirrors remove_on_commit_action, which heap_drop_with_catalog
// invokes (tablecmds.c:19297, catalog/heap.c:1902). M0134-0072.
func (s *BasicSession) RemoveOnCommitAction(relOID uint32) {
	for i := range s.onCommitActions {
		if s.onCommitActions[i].RelOID == relOID {
			s.onCommitActions = append(s.onCommitActions[:i], s.onCommitActions[i+1:]...)
			return
		}
	}
}

// SetOnCommitActions replaces the session's ON COMMIT registration list.
// Used by the dispatch layer to seed a message-scoped session from the
// connection's persisted list (connTx.OnCommitActions), so an autocommit
// CREATE TEMP TABLE ... ON COMMIT registration survives into the next
// message's explicit COMMIT — PG's on_commits lives in backend-local
// CacheMemoryContext (tablecmds.c register_on_commit_action), session-scoped
// across transactions. M0134-0072.
func (s *BasicSession) SetOnCommitActions(actions []OnCommitAction) {
	s.onCommitActions = actions
}

// OnCommitActions returns the current ON COMMIT registration list. The commit
// pass iterates it; PG's PreCommit_on_commit_actions reads the same per-session
// state. Entries persist across commits (a DELETE ROWS table fires at every
// commit until dropped); a ROLLBACK deliberately leaves the list untouched —
// AtAbort has no ON-COMMIT pass, and a stale entry for a table undone by
// ROLLBACK is harmless because OIDs are monotonic and the pass skips missing
// relations. M0134-0072.
func (s *BasicSession) OnCommitActions() []OnCommitAction {
	return s.onCommitActions
}

func (s *BasicSession) EndExplicitTransaction() {
	s.tx = transam.Transaction{}
	s.snap = transam.Snapshot{}
	s.inTx = false
	s.modes = xactModes{}
	s.pendingDDL = nil
	s.createSubids, s.newFileSubids = nil, nil
	s.savepointUndos = nil
	s.cursorCloses = nil
	s.subxactLocks = nil
	s.subxactStack = transam.SubxactStack{}
	s.currentSubXid = 0
	s.usedSubxids = false
	s.subXidPending = false
	s.subxactMarks = nil
	s.txFailed = false
	s.deferredFKChecks = nil
	s.deferredUniqChecks = nil
	s.deferredExclChecks = nil
	s.deferredTrigEvents = nil
	// SET CONSTRAINTS settings last only for the current transaction (PG
	// AfterTriggerEndXact resets the deferral state at every txn boundary). 0119-0004.
	s.constraintsAllMode = 0
	s.constraintDeferral = nil
	s.activeQueryTables, s.activeUses = nil, nil
	// Discard the per-transaction cumulative-stats snapshot — PG's AtEOXact_PgStat
	// drops the stats snapshot at every transaction boundary so the next
	// transaction reads live values again. M0118-0009 (stats_fetch_consistency).
	s.statsSnapshot = nil
	s.cmdCounter.Reset() // M0129-S8.3: reset command counter at transaction boundary
	s.comboCIDs.Reset()
}

// ensureStatsSnapshot returns the session's per-transaction cumulative-stats
// snapshot, allocating it on first use. Used by fetchFuncStat to honour
// stats_fetch_consistency = 'cache'/'snapshot'. M0118-0009.
func (s *BasicSession) ensureStatsSnapshot() *funcStatSnapshot {
	if s.statsSnapshot == nil {
		s.statsSnapshot = &funcStatSnapshot{perObject: make(map[uint32]cachedFuncStat)}
	}
	return s.statsSnapshot
}

// ClearStatsSnapshot discards the per-transaction cumulative-stats snapshot,
// forcing the next stat read to consult live shared values. Invoked by
// pg_stat_clear_snapshot(). M0118-0009.
func (s *BasicSession) ClearStatsSnapshot() { s.statsSnapshot = nil }

// AddDeferredFKCheck queues an event of a foreign key constraint. M0096-0011.
func (s *BasicSession) AddDeferredFKCheck(check DeferredFKCheck) {
	s.deferredFKChecks = append(s.deferredFKChecks, check)
}

// TakeDeferredFKChecks returns and clears the queued deferred FK checks.
// Called by execCommit before issuing TxnMgr.Commit. M0096-0011.
func (s *BasicSession) TakeDeferredFKChecks() []DeferredFKCheck {
	out := s.deferredFKChecks
	s.deferredFKChecks = nil
	return out
}

// SetConstraintsAll records `SET CONSTRAINTS ALL { DEFERRED | IMMEDIATE }` for
// the current transaction. ALL supersedes any prior per-constraint overrides.
// 0119-0004.
func (s *BasicSession) SetConstraintsAll(deferred bool) {
	if deferred {
		s.constraintsAllMode = 1
	} else {
		s.constraintsAllMode = 2
	}
	s.constraintDeferral = nil
}

// SetConstraintsNamed records `SET CONSTRAINTS name [, ...] { DEFERRED |
// IMMEDIATE }` for the constraints found (findDeferrable). It overrides the ALL
// mode for them.
func (s *BasicSession) SetConstraintsNamed(found map[constraintKey]bool, deferred bool) {
	if s.constraintDeferral == nil {
		s.constraintDeferral = make(map[constraintKey]bool)
	}
	for k := range found {
		s.constraintDeferral[k] = deferred
	}
}

// constraintDeferred resolves whether the check of a DEFERRABLE constraint is
// deferred to COMMIT: SET CONSTRAINTS for the constraint wins over that for ALL,
// which wins over the declared INITIALLY mode. As AfterTriggerSetState it is the
// same for FOREIGN KEY, UNIQUE, EXCLUDE and constraint triggers. 0119-0004.
func (s *BasicSession) constraintDeferred(table uint32, name string, initiallyDeferred bool) bool {
	if v, ok := s.constraintDeferral[constraintKey{table, name}]; ok {
		return v
	}
	switch s.constraintsAllMode {
	case 1:
		return true
	case 2:
		return false
	}
	return initiallyDeferred
}

// ConstraintsOverrideActive reports whether a SET CONSTRAINTS override is in
// effect for the current transaction (ALL mode set or any per-name override).
// The simple-query COMMIT path uses this to decide whether to run the deferred
// FK checks it would otherwise leave to the (bypassed) executor commit path:
// commit-time enforcement is activated for SET CONSTRAINTS-controlled
// deferrals, while a plain INITIALLY DEFERRED constraint keeps its existing
// behaviour (whose concurrent/partitioned-parent snapshot semantics —
// fk-snapshot — are a separate, pre-existing gap). 0119-0004.
func (s *BasicSession) ConstraintsOverrideActive() bool {
	return s.constraintsAllMode != 0 || len(s.constraintDeferral) > 0
}

// DeferredUniqueCheck records one UNIQUE / PRIMARY KEY constraint violation to
// be re-verified at COMMIT time (a DEFERRABLE constraint deferred by INITIALLY
// DEFERRED or by an in-effect SET CONSTRAINTS … DEFERRED). The encoded btree
// Key identifies the candidate key whose uniqueness must hold once the
// transaction's final row state is visible; Detail is the pre-rendered "Key
// (...)=(...) already exists." text for the 23505 raised at COMMIT. 0119-0004.
type DeferredUniqueCheck struct {
	TableOID  uint32
	IndexName string // == the UNIQUE/PK constraint name (SET CONSTRAINTS match key)
	Key       []byte
	// NNDKeyCols, when non-nil, marks a NULLS NOT DISTINCT check whose candidate
	// has one or more NULL key columns: such a row has no btree Key (Key is nil),
	// so the COMMIT recheck is a heap scan over the recorded NULL pattern instead
	// of a btree RangeScan. nil for an ordinary (btree-keyed) deferred check.
	// Design 0119-0004-deferred-unique-nnd.
	NNDKeyCols []DeferredNNDKeyCol
	Detail     string
	// DeferToCommit is true when this check must wait until COMMIT (the
	// constraint is INITIALLY DEFERRED, or SET CONSTRAINTS … DEFERRED is in
	// effect for it); false means it is only deferred to the END of the
	// statement that queued it (the common DEFERRABLE-without-INITIALLY-DEFERRED
	// case, and any index made partial-checked while SET CONSTRAINTS …
	// IMMEDIATE is in effect). Resolved once at queue time by
	// uniqueCheckDeferToCommit. b4-s1-stmt-end-unique.
	DeferToCommit bool
}

// DeferredNNDKeyCol is one index key column's candidate value, captured at DML
// time so a NULLS NOT DISTINCT deferred check can re-scan the heap at COMMIT
// without holding live catalog/Row pointers across statements. Null records that
// the candidate was NULL for this column; Key is the column's encoded btree key
// when non-NULL (nil when Null). 0119-0004-deferred-unique-nnd.
type DeferredNNDKeyCol struct {
	ColName string
	Null    bool
	Key     []byte
}

// AddDeferredUniqueCheck queues a UNIQUE/PK constraint key to be re-verified at
// COMMIT time. Deduplicates on (IndexName, Key, NNDKeyCols): one re-probe per
// distinct candidate suffices — two distinct NULL patterns on the same NND index
// (e.g. (null,1) and (null,2)) queue separately. 0119-0004.
func (s *BasicSession) AddDeferredUniqueCheck(check DeferredUniqueCheck) {
	for _, existing := range s.deferredUniqChecks {
		if existing.IndexName == check.IndexName && bytes.Equal(existing.Key, check.Key) &&
			sameNNDKeyCols(existing.NNDKeyCols, check.NNDKeyCols) {
			return
		}
	}
	s.deferredUniqChecks = append(s.deferredUniqChecks, check)
}

// sameNNDKeyCols reports whether two NND candidate NULL-pattern descriptors are
// identical (same columns, NULL flags, and encoded non-NULL key bytes). Used to
// dedup deferred NND unique checks. 0119-0004-deferred-unique-nnd.
func sameNNDKeyCols(a, b []DeferredNNDKeyCol) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ColName != b[i].ColName || a[i].Null != b[i].Null || !bytes.Equal(a[i].Key, b[i].Key) {
			return false
		}
	}
	return true
}

// TakeDeferredUniqueChecks returns and clears the queued deferred UNIQUE/PK
// checks. Called before TxnMgr.Commit on both commit paths. 0119-0004.
func (s *BasicSession) TakeDeferredUniqueChecks() []DeferredUniqueCheck {
	out := s.deferredUniqChecks
	s.deferredUniqChecks = nil
	return out
}

// TakeDeferredUniqueChecksStmtEnd removes and returns every queued deferred
// UNIQUE/PK check that is NOT currently deferred to COMMIT (DeferToCommit ==
// false) — the end-of-statement tier. Checks whose DeferToCommit is true stay
// queued for COMMIT (TakeDeferredUniqueChecks / TakeDeferredUniqueChecksMatching).
// Called once per top-level statement by RunStmtEndDeferredUniqueChecks.
// b4-s1-stmt-end-unique.
func (s *BasicSession) TakeDeferredUniqueChecksStmtEnd() []DeferredUniqueCheck {
	if len(s.deferredUniqChecks) == 0 {
		return nil
	}
	var taken, kept []DeferredUniqueCheck
	for _, c := range s.deferredUniqChecks {
		if c.DeferToCommit {
			kept = append(kept, c)
		} else {
			taken = append(taken, c)
		}
	}
	s.deferredUniqChecks = kept
	return taken
}

// TakeDeferredUniqueChecksMatching removes and returns the queued deferred
// UNIQUE/PK checks made immediate by a `SET CONSTRAINTS … IMMEDIATE`, mirroring
// TakeDeferredFKChecksMatching. The rest stay queued for COMMIT. 0119-0004.
func (s *BasicSession) TakeDeferredUniqueChecksMatching(all bool, found map[constraintKey]bool) []DeferredUniqueCheck {
	if all {
		out := s.deferredUniqChecks
		s.deferredUniqChecks = nil
		return out
	}
	var taken, kept []DeferredUniqueCheck
	for _, c := range s.deferredUniqChecks {
		if found[constraintKey{c.TableOID, c.IndexName}] {
			taken = append(taken, c)
		} else {
			kept = append(kept, c)
		}
	}
	s.deferredUniqChecks = kept
	return taken
}

// DeferredExclusionCheck records one EXCLUDE constraint candidate to be
// re-verified at COMMIT time (a DEFERRABLE constraint deferred by INITIALLY
// DEFERRED or by an in-effect SET CONSTRAINTS … DEFERRED). For a `WITH =`
// (btree) exclusion the encoded Key identifies the candidate key; for a
// `USING gist … WITH &&` overlap exclusion BoxStr holds the candidate box text.
// Detail is the pre-rendered "Key (...)=(...) conflicts with existing key
// (...)=(...)." text for the 23P01 raised at COMMIT (built at recheck time for
// the &&/overlap case, where the conflicting box is only known then). 0119-0004.
type DeferredExclusionCheck struct {
	TableOID    uint32
	IndexName   string // == the EXCLUDE constraint name (SET CONSTRAINTS match key)
	ExclusionOp string // "=" (btree) or "&&" (gist overlap)
	Key         []byte // encoded btree key for ExclusionOp == "="
	BoxStr      string // candidate box text for ExclusionOp == "&&"
	Detail      string
}

// AddDeferredExclusionCheck queues an EXCLUDE constraint candidate to be
// re-verified at COMMIT time. Deduplicates on (IndexName, Key, BoxStr): one
// re-probe per distinct candidate suffices. 0119-0004.
func (s *BasicSession) AddDeferredExclusionCheck(check DeferredExclusionCheck) {
	for _, existing := range s.deferredExclChecks {
		if existing.TableOID == check.TableOID && existing.IndexName == check.IndexName &&
			bytes.Equal(existing.Key, check.Key) && existing.BoxStr == check.BoxStr {
			return
		}
	}
	s.deferredExclChecks = append(s.deferredExclChecks, check)
}

// TakeDeferredExclusionChecks returns and clears the queued deferred EXCLUDE
// checks. Called before TxnMgr.Commit on both commit paths. 0119-0004.
func (s *BasicSession) TakeDeferredExclusionChecks() []DeferredExclusionCheck {
	out := s.deferredExclChecks
	s.deferredExclChecks = nil
	return out
}

// TakeDeferredExclusionChecksMatching removes and returns the queued deferred
// EXCLUDE checks made immediate by a `SET CONSTRAINTS … IMMEDIATE`, mirroring
// TakeDeferredUniqueChecksMatching. The rest stay queued for COMMIT. 0119-0004.
func (s *BasicSession) TakeDeferredExclusionChecksMatching(all bool, found map[constraintKey]bool) []DeferredExclusionCheck {
	if all {
		out := s.deferredExclChecks
		s.deferredExclChecks = nil
		return out
	}
	var taken, kept []DeferredExclusionCheck
	for _, c := range s.deferredExclChecks {
		if found[constraintKey{c.TableOID, c.IndexName}] {
			taken = append(taken, c)
		} else {
			kept = append(kept, c)
		}
	}
	s.deferredExclChecks = kept
	return taken
}

// TakeDeferredFKChecksMatching removes and returns the queued deferred FK
// checks affected by a `SET CONSTRAINTS … IMMEDIATE` so they can be run now.
// When all is true every queued check is taken; otherwise only those whose FK
// constraint is in found. The rest stay queued for COMMIT. 0119-0004.
func (s *BasicSession) TakeDeferredFKChecksMatching(all bool, found map[constraintKey]bool) []DeferredFKCheck {
	if all {
		out := s.deferredFKChecks
		s.deferredFKChecks = nil
		return out
	}
	var taken, kept []DeferredFKCheck
	for _, c := range s.deferredFKChecks {
		if found[constraintKey{c.ChildOID, c.FK.Name}] {
			taken = append(taken, c)
		} else {
			kept = append(kept, c)
		}
	}
	s.deferredFKChecks = kept
	return taken
}

// EffectiveWriterXID returns the XID to stamp on new heap tuples.
// Inside an open savepoint this is the sub-transaction's XID; otherwise
// it is the top-level transaction XID. A subtransaction gets its XID from
// MaterializeWriterXID; before that, this is its nearest ancestor's.
func (s *BasicSession) EffectiveWriterXID() storage.TransactionID {
	if s.currentSubXid != 0 {
		return s.currentSubXid
	}
	return s.tx.XID
}

// PushSavepoint records a new savepoint on the stack with the given
// sub-transaction XID. The sub-XID is stamped on subsequent heap mutations.
// Without a name it is an internal subtransaction, which no savepoint command
// finds; it takes its XID when it first writes.
func (s *BasicSession) PushSavepoint(name string, snap transam.Snapshot, subXid storage.TransactionID) {
	entry := s.subxactStack.Push(name, snap)
	entry.SubXid = subXid
	s.subxactMarks = append(s.subxactMarks, s.markSubxact())
	s.resetCurrentSubXid()
}

// assignSubXids gives every open subtransaction an XID, the outer ones first
// (AssignTransactionId). top is the transaction's own.
func (s *BasicSession) assignSubXids(mgr *transam.Manager, top storage.TransactionID) error {
	for _, e := range s.subxactStack.All() {
		if e.SubXid != storage.InvalidTransactionID {
			continue
		}
		xid, err := mgr.AllocateSubXid(top)
		if err != nil {
			return err
		}
		e.SubXid = xid
	}
	s.resetCurrentSubXid()
	return nil
}

// subxactMark is what a subtransaction's abort puts back of the session's
// deferred checks and SET CONSTRAINTS state (AfterTriggerEndSubXact).
type subxactMark struct {
	fkChecks   []DeferredFKCheck
	uniqChecks []DeferredUniqueCheck
	exclChecks []DeferredExclusionCheck
	trigEvents []DeferredTriggerEvent
	allMode    int8
	deferral   map[constraintKey]bool
	// readOnly comes back at the end of the subtransaction, also at a commit
	// (prevXactReadOnly).
	readOnly, readOnlySet bool
}

func (s *BasicSession) markSubxact() subxactMark {
	// Without spare capacity: what is appended to a list now stays out of the mark.
	return subxactMark{
		fkChecks:   slices.Clip(s.deferredFKChecks),
		uniqChecks: slices.Clip(s.deferredUniqChecks),
		exclChecks: slices.Clip(s.deferredExclChecks),
		trigEvents: slices.Clip(s.deferredTrigEvents),
		allMode:    s.constraintsAllMode,
		deferral:   maps.Clone(s.constraintDeferral),

		readOnly: s.modes.readOnly, readOnlySet: s.modes.readOnlySet,
	}
}

// abortSubxactsFrom marks the subtransactions from stack index idx up as
// aborted, takes them off the stack and returns them.
func (s *BasicSession) abortSubxactsFrom(idx int) []*transam.SubTransactionState {
	s.endNewRelSubids(idx, false)
	aborted := s.subxactStack.AbortFrom(idx)
	m := s.subxactMarks[idx]
	s.subxactMarks = s.subxactMarks[:idx]
	s.modes.readOnly, s.modes.readOnlySet = m.readOnly, m.readOnlySet
	s.deferredFKChecks, s.deferredUniqChecks = m.fkChecks, m.uniqChecks
	s.deferredExclChecks, s.deferredTrigEvents = m.exclChecks, m.trigEvents
	s.constraintsAllMode, s.constraintDeferral = m.allMode, m.deferral
	s.resetCurrentSubXid()
	return aborted
}

// FindSavepoint returns the stack index of the innermost savepoint called
// name, or an error as from ReleaseSavepoint.
func (s *BasicSession) FindSavepoint(name string) (int, error) {
	idx, _ := s.subxactStack.Find(name)
	if idx < 0 {
		return 0, fmt.Errorf("savepoint %q does not exist", name)
	}
	return idx, nil
}

// releaseSubxactsFrom marks the subtransactions from stack index idx up as
// committed and removes them from the stack. What is recorded by savepoint
// depth moves to the parent's: a released subtransaction's changes belong to
// it, so only a rollback of an enclosing savepoint (or ROLLBACK) undoes them —
// not that of a later sibling savepoint at the same depth. M0149-0105.
func (s *BasicSession) releaseSubxactsFrom(idx int) {
	s.endNewRelSubids(idx, true)
	s.subxactStack.ReleaseFrom(idx)
	s.modes.readOnly, s.modes.readOnlySet = s.subxactMarks[idx].readOnly, s.subxactMarks[idx].readOnlySet
	s.subxactMarks = s.subxactMarks[:idx]
	depth := s.SavepointDepth()
	for i := range s.savepointUndos {
		s.savepointUndos[i].depth = min(s.savepointUndos[i].depth, depth)
	}
	for i := range s.cursorCloses {
		s.cursorCloses[i].depth = min(s.cursorCloses[i].depth, depth)
	}
	s.activeMu.Lock()
	for i := range s.subxactLocks {
		s.subxactLocks[i].depth = min(s.subxactLocks[i].depth, depth)
	}
	s.activeMu.Unlock()
	s.resetCurrentSubXid()
}

// resetCurrentSubXid makes the innermost open subtransaction the writer.
func (s *BasicSession) resetCurrentSubXid() {
	s.currentSubXid, s.subXidPending = 0, false
	for e := s.subxactStack.Top(); e != nil; e = e.Parent {
		if e.SubXid != storage.InvalidTransactionID {
			s.currentSubXid, s.usedSubxids = e.SubXid, true
			return
		}
		s.subXidPending = true
	}
}

// IsTransactionFailed reports whether the transaction has an unresolved
// error that prevents non-rollback statements (SQLSTATE 25P02).
func (s *BasicSession) IsTransactionFailed() bool { return s.txFailed }

// SetTransactionFailed marks the transaction as failed.
func (s *BasicSession) SetTransactionFailed() { s.txFailed = true }

// RecordDDLCreate records a CREATE TABLE or CREATE INDEX for potential
// rollback. Called by DDL operators after catalog.CreateTable /
// catalog.CreateIndex succeed. Recorded unconditionally: besides an explicit
// BEGIN block, a *BasicSession is also wired message-scoped for an autocommit
// simple-query batch (dispatchSimpleQueryViaExecutor) so that a LATER
// statement's failure in the SAME multi-statement message can still undo an
// earlier CREATE via ProcessRollbackUndos — that batch runs under one
// implicit mvcc transaction, so it is not actually durable until every
// statement in the message succeeds (M0110-0001 DU-002 slice 444 deferral,
// 2026-07-04). A session that never aborts simply never drains this list.
func (s *BasicSession) RecordDDLCreate(e DDLUndoEntry) {
	s.pendingDDL = append(s.pendingDDL, e)
	if !e.IsIndex && e.RelOID != 0 {
		s.createSubids = setSubid(s.createSubids, e.RelOID, s.currentSubTxnID())
	}
}

// currentSubTxnID is GetCurrentSubTransactionId: the Id of the innermost open
// savepoint entry, or 0 at the top level.
func (s *BasicSession) currentSubTxnID() transam.SubTxnId {
	if e := s.subxactStack.Top(); e != nil {
		return e.Id
	}
	return 0
}

func setSubid(m map[uint32]transam.SubTxnId, rel uint32, id transam.SubTxnId) map[uint32]transam.SubTxnId {
	if m == nil {
		m = map[uint32]transam.SubTxnId{}
	}
	m[rel] = id
	return m
}

// RecordNewRelfilenode notes that TRUNCATE gave relOID a new file in the
// current subtransaction (RelationSetNewRelfilenumber sets
// rd_newRelfilelocatorSubid).
func (s *BasicSession) RecordNewRelfilenode(relOID uint32) {
	if relOID != 0 {
		s.newFileSubids = setSubid(s.newFileSubids, relOID, s.currentSubTxnID())
	}
}

// NewInCurrentSubxact is COPY FREEZE's test rd_createSubid ==
// GetCurrentSubTransactionId() || rd_newRelfilelocatorSubid == the same.
func (s *BasicSession) NewInCurrentSubxact(relOID uint32) bool {
	cur := s.currentSubTxnID()
	c, okc := s.createSubids[relOID]
	n, okn := s.newFileSubids[relOID]
	return (okc && c == cur) || (okn && n == cur)
}

// endNewRelSubids is AtEOSubXact_cleanup for the subtransactions from stack
// index idx up: a commit hands their records to the parent, an abort drops
// them (the creation is undone; the new file is given up, while a creation by
// an outer level stays).
func (s *BasicSession) endNewRelSubids(idx int, committed bool) {
	all := s.subxactStack.All()
	if idx < 0 || idx >= len(all) {
		return
	}
	first := all[idx].Id
	parent := transam.SubTxnId(0)
	if idx > 0 {
		parent = all[idx-1].Id
	}
	for _, m := range []map[uint32]transam.SubTxnId{s.createSubids, s.newFileSubids} {
		for rel, id := range m {
			if id < first {
				continue
			}
			if committed {
				m[rel] = parent
			} else {
				delete(m, rel)
			}
		}
	}
}

// TakePendingDDLCreates drains and returns the pending DDL undo list.
// Called by execRollback to obtain the list of creates that need undoing.
func (s *BasicSession) TakePendingDDLCreates() []DDLUndoEntry {
	p := append([]DDLUndoEntry(nil), s.pendingDDL...)
	s.pendingDDL = nil
	return p
}

// SavepointDepth returns the current number of active savepoint stack entries.
func (s *BasicSession) SavepointDepth() int {
	return s.subxactStack.Len()
}

// savepointUndo is a change ROLLBACK TO the savepoint level it was made at
// (or a full ROLLBACK) must reverse.
type savepointUndo struct {
	depth int
	fn    func()
}

// RecordSavepointUndo queues fn to run when the change it reverses is rolled
// back: by ROLLBACK TO any savepoint at or above the current depth, or by
// ROLLBACK. RELEASE keeps it, so an enclosing savepoint's rollback still runs
// it, as a released subtransaction's changes belong to its parent.
// M0149-0006.
func (s *BasicSession) RecordSavepointUndo(fn func()) {
	if s.undoing {
		return // an undo changing the catalog through a recording handle
	}
	s.savepointUndos = append(s.savepointUndos, savepointUndo{depth: s.SavepointDepth(), fn: fn})
}

// AdoptCatalogUndos moves prior's undos to s at the current depth: the
// statements of a message before its BEGIN belong to the block it opens
// (xact.c BeginTransactionBlock, TBLOCK_IMPLICIT_INPROGRESS).
func (s *BasicSession) AdoptCatalogUndos(prior *BasicSession) {
	if prior == s {
		return
	}
	for _, u := range prior.savepointUndos {
		s.RecordSavepointUndo(u.fn)
	}
	prior.savepointUndos = nil
}

// subxactLock is a relation lock that the transaction did not have before the
// subtransaction at savepoint depth depth.
type subxactLock struct {
	depth int
	tag   lmgr.LockTag
	mode  lmgr.Mode
}

func (s *BasicSession) recordSubxactLock(tag lmgr.LockTag, mode lmgr.Mode) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	s.subxactLocks = append(s.subxactLocks, subxactLock{s.SavepointDepth(), tag, mode})
}

// releaseSubxactLocks releases the relation locks taken at savepoint depth depth
// or deeper (ResourceOwnerRelease of an aborted subtransaction).
func (s *BasicSession) releaseSubxactLocks(ctx *Context, depth int) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	s.subxactLocks = slices.DeleteFunc(s.subxactLocks, func(l subxactLock) bool {
		if l.depth < depth || ctx.TxnFastLocks == nil {
			return false
		}
		ctx.TxnFastLocks.ReleaseLock(ctx.TxnLockBackendID, l.tag, l.mode)
		return true
	})
}

// RecordCursorClose queues fn, which closes a cursor declared in the current
// (sub)transaction, for when that is rolled back. forget is to be called when the
// cursor has been closed before. M0146-0205.
func (s *BasicSession) RecordCursorClose(fn func()) (forget func()) {
	c := &savepointUndo{depth: s.SavepointDepth(), fn: fn}
	s.cursorCloses = append(s.cursorCloses, c)
	return func() {
		for i := len(s.cursorCloses) - 1; i >= 0; i-- {
			if s.cursorCloses[i] == c {
				s.cursorCloses = slices.Delete(s.cursorCloses, i, i+1)
				return
			}
		}
	}
}

// runCursorClosesToDepth closes the cursors declared at savepoint depth >=
// depth. It comes first of all undo steps, as AtAbort_Portals and
// AtSubAbort_Portals do: an open cursor pins a page of the relation it reads,
// and the undo of a TRUNCATE could not discard that page.
func (s *BasicSession) runCursorClosesToDepth(depth int) {
	var keep []*savepointUndo
	closes := s.cursorCloses
	s.cursorCloses = nil // the functions forget theirs
	for _, c := range closes {
		if c.depth >= depth {
			c.fn()
		} else {
			keep = append(keep, c)
		}
	}
	s.cursorCloses = keep
}

// CloseCursorsOfLevel closes the cursors created at nest level level or deeper.
func (s *BasicSession) CloseCursorsOfLevel(level int) { s.runCursorClosesToDepth(level - 1) }

// RunSavepointUndosToDepth runs, newest first, the undos recorded at
// savepoint depth >= depth (ROLLBACK TO), or all of them for depth 0
// (ROLLBACK), and forgets them. It reports whether there were any.
func (s *BasicSession) RunSavepointUndosToDepth(depth int) bool {
	var keep []savepointUndo
	var run []savepointUndo
	for _, u := range s.savepointUndos {
		if u.depth >= depth {
			run = append(run, u)
		} else {
			keep = append(keep, u)
		}
	}
	s.savepointUndos = keep
	s.undoing = true
	defer func() { s.undoing = false }()
	for i := len(run) - 1; i >= 0; i-- {
		run[i].fn()
	}
	if len(run) > 0 {
		catalogGeneration.Add(1)
	}
	return len(run) > 0
}

// MarkTableActive counts a statement that writes to the table, for checkTableNotInUse;
// HoldTables does it for the tables of a plan. A parallel worker can run a statement of a function, too.
func (s *BasicSession) MarkTableActive(oid uint32) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeQueryTables == nil {
		s.activeQueryTables = make(map[uint32]int)
	}
	s.activeQueryTables[oid]++
}

// UnmarkTableActive takes back one MarkTableActive.
func (s *BasicSession) UnmarkTableActive(oid uint32) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if n := s.activeQueryTables[oid]; n > 1 {
		s.activeQueryTables[oid] = n - 1
	} else {
		delete(s.activeQueryTables, oid)
	}
}

// triggerPendingOn is AfterTriggerPendingOnRel: a deferred trigger or check of a
// foreign key waits for a row of the table. The queues of the unique and exclusion
// constraints do not count: PG's have only the rows that may be duplicates.
func (s *BasicSession) triggerPendingOn(oid uint32) bool {
	return slices.ContainsFunc(s.deferredFKChecks, func(c DeferredFKCheck) bool {
		if c.ref != nil {
			return c.ref.row.OID == oid
		}
		return c.row.stored.OID == oid // the partition, not the owner of the key
	}) || slices.ContainsFunc(s.deferredTrigEvents, func(e DeferredTriggerEvent) bool { return e.TableOID == oid })
}

// uses reports whether a running statement of this session uses the table as u says.
func (s *BasicSession) uses(u TableUse) bool {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return s.activeQueryTables[u.OID] > 0 || slices.ContainsFunc(s.activeUses, func(uses []TableUse) bool {
		return slices.ContainsFunc(uses, func(x TableUse) bool { return x.OID == u.OID && (x.Write || !u.Write) })
	})
}

// MarkAccessedTempNamespace records that the transaction operated on a
// temporary object (namespace.c AccessTempTableNamespace, relation.c
// relation_open of a temp relation, lockcmds.c, dropcmds.c).
func (s *BasicSession) MarkAccessedTempNamespace() {
	if s != nil {
		s.accessedTempNamespace = true
	}
}

// AccessedTempNamespace reports whether MarkAccessedTempNamespace was called
// in this transaction.
func (s *BasicSession) AccessedTempNamespace() bool {
	return s != nil && s.accessedTempNamespace
}

// MarkSessionAccessedTempNamespace marks ctx's session, when it tracks the
// flag (a transaction block's BasicSession; autocommit statements have
// nothing to prepare).
func MarkSessionAccessedTempNamespace(ctx *Context) {
	if ctx == nil {
		return
	}
	if m, ok := ctx.Session.(interface{ MarkAccessedTempNamespace() }); ok {
		m.MarkAccessedTempNamespace()
	}
}
