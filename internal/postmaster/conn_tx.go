package postmaster

// conn_tx.go — per-connection explicit transaction state (M0096-0005).
//
// goopg's dispatch creates a new TxnMgr transaction for every statement
// (auto-commit). This file adds the per-connection state needed to
// maintain an *explicit* transaction across multiple statements when the
// client issues BEGIN … COMMIT.
//
// When the client sends BEGIN the dispatch starts a real TxnMgr
// transaction and stores it here instead of immediately committing.
// Subsequent statements from the same connection reuse that transaction
// until COMMIT or ROLLBACK ends it.
//
// This is the minimum required for the isolation-test suite: each spec
// session issues `BEGIN ISOLATION LEVEL …` in its setup block, and the
// test steps run INSERT / UPDATE / SELECT within that open transaction.
// The blocking semantics (INSERT … ON CONFLICT DO NOTHING waiting for a
// concurrent uncommitted insert) only work when the inserting transaction
// is still open at the time the second session tries the same key.

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
)

// cursorEntry holds the state of an open SQL cursor. M0097-0042.
// DECLARE opens the plan (openCursor); each FETCH pulls the rows it
// needs into Rows and advances/retreats Pos.
// Pos is the *next* row index for a forward fetch; ranges [0, pulled()].
type cursorEntry struct {
	SQL          string         // the query string with the DECLARE
	Rows         *executor.RowStore // rows pulled so far, without the first that dropPassed gave back
	Schema       optimizer.Schema // output schema from the first execution
	Pos          int            // current position: 0 = before first row, len(Rows) = past last
	// AtEnd is portal->atEnd: behind the last row, where Pos is the number of
	// rows, as it is on the last row.
	AtEnd bool
	// again opens the plan a second time, with the snapshot of the DECLARE; nil
	// if that could return other rows. keep is set once the cursor has gone back.
	again func() error
	keep  bool
	// tables says which table rows a row was made of, for WHERE CURRENT OF.
	tables *executor.CursorTables
	// uses has the OIDs of the tables that the plan opens.
	uses []executor.TableUse
	// portal is the cursor's open plan while it still has rows to give
	// (nil once exhausted, closed, or for a cursor materialised eagerly).
	// FETCH pulls from it on demand (fillCursor). M0149-0031b.
	portal *cursorPortal
	// options has either CursorScroll or CursorNoScroll once the plan is open.
	options  parser.CursorOptions
	declared time.Time
	// failed: a FETCH had an error, and there can be no other (PORTAL_FAILED).
	failed bool
	// held marks a cursor its creating transaction has committed (portal
	// createSubid == InvalidSubTransactionId): it holds all its rows and no
	// later transaction end touches it.
	held bool
	// pinned: a loop of PL/pgSQL reads it.
	pinned bool
	// whole: the first FETCH runs the plan to its end (FillPortalStore).
	whole bool
	// closed: the cursor is gone, for the protocol portal that has it.
	closed bool
	// forget drops what closes the cursor on ROLLBACK TO; may be nil.
	forget func()
}

// connTxState is the per-connection explicit-transaction holder.
// Zero value means "no explicit transaction active" (auto-commit mode).
type connTxState struct {
	plans executor.SessionPlans

	// finishesPrepared: COMMIT PREPARED or ROLLBACK PREPARED is ending the
	// transaction.
	finishesPrepared bool

	started time.Time // the start of the open block, for now()
	mu     sync.Mutex
	active bool
	failed bool // 25P02: in_failed_sql_transaction
	// preparedGid is the global transaction identifier set by
	// `PREPARE TRANSACTION 'gid'`. While non-empty the connection's active
	// transaction is "prepared": its writes, locks and SSI predicate-lock
	// state persist (the transaction is kept open) until a matching
	// `COMMIT PREPARED 'gid'` / `ROLLBACK PREPARED 'gid'` finalises it via the
	// canonical commit/rollback path. Same-backend only — cross-backend commit
	// of a prepared xact and the pg_prepared_xacts view are deferred.
	// M0118-0009 (prepared-transactions).
	preparedGid string
	// isPrepared marks a prepared transaction: an empty gid ('') is a valid
	// one, so preparedGid alone cannot say. M0149-0068a.
	isPrepared bool
	tx         transam.Transaction
	sess       *executor.BasicSession // session state, non-nil when active
	// SessCtx is the per-connection session-level mctx (M0107-0001).
	// Wired by serveConn after creating the session context; stmt-level
	// contexts are acquired as children in dispatchSimpleQueryViaExecutor.
	SessCtx *mmgr.Context
	// ProcNum is the backend's slot index in the Manager's ProcArray.
	// Assigned once at connection start in serveConn; used to pass an
	// explicit procNum to Manager.Begin on every statement.
	ProcNum int32
	// DBName is the database this connection is bound to (from the startup
	// packet). Assigned once at connection start; used to scope per-database
	// catalogs such as pg_extension. M0110-0003 (AC-002 gap #7c).
	DBName string
	// OnCommitActions carries the session's ON COMMIT {DELETE ROWS|DROP}
	// registrations across messages. Autocommit CREATE TEMP TABLE ... ON
	// COMMIT ... runs in a message-scoped throwaway session (dispatch.go
	// seeds connTx.Session()==nil with NewAutocommitUndoSession), so without
	// this write-back a DELETE ROWS registration made outside an explicit
	// transaction would vanish before the next message's explicit COMMIT —
	// PG keeps on_commits in backend-local CacheMemoryContext (tablecmds.c
	// register_on_commit_action), session-scoped, surviving autocommit
	// commits. Written back by writeBackConnTxState + dispatch.go's
	// per-statement write-back; seeded into each ectx's Session at setup.
	// M0134-0072.
	OnCommitActions []executor.OnCommitAction
	// Cursors holds open SQL cursors declared by DECLARE ... CURSOR FOR select.
	// Key = cursor name (case-insensitive), value = cursor state.
	// M0097-0042: cursor entries track materialized rows and position for
	// FETCH FORWARD/BACKWARD support.
	Cursors map[string]*cursorEntry
	// unnamedPortals counts the cursors that got a name (unnamed_portal_count).
	unnamedPortals int
	// SeqCurrVals holds per-sequence last nextval values for currval().
	// Session-scoped: persists across statements and transactions. M0097-0042.
	SeqCurrVals map[string]int64
	// SeqLastVal / SeqLastSet track the most recent nextval across all sequences
	// (for lastval()). SeqLastName is the name of the sequence that produced it
	// (to detect if that sequence was dropped). Session-scoped. M0097-0042.
	SeqLastVal  int64
	SeqLastSet  bool
	SeqLastName string
	// UncommittedEnums is that of the statements' contexts, for the open block.
	UncommittedEnums *executor.UncommittedEnums
	// NonSuperuserRole is the effective role's name when that role is not a
	// superuser, else empty; every privilege check keys on it. Derived from
	// LoginUser / SessionUser / ActiveRole by Server.nonSuperuserRole at
	// login, at each SET / RESET, and before each client message.
	// M0146-0162.
	NonSuperuserRole string
	// SetRoleIsActive mirrors PostgreSQL's SetRoleIsActive (miscinit.c):
	// true while a SET ROLE (as opposed to SET SESSION AUTHORIZATION) is in
	// effect. current_user/current_role read NonSuperuserRole only while
	// this is true; otherwise they fall back to SessionUser. SET SESSION
	// AUTHORIZATION always clears it (PG parity: "SET SESSION AUTHORIZATION
	// implies SET ROLE NONE"). M0134-0009.
	SetRoleIsActive bool
	// ActiveRole is the SET ROLE target while SetRoleIsActive. Kept apart
	// from NonSuperuserRole, which is empty for a superuser target.
	// M0146-0162.
	ActiveRole string
	// LoginUser is the authenticated login role for this connection (the
	// StartupMessage "user" value), captured once at connection start and
	// never mutated thereafter. RESET SESSION AUTHORIZATION / SET SESSION
	// AUTHORIZATION DEFAULT restore SessionUser to this value. M0134-0009.
	LoginUser string
	// SessionUser is the current session_user identity (PostgreSQL's
	// GetSessionUserId(), miscinit.c). It starts equal to LoginUser and is
	// updated only by SET/RESET SESSION AUTHORIZATION — SET ROLE never
	// touches it. M0134-0009.
	SessionUser string
	// roleOIDs are the roles by the names this session took them on under, as of
	// catalog version rolesVersion: the names are what the fields here and their
	// snapshots hold, and another session can rename the role (followRenames).
	roleOIDs     map[string]uint32
	rolesVersion uint64
	// LocalRolePriorValue, when non-nil, is the NonSuperuserRole value
	// captured just before the first SET LOCAL ROLE / SET LOCAL SESSION
	// AUTHORIZATION within the current explicit transaction. End() restores
	// it at COMMIT or ROLLBACK and clears the pointer, mirroring
	// PostgreSQL's GUC_ACTION_LOCAL stack (guc.c) at the same flat,
	// non-nested fidelity config.SessionRegistry's local layer already
	// provides for ordinary GUCs (see SessionRegistry.EndTransaction).
	// Populated via SnapshotLocalRoleIfNeeded. M0119-0004.
	LocalRolePriorValue *string
	// LocalSessionUserPriorValue / LocalSetRoleIsActivePriorValue are
	// SessionUser's and SetRoleIsActive's LocalRolePriorValue siblings:
	// captured by the same first-SET-LOCAL-wins snapshot in
	// SnapshotLocalRoleIfNeeded and restored alongside LocalRolePriorValue
	// in End(). Without these, `BEGIN; SET LOCAL SESSION AUTHORIZATION
	// alice; COMMIT;` left SessionUser="alice" leaked past COMMIT for the
	// rest of the connection even though NonSuperuserRole correctly
	// reverted (M0134-0009 round-2 review, R1/R11).
	LocalSessionUserPriorValue     *string
	LocalSetRoleIsActivePriorValue *bool
	LocalActiveRolePriorValue      *string
	// txRolePrior is the (NonSuperuserRole, SessionUser, SetRoleIsActive)
	// triple captured before the FIRST role change of any kind — SET or SET
	// LOCAL, ROLE or SESSION AUTHORIZATION — inside the current explicit
	// transaction. PostgreSQL's GUC stack (guc.c AtEOXact_GUC) reverts every
	// setting made inside an aborted transaction, session-level SETs
	// included, so a ROLLBACK restores this snapshot; a COMMIT discards it.
	// M0148-0001j3 (regress create_operator: `BEGIN; SET ROLE r; …;
	// ROLLBACK;` left r active for the next block).
	txRolePrior *roleSnapshot
	// AdvisoryID is the stable per-connection advisory-lock owner identity (the
	// SessionRegistry). It is assigned once at connection start in
	// runPostStartupLoop and matches advisorySessionIDFromContext's preferred
	// identity, so transaction-end and connection-teardown release the same
	// advisory locks that pg_advisory_*lock() acquired — regardless of whether
	// the lock was taken in autocommit or inside an explicit transaction.
	// M0118-0003.
	AdvisoryID any
	// LockBackendID is a stable lock-manager backend identity for the
	// whole connection (distinct from the per-statement BackendID minted
	// in dispatch.go) that backs transaction-scoped LOCK TABLE heavyweight
	// locks. A LOCK acquired in one statement survives the per-statement
	// ReleaseAll and is dropped only here in End() (via
	// executor.ReleaseTableLocks) on COMMIT/ROLLBACK. Assigned once at
	// connection start in runPostStartupLoop. M0118-0003 (lock-nowait).
	LockBackendID lmgr.BackendID

	// StmtFastLocks and TxnFastLocks are the connection's fast-path lock slots,
	// for a statement outside a transaction block and for a block.
	StmtFastLocks, TxnFastLocks *lmgr.FastPathLocks
	// BackendPID is this connection's backend PID (the value in BackendKeyData /
	// pg_backend_pid). Stamped once at connection start; used as the source PID
	// of NOTIFY deliveries (the int32 of the 'A' NotificationResponse).
	// M0118-0009 (async-notify).
	BackendPID uint32
	// NotifySession is the stable per-connection identity used as the
	// LISTEN/NOTIFY hub key (same SessionRegistry as AdvisoryID, typed for
	// direct hub calls). M0118-0009.
	NotifySession *misc.SessionRegistry
	// pendingNotify is the savepoint-aware stack of NOTIFY messages emitted by
	// the current transaction. PostgreSQL makes notifications visible only when
	// the notifying transaction commits, so they are published to the hub at
	// COMMIT and discarded at ROLLBACK. Each entry is one (sub)transaction
	// level, mirroring async.c's per-subtransaction pendingNotifies list:
	// pendingNotify[0] is the transaction top level, and a subtransaction
	// pushes a new level. ROLLBACK TO SAVEPOINT discards the notifications
	// queued since that savepoint; RELEASE SAVEPOINT merges them into the
	// enclosing level. Notifications are deduplicated by (channel,payload)
	// across ALL active levels, the way async.c collapses duplicate
	// same-transaction notifications. M0118-0009.
	pendingNotify []notifyLevel
	// abortXact ends the transaction an error is about to be reported for: the
	// open one of a client outside a transaction block, or a block whose COMMIT
	// or PREPARE failed. Nil otherwise: an error inside a block only marks it
	// failed.
	abortXact func()
	// XactCallbacks is the session's RegisterXactCallback list. Nil on the
	// parked state of a prepared transaction, which no longer belongs to a
	// session: COMMIT PREPARED raises nothing for it.
	XactCallbacks *executor.XactCallbacks
	// Modules is what loadable modules keep for the session, such as
	// postgres_fdw its connections. Nil like XactCallbacks.
	Modules *executor.SessionModules
	// abortsOnError is set once the connection's writer aborts the current
	// transaction after each ErrorResponse (installXactHooks).
	abortsOnError bool
}

// notifyLevel holds one (sub)transaction level's buffered notifications.
// role is the role state at the start of a subtransaction (unset for the
// transaction top level). M0118-0009 (async-notify).
type notifyLevel struct {
	role    roleSnapshot
	notifs  []Notification
	listens []listenAction
}

// listenAction is a LISTEN, UNLISTEN or, without a channel, UNLISTEN *, which the
// commit carries out.
type listenAction struct {
	channel  string
	unlisten bool
}

func (c *connTxState) bufferListen(a listenAction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pendingNotify) == 0 {
		c.pendingNotify = append(c.pendingNotify, notifyLevel{})
	}
	top := &c.pendingNotify[len(c.pendingNotify)-1]
	top.listens = append(top.listens, a)
}

// usedNotify reports whether the transaction has executed LISTEN, UNLISTEN or NOTIFY.
func (c *connTxState) usedNotify() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.pendingNotify, func(l notifyLevel) bool { return len(l.notifs)+len(l.listens) > 0 })
}

// bufferNotify queues one NOTIFY for publication at the current transaction's
// commit, collapsing an exact (channel,payload) duplicate already buffered at
// any active level of this transaction (PostgreSQL's async.c de-duplicates
// identical notifications emitted within one transaction, across
// subtransaction levels). The notification is appended to the current
// (innermost) level so a later ROLLBACK TO SAVEPOINT can discard it.
// M0118-0009.
func (c *connTxState) bufferNotify(channel, payload string, srcPID uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, lvl := range c.pendingNotify {
		for _, n := range lvl.notifs {
			if n.Channel == channel && n.Payload == payload {
				return
			}
		}
	}
	if len(c.pendingNotify) == 0 {
		c.pendingNotify = append(c.pendingNotify, notifyLevel{})
	}
	top := len(c.pendingNotify) - 1
	c.pendingNotify[top].notifs = append(c.pendingNotify[top].notifs,
		Notification{PID: srcPID, Channel: channel, Payload: payload})
}

// beginSubxact opens the connection's level of a subtransaction, which isolates
// the notifications queued in it and remembers the role it starts with.
func (c *connTxState) beginSubxact() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pendingNotify) == 0 {
		c.pendingNotify = append(c.pendingNotify, notifyLevel{})
	}
	c.pendingNotify = append(c.pendingNotify, notifyLevel{role: c.role()})
}

// endSubxacts closes the levels of the subtransactions above depth. A committed
// one leaves its notifications to its parent (AtSubCommit_Notify); an aborted
// one drops them (AtSubAbort_Notify), and SET ROLE and SET SESSION
// AUTHORIZATION in it are undone. It reports whether the role changed.
func (c *connTxState) endSubxacts(depth int, committed bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pendingNotify) <= depth+1 {
		return false
	}
	ending := c.pendingNotify[depth+1:]
	c.pendingNotify = c.pendingNotify[:depth+1]
	if committed {
		for _, lvl := range ending {
			c.pendingNotify[depth].notifs = append(c.pendingNotify[depth].notifs, lvl.notifs...)
			c.pendingNotify[depth].listens = append(c.pendingNotify[depth].listens, lvl.listens...)
		}
		return false
	}
	if c.role() == ending[0].role {
		return false
	}
	c.setRole(ending[0].role)
	return true
}

// takePendingNotify flattens every level into a single FIFO slice and clears
// the buffer (called at COMMIT to publish; discards otherwise). M0118-0009.
func (c *connTxState) takePendingNotify() (out []Notification, listens []listenAction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, lvl := range c.pendingNotify {
		out, listens = append(out, lvl.notifs...), append(listens, lvl.listens...)
	}
	c.pendingNotify = nil
	return out, listens
}

// Begin marks an explicit transaction as active. tx is the TxnMgr
// transaction that was just started; sess is the session state object
// that tracks isolation level, savepoints, etc.
// Fail marks the current explicit transaction as failed (25P02). Subsequent
// statements are rejected until COMMIT or ROLLBACK clears the state.
func (c *connTxState) Fail() {
	c.mu.Lock()
	c.failed = true
	// Mirror PostgreSQL's AbortTransaction: when a statement errors at the top
	// level of a transaction (no open savepoint/subtransaction), the aborted
	// transaction's heavyweight LOCK TABLE / DDL / DML table locks are released
	// immediately — pg_locks shows none held — rather than lingering until the
	// explicit ROLLBACK. A concurrent session's conflicting DDL/DML therefore
	// proceeds without waiting for the aborted transaction to be rolled back
	// (alter-table-3 isolation spec, M0118-0008). When a savepoint is open the
	// error aborts only the current subtransaction, whose locks transfer to the
	// parent (PostgreSQL retains them across ROLLBACK TO SAVEPOINT), so we keep
	// them and let End() release them on the eventual COMMIT/ROLLBACK. The
	// release is idempotent: End() releases again under the same identity.
	if c.sess != nil && c.sess.SavepointDepth() == 0 {
		c.releaseTableLocks()
	}
	c.mu.Unlock()
}

// ReleasePinnedSnapshotOnFail clears the transaction-pinned (RR/SSI) snapshot
// marker after a top-level statement error, mirroring PostgreSQL's
// AbortTransaction dropping the transaction snapshot at abort. Gated on
// SavepointDepth()==0 exactly like Fail()'s lock release: when a savepoint is
// open the error aborts only the subtransaction and ROLLBACK TO SAVEPOINT
// resumes the SAME transaction snapshot, so it must be retained. Lets a
// concurrent DETACH PARTITION CONCURRENTLY waiting on this session's snapshot
// unblock as soon as the session errors, before its explicit ROLLBACK/COMMIT.
// Design 0118-0063 (M0118-0008 detach-partition-concurrently-4).
func (c *connTxState) ReleasePinnedSnapshotOnFail(mgr *transam.Manager) {
	if mgr == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil && c.sess.SavepointDepth() == 0 {
		mgr.ReleasePinnedSnapshot(c.tx.Handle)
	}
}

// AbortInPlaceOnFail releases this transaction's XID for the purpose of
// WaitForXID / IsXIDActive the moment a top-level statement is aborted as a
// deadlock victim, WITHOUT clearing its proc-array slot. This mirrors
// PostgreSQL's AbortTransaction releasing the transaction's XID at the abort, so
// a concurrent session blocked on this transaction's catalog-tuple xmax (the
// intra-grant-inplace pg_class in-place wait) unblocks at the abort rather than
// at the eventual explicit ROLLBACK. The slot stays open so the subsequent
// COMMIT/ROLLBACK on this block still finalises it through the canonical path —
// the victim is write-less (its statement errored before writing), so there is
// nothing to make visible or roll back.
//
// Gated on SavepointDepth()==0 exactly like Fail()/ReleasePinnedSnapshotOnFail:
// when a savepoint is open the error aborts only the subtransaction and ROLLBACK
// TO SAVEPOINT resumes the same top-level XID, which must therefore stay active.
// Used only when the executor flagged the statement as a deadlock victim
// (Context.DeadlockVictim), so the blast radius is confined to the pg_class
// in-place deadlock path. Design 0118-0115 (intra-grant-inplace perm 8).
func (c *connTxState) AbortInPlaceOnFail(mgr *transam.Manager) {
	if mgr == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess == nil || c.sess.SavepointDepth() != 0 {
		return
	}
	tx := c.tx
	if curTx, _, ok := c.sess.CurrentTransaction(); ok {
		tx = curTx
	}
	mgr.ReleaseXIDWaiters(tx.XID)
}

// ClearFailed clears the failed transaction state.  Used after ROLLBACK TO
// SAVEPOINT restores the transaction to a pre-error state.
func (c *connTxState) ClearFailed() {
	c.mu.Lock()
	c.failed = false
	c.mu.Unlock()
}

// IsFailed reports whether the transaction is in the failed state (25P02).
func (c *connTxState) IsFailed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

func (c *connTxState) Begin(tx transam.Transaction) {
	c.mu.Lock()
	c.active = true
	c.failed = false
	c.tx = tx
	if c.sess == nil {
		c.sess = executor.NewBasicSession()
	}
	// Mark the session as being in an explicit transaction block so
	// nested BEGIN is treated as a warning and operators that require
	// a session block can verify it.
	c.sess.BeginExplicitTransaction(tx, transam.Snapshot{})
	c.mu.Unlock()
}

// SnapshotLocalRoleIfNeeded captures NonSuperuserRole's (and its
// M0134-0009 siblings SessionUser/SetRoleIsActive's) current value the
// first time a SET LOCAL ROLE / SET LOCAL SESSION AUTHORIZATION occurs
// within the active explicit transaction, so End() can restore them at
// COMMIT or ROLLBACK. A no-op when local is false, no explicit transaction
// is active, or a snapshot was already taken this transaction (only the
// pre-transaction value — captured by the FIRST local change — is ever
// restored, matching PostgreSQL's stack-based revert: later SET/SET LOCAL
// calls in the same transaction do not move the restore target). SET LOCAL
// outside a transaction block behaves like a plain SET for the rest of the
// current auto-commit statement (nothing to revert to), matching upstream
// and config.SessionRegistry.Set's identical comment for ordinary GUCs.
// All three fields snapshot/restore together — SET LOCAL SESSION
// AUTHORIZATION touches SessionUser and NonSuperuserRole together (and
// clears SetRoleIsActive); SET LOCAL ROLE touches NonSuperuserRole and
// SetRoleIsActive together — so partial revert would desync the
// EffectiveUserName() invariant (see its doc comment).
func (c *connTxState) SnapshotLocalRoleIfNeeded(local bool) {
	c.snapshotTxRoleIfNeeded()
	if !local || !c.active || c.LocalRolePriorValue != nil {
		return
	}
	prior := c.NonSuperuserRole
	c.LocalRolePriorValue = &prior
	priorSessionUser := c.SessionUser
	c.LocalSessionUserPriorValue = &priorSessionUser
	priorSetRoleIsActive := c.SetRoleIsActive
	c.LocalSetRoleIsActivePriorValue = &priorSetRoleIsActive
	priorActiveRole := c.ActiveRole
	c.LocalActiveRolePriorValue = &priorActiveRole
}

// roleSnapshot is the role state a transaction-level revert restores.
type roleSnapshot struct {
	nonSuperuserRole string
	sessionUser      string
	setRoleIsActive  bool
	activeRole       string
}

// snapshotTxRoleIfNeeded captures the pre-transaction role state before the
// first role change inside an explicit transaction (see txRolePrior).
func (c *connTxState) snapshotTxRoleIfNeeded() {
	if !c.active || c.txRolePrior != nil {
		return
	}
	prior := c.role()
	c.txRolePrior = &prior
}

func (c *connTxState) role() roleSnapshot {
	return roleSnapshot{c.NonSuperuserRole, c.SessionUser, c.SetRoleIsActive, c.ActiveRole}
}

func (c *connTxState) setRole(r roleSnapshot) {
	c.NonSuperuserRole, c.SessionUser = r.nonSuperuserRole, r.sessionUser
	c.SetRoleIsActive, c.ActiveRole = r.setRoleIsActive, r.activeRole
}

// RestoreTxRoleForRollback reverts every role change made inside the
// aborting transaction (AtEOXact_GUC with isCommit=false), superseding the
// SET LOCAL snapshot End() would otherwise restore. Call before End() on
// ROLLBACK paths.
func (c *connTxState) RestoreTxRoleForRollback() {
	if c.txRolePrior == nil {
		return
	}
	c.setRole(*c.txRolePrior)
	c.txRolePrior = nil
	c.LocalRolePriorValue = nil
	c.LocalSessionUserPriorValue = nil
	c.LocalSetRoleIsActivePriorValue = nil
	c.LocalActiveRolePriorValue = nil
}

// wireStatus computes the ReadyForQuery transaction-status byte for this
// connection, mirroring PostgreSQL's TransactionBlockStatusCode()
// (src/backend/access/transam/xact.c):
//
//	'I' — idle, no transaction block open
//	'T' — a transaction block is open and valid
//	'E' — a transaction block is open but aborted (25P02)
//
// afterError is set by the ErrorResponse path. goopg's dispatch loop calls
// Fail() only AFTER the error has been written (dispatch.go, errQueryErrorSent),
// while upstream aborts the transaction before emitting 'Z'; reporting 'E' for
// an explicit block that is erroring right now restores upstream's ordering
// without moving the Fail() call.
//
// A prepared transaction reports 'I': PREPARE TRANSACTION ends the client's
// transaction block even though goopg keeps the underlying transaction open
// until COMMIT/ROLLBACK PREPARED.
func (c *connTxState) wireStatus(afterError bool) libpq.TransactionStatus {
	if c == nil {
		return libpq.TxStatusIdle
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active || c.isPrepared {
		return libpq.TxStatusIdle
	}
	if c.failed || afterError {
		return libpq.TxStatusInFailedTransaction
	}
	return libpq.TxStatusInTransaction
}

// InExplicit reports whether an explicit transaction is currently active.
func (c *connTxState) InExplicit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

// Tx returns the active explicit TxnMgr transaction. When an XID was
// materialised during the transaction (e.g. by a write), the session's
// up-to-date Transaction (with the assigned XID) is returned so that
// subsequent statements in the same session correctly self-see their
// own writes (M0100-0002).
func (c *connTxState) Tx() transam.Transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil {
		if tx, _, ok := c.sess.CurrentTransaction(); ok {
			return tx
		}
	}
	return c.tx
}

// Session returns the BasicSession associated with the active explicit
// transaction. Returns nil when no explicit transaction is active.
//
// c.sess is allocated lazily by Begin() and, once allocated, is never reset
// to nil by End() (only c.active flips back to false) — it is reused as the
// backing session object for this connection's NEXT explicit transaction.
// Session() must therefore gate on c.active, not on c.sess != nil: returning
// the stale (but no-longer-current) session while no explicit transaction is
// active would hand dispatch.go's message-scoped autocommit wiring
// (dispatch.go's connTx.Session()-check at ectx construction) a
// long-lived object instead of a fresh, message-scoped throwaway one. A
// successful standalone autocommit CREATE TABLE would then leave its
// RecordDDLCreate entry sitting in that reused session's pendingDDL list —
// nothing drains it on success — where a LATER, wholly unrelated aborting
// autocommit batch on the SAME connection would find it and incorrectly roll
// it back too via ProcessRollbackUndos (root-0024 follow-up, 2026-07-04:
// found while investigating the enum/composite-creation-tracking residual).
func (c *connTxState) Session() *executor.BasicSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active {
		return nil
	}
	return c.sess
}

// End clears the explicit transaction state. Should be called after
// TxnMgr.Commit() or TxnMgr.Rollback().
func (c *connTxState) End() {
	c.dropPortals() // none left after a commit (preCommitPortals)
	c.mu.Lock()
	if c.sess != nil {
		// Release xact-scoped advisory locks under the stable per-connection
		// identity (AdvisoryID = SessionRegistry), which is what acquired them —
		// NOT c.sess (the BasicSession), which is no longer the advisory owner.
		// Falls back to c.sess for callers that never set AdvisoryID (unit tests).
		// M0118-0003.
		advID := c.AdvisoryID
		if advID == nil {
			advID = c.sess
		}
		executor.ReleaseAdvisoryTransactionLocks(advID)
		executor.ReleaseRelationLocks(c.sess)
		// Drop transaction-scoped LOCK TABLE heavyweight locks held under the
		// stable per-connection backend identity. Per-statement locks use a
		// different (per-Query) BackendID and are released in dispatch.go;
		// these survive until end-of-transaction. M0118-0003 (lock-nowait).
		c.releaseTableLocks()
		c.sess.EndExplicitTransaction()
	}
	c.active = false
	c.failed = false
	c.preparedGid, c.isPrepared = "", false
	c.tx = transam.Transaction{}
	c.UncommittedEnums = nil
	// Restore a pending SET LOCAL ROLE / SET LOCAL SESSION AUTHORIZATION to
	// its pre-transaction value on both COMMIT and ROLLBACK — see
	// SnapshotLocalRoleIfNeeded. Mirrors UncommittedEnums et al.: cleared
	// unconditionally here (not only via EndLocalTransaction) so a stale
	// snapshot can never leak into the connection's next transaction even on
	// paths that skip EndLocalTransaction (e.g. connection teardown).
	if c.LocalRolePriorValue != nil {
		c.NonSuperuserRole = *c.LocalRolePriorValue
		c.LocalRolePriorValue = nil
	}
	if c.LocalSessionUserPriorValue != nil {
		c.SessionUser = *c.LocalSessionUserPriorValue
		c.LocalSessionUserPriorValue = nil
	}
	if c.LocalSetRoleIsActivePriorValue != nil {
		c.SetRoleIsActive = *c.LocalSetRoleIsActivePriorValue
		c.LocalSetRoleIsActivePriorValue = nil
	}
	if c.LocalActiveRolePriorValue != nil {
		c.ActiveRole = *c.LocalActiveRolePriorValue
		c.LocalActiveRolePriorValue = nil
	}
	c.txRolePrior = nil // COMMIT keeps session-level role changes
	// Discard any NOTIFYs not yet published. On COMMIT the publish happens
	// before End() is called; reaching here with a non-empty buffer means
	// ROLLBACK (or commit-cleanup after publish), where the notifications must
	// not be delivered. M0118-0009.
	c.pendingNotify = nil
	c.mu.Unlock()
}

// MarkPrepared records the two-phase-commit gid on the active transaction. The
// transaction is kept open so its writes, locks and SSI state persist until a
// matching COMMIT/ROLLBACK PREPARED finalises it. M0118-0009.
func (c *connTxState) MarkPrepared(gid string) {
	c.mu.Lock()
	c.preparedGid, c.isPrepared = gid, true
	c.mu.Unlock()
}

// HasPrepared reports whether the connection holds a prepared transaction.
func (c *connTxState) HasPrepared() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isPrepared
}

// PreparedGid returns the gid of the active prepared transaction, or "" when the
// connection has no prepared transaction. M0118-0009.
func (c *connTxState) PreparedGid() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.preparedGid
}

// ClearPrepared drops the prepared marker without ending the transaction. Called
// just before the canonical COMMIT/ROLLBACK path finalises the prepared xact.
// M0118-0009.
func (c *connTxState) ClearPrepared() {
	c.mu.Lock()
	c.preparedGid, c.isPrepared = "", false
	c.mu.Unlock()
}

// DetachPrepared moves this connection's active transaction into a standalone
// connTxState (for parking in the server's prepared-xact registry) and resets
// the live connection to a free auto-commit state — preserving the
// per-connection identities (ProcNum, lock/advisory backend identities, backend
// PID, NOTIFY session) so the connection can run further transactions while the
// prepared one awaits COMMIT/ROLLBACK PREPARED. newTx is the transaction after
// it has been relocated to its dedicated proc slot. The parked session, its
// deferred DROP FUNCTION drops, buffered NOTIFYs and pending enum DDL all travel
// with the returned holder so the later finalisation reuses the canonical
// commit/rollback path. M0118-0009 (stats — cross-backend two-phase commit).
//
// Note: the parked holder shares the originating connection's lock/advisory
// backend identities, so xact-scoped heavyweight/advisory locks held by the
// prepared transaction are released under the same identity the live connection
// keeps using. The isolation specs that exercise cross-backend 2PC hold no such
// locks across the PREPARE..finalise window, so this is sound for them; full
// dummy-PGPROC lock hand-off is deferred.
func (c *connTxState) DetachPrepared(gid string, newTx transam.Transaction) *connTxState {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := &connTxState{
		active:                   true,
		failed:                   c.failed,
		preparedGid:              gid,
		isPrepared:               true,
		tx:                       newTx,
		sess:                     c.sess,
		ProcNum:                  c.ProcNum,
		DBName:                   c.DBName,
		LockBackendID:            c.LockBackendID,
		AdvisoryID:               c.AdvisoryID,
		BackendPID:               c.BackendPID,
		NotifySession:            c.NotifySession,
		UncommittedEnums:         c.UncommittedEnums,
		pendingNotify:            c.pendingNotify,
	}
	// Reset the live connection to free/auto-commit, keeping the per-connection
	// identities (left untouched above).
	c.active = false
	c.failed = false
	c.preparedGid, c.isPrepared = "", false
	c.tx = transam.Transaction{}
	c.sess = nil
	c.UncommittedEnums = nil
	c.pendingNotify = nil
	return p
}

type preparedStatementDef struct {
	stmt       parser.Stmt
	sql        string   // original PREPARE … AS … text for pg_prepared_statements
	paramTypes []string // declared parameter types from PREPARE (…); nil = no declaration
	// declared is the same list for the planner.
	declared    []catalog.Type
	resultTypes []string // inferred output column types; nil = unknown
	// resultNames holds the output column names captured at PREPARE time,
	// parallel to resultTypes. Used by EXECUTE to detect a result-type change
	// (e.g. an intervening ALTER TABLE ADD COLUMN on a `SELECT *` source) the
	// same way PostgreSQL's RevalidateCachedQuery compares
	// PlanCacheComputeResultDesc(tlist) against plansource->resultDesc via
	// equalRowTypes (postgres/src/backend/utils/cache/plancache.c:858).
	// M0134-0054 bucket 5.
	resultNames []string
	// literals is the TimeZone and DateStyle in force at PREPARE, under which
	// EXECUTE plans the statement's date/time literals.
	literals *executor.PreparedLiteralSettings
	plans    *planSource
}

// SetLiteralSettings records the settings the statement's literals are read
// under.
func (ps *preparedStatements) SetLiteralSettings(name string, s *executor.PreparedLiteralSettings) {
	ps.mu.Lock()
	if def, ok := ps.stmts[name]; ok {
		def.literals = s
		ps.stmts[name] = def
	}
	ps.mu.Unlock()
}

// preparedStatements stores named prepared SQL statements for this connection.
// Keyed by statement name; value is the parsed query body. Used to implement
// PREPARE name AS … / EXECUTE name (M0096-0006).
type preparedStatements struct {
	mu    sync.Mutex
	stmts map[string]preparedStatementDef
	// parsed has those of Parse messages (extendedState.statements), which share
	// the names; the one without a name is not among them for SQL.
	parsed map[string]*preparedStatement
}

func newPreparedStatements(parsed map[string]*preparedStatement) *preparedStatements {
	return &preparedStatements{stmts: make(map[string]preparedStatementDef), parsed: parsed}
}

// Store saves the prepared statement. Returns false if a statement with that
// name already exists (caller should return "already exists" error).
func (ps *preparedStatements) Store(name string, stmt parser.Stmt, sql string, paramTypes []string) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if _, exists := ps.stmts[name]; exists || ps.parsed[name] != nil {
		return false
	}
	ps.stmts[name] = preparedStatementDef{stmt: stmt, sql: sql, paramTypes: paramTypes, declared: declaredParamTypes(paramTypes), plans: &planSource{}}
	return true
}

// SetDeclaredTypes records the types that the use of the parameters gave them.
func (ps *preparedStatements) SetDeclaredTypes(name string, types []catalog.Type, names []string) {
	ps.mu.Lock()
	if def, ok := ps.stmts[name]; ok {
		def.declared, def.paramTypes = types, names
		ps.stmts[name] = def
	}
	ps.mu.Unlock()
}

// SetResultTypes updates the inferred result column types for an existing prepared statement.
func (ps *preparedStatements) SetResultTypes(name string, types []string) {
	ps.mu.Lock()
	if def, ok := ps.stmts[name]; ok {
		def.resultTypes = types
		ps.stmts[name] = def
	}
	ps.mu.Unlock()
}

// SetResultSchema updates both the inferred result column names and types for
// an existing prepared statement, captured once at PREPARE time so EXECUTE can
// later detect a result-type change (M0134-0054 bucket 5).
func (ps *preparedStatements) SetResultSchema(name string, names, types []string) {
	ps.mu.Lock()
	if def, ok := ps.stmts[name]; ok {
		def.resultNames = names
		def.resultTypes = types
		ps.stmts[name] = def
	}
	ps.mu.Unlock()
}

// typeNames are the names of types as PREPARE has them.
func typeNames(types []catalog.Type) []string {
	names := make([]string, len(types))
	for i, t := range types {
		if names[i] = t.Name; t.IsArray {
			names[i] += "[]"
		}
	}
	return names
}

// typeArray is the text of a regtype[].
func typeArray(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		if out[i] = n; strings.ContainsAny(n, ` ,"\\{}`) {
			out[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(n) + `"`
		}
	}
	return "{" + strings.Join(out, ",") + "}"
}

// ListRows returns rows for the pg_prepared_statements virtual table.
// Columns: name, statement, parameter_types, result_types.
func (ps *preparedStatements) ListRows() [][]string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	rows := make([][]string, 0, len(ps.stmts))
	for name, def := range ps.stmts {
		paramTypesArr := "{}"
		if len(def.paramTypes) > 0 {
			normalized := make([]string, len(def.paramTypes))
			for i, pt := range def.paramTypes {
				normalized[i] = formatTypeName(catalog.Type{Name: pt})
			}
			paramTypesArr = typeArray(normalized)
		}
		// pg_prepared_statements column order (ordinals 0–7):
		//   0:name, 1:statement, 2:prepare_time, 3:parameter_types,
		//   4:result_types, 5:from_sql, 6:generic_plans, 7:custom_plans
		resultTypesArr := ""
		if len(def.resultTypes) > 0 {
			resultTypesArr = typeArray(def.resultTypes)
		}
		rows = append(rows, []string{
			name,           // 0: name
			def.sql,        // 1: statement
			"",             // 2: prepare_time (not tracked)
			paramTypesArr,  // 3: parameter_types
			resultTypesArr, // 4: result_types
			"true",         // 5: from_sql
			strconv.FormatInt(def.plans.genericPlans, 10), // 6: generic_plans
			strconv.FormatInt(def.plans.customPlans, 10),  // 7: custom_plans
		})
	}
	for name, p := range ps.parsed {
		if name == "" {
			continue
		}
		types := typeNames(p.DeclaredTypes)
		for i, t := range types {
			types[i] = formatTypeName(catalog.Type{Name: t})
		}
		rows = append(rows, []string{name, p.Query, "", typeArray(types), "", "false",
			strconv.FormatInt(p.Plans.genericPlans, 10), strconv.FormatInt(p.Plans.customPlans, 10)})
	}
	// Sort by name for deterministic output matching pg_prepared_statements ORDER BY name.
	sort.Slice(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
	return rows
}

func (ps *preparedStatements) Lookup(name string) (preparedStatementDef, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	s, ok := ps.stmts[name]
	if p := ps.parsed[name]; !ok && name != "" && p != nil {
		stmts, err := parser.Parse(p.Query)
		if err != nil || len(stmts) != 1 {
			return s, false
		}
		s = preparedStatementDef{stmt: stmts[0], sql: p.Query, declared: p.DeclaredTypes, paramTypes: typeNames(p.DeclaredTypes), plans: &p.Plans}
		return s, true
	}
	return s, ok
}

// has reports whether a statement has the name.
func (ps *preparedStatements) has(name string) bool {
	if ps == nil || name == "" {
		return false
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	_, ok := ps.stmts[name]
	return ok || ps.parsed[name] != nil
}

// Delete reports whether there was such a statement.
func (ps *preparedStatements) Delete(name string) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	_, ok := ps.stmts[name]
	delete(ps.stmts, name)
	if name != "" && ps.parsed[name] != nil {
		delete(ps.parsed, name)
		return true
	}
	return ok
}

func (ps *preparedStatements) DeleteAll() {
	ps.mu.Lock()
	ps.stmts = make(map[string]preparedStatementDef)
	for name := range ps.parsed {
		if name != "" {
			delete(ps.parsed, name)
		}
	}
	ps.mu.Unlock()
}

// cursorDeclare stores a named cursor's SELECT SQL text. A cursor declared in a
// transaction block goes when the (sub)transaction is rolled back; one without
// hold also goes when the transaction commits.
func (c *connTxState) cursorDeclare(name, sql string, options parser.CursorOptions) {
	c.cursorCreate(name, sql, options, c.Session())
}

// cursorCreate is cursorDeclare for a cursor that goes with a subtransaction of sess.
func (c *connTxState) cursorCreate(name, sql string, options parser.CursorOptions, sess *executor.BasicSession) *cursorEntry {
	entry := &cursorEntry{SQL: sql, options: options, declared: time.Now()}
	c.mu.Lock()
	if c.Cursors == nil {
		c.Cursors = make(map[string]*cursorEntry)
	}
	c.Cursors[name] = entry
	c.mu.Unlock()
	if sess != nil {
		entry.forget = sess.RecordCursorClose(func() {
			if cur, ok := c.cursorLookup(name); ok && cur == entry && !entry.held {
				_ = c.cursorsDrop(name, true)
			}
		})
	}
	return entry
}

// cursorLookup returns the cursor entry for a named cursor.
func (c *connTxState) cursorLookup(name string) (*cursorEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Cursors == nil {
		return nil, false
	}
	e, ok := c.Cursors[name]
	return e, ok
}

// cursorClose removes a named cursor (or all cursors when name is "").
// A closed cursor's portal is dropped (PortalDrop).
func (c *connTxState) cursorClose(name string) error { return c.cursorsDrop(name, false) }

func (c *connTxState) cursorsDrop(name string, abort bool) error {
	var closed []*cursorEntry
	c.mu.Lock()
	if name == "" {
		for _, e := range c.Cursors {
			closed = append(closed, e)
		}
		c.Cursors = nil
	} else if c.Cursors != nil {
		if e, ok := c.Cursors[name]; ok {
			closed = append(closed, e)
		}
		delete(c.Cursors, name)
	}
	c.mu.Unlock()
	return closeCursors(closed, abort)
}

// preCommitPortals is PreCommit_Portals: the transaction's WITH HOLD cursors are
// run to completion and keep their rows (HoldPortal), its other cursors are
// closed, and cursors held over from earlier transactions are left alone. It
// runs before the commit, under the committing statement's context, because
// pulling rows can fail and runs user code. changed reports whether any cursor
// was dealt with, in which case deferred triggers may have been queued.
func (c *connTxState) preCommitPortals(stmt *executor.Context, isPrepare bool) (changed bool, err error) {
	var hold, drop []*cursorEntry
	c.mu.Lock()
	for name, e := range c.Cursors {
		switch {
		case e.held:
		case e.options&parser.CursorHold != 0:
			hold = append(hold, e)
		default:
			drop = append(drop, e)
			delete(c.Cursors, name)
		}
	}
	c.mu.Unlock()
	if err := closeCursors(drop, false); err != nil {
		return true, err
	}
	if isPrepare && len(hold) > 0 {
		return true, &executor.ExecError{Code: "0A000",
			Message: "cannot PREPARE a transaction that has created a cursor WITH HOLD"}
	}
	for _, e := range hold {
		if err := e.hold(stmt); err != nil {
			return true, err
		}
	}
	return len(hold)+len(drop) > 0, nil
}

// dropPortals is AtAbort_Portals and AtCleanup_Portals: the transaction's
// cursors go without being read, since what they refer to may have gone with
// the transaction. Held cursors stay.
func (c *connTxState) dropPortals() {
	if c == nil {
		return
	}
	var drop []*cursorEntry
	c.mu.Lock()
	for name, e := range c.Cursors {
		if !e.held {
			drop = append(drop, e)
			delete(c.Cursors, name)
		}
	}
	c.mu.Unlock()
	_ = closeCursors(drop, true)
}

// releaseTableLocks drops the relation locks of the transaction block.
func (c *connTxState) releaseTableLocks() {
	c.TxnFastLocks.Release()
	executor.ReleaseTableLocks(c.LockBackendID)
}
