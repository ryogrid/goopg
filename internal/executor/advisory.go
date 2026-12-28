package executor

// advisory.go has the advisory locks (lockfuncs.c). They are locks of a lock
// manager of their own, with ExclusiveLock and ShareLock. On top of it this
// file counts how often a session has each lock, for the session and for the
// transaction (LOCALLOCK's lock owners).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/activity"
)

// advisoryKey is LOCKTAG_ADVISORY: SET_LOCKTAG_INT64 has the halves of the key
// and sub 1, SET_LOCKTAG_INT32 the two keys and sub 2.
type advisoryKey struct {
	db, hi, lo, sub uint32
}

func bigintToKey(db uint32, key int64) advisoryKey {
	return advisoryKey{db: db, hi: uint32(uint64(key) >> 32), lo: uint32(uint64(key)), sub: 1}
}

func int4ToKey(db uint32, key1, key2 int32) advisoryKey {
	return advisoryKey{db: db, hi: uint32(key1), lo: uint32(key2), sub: 2}
}

func (k advisoryKey) tag() lmgr.LockTag {
	return lmgr.LockTag{DB: k.db, Rel: k.hi, Block: k.lo, Offset: k.sub}
}

func advisoryMode(shared bool) lmgr.Mode {
	if shared {
		return lmgr.ShareLock
	}
	return lmgr.ExclusiveLock
}

type advisoryHoldKey struct {
	key  advisoryKey
	mode lmgr.Mode
}

type advisoryCount struct{ session, xact int }

// advisoryOwner is a session, or a prepared transaction.
type advisoryOwner struct {
	id      lmgr.BackendID
	holds   map[advisoryHoldKey]advisoryCount
	waiting bool
	// xacts counts the transactions that ended, so that ROLLBACK TO does not
	// release a lock of a later one.
	xacts int
}

type advisoryManager struct {
	locks *lmgr.LockManager

	mu       sync.Mutex
	nextID   lmgr.BackendID
	sessions map[uintptr]*advisoryOwner
	// prepared has the prepared transactions by the identity of their relation
	// locks.
	prepared map[lmgr.BackendID]*advisoryOwner
	pids     map[lmgr.BackendID]string
}

func newAdvisoryManager() *advisoryManager {
	locks := lmgr.New()
	locks.KeepLocksOfVictims()
	return &advisoryManager{
		locks:    locks,
		sessions: make(map[uintptr]*advisoryOwner),
		prepared: make(map[lmgr.BackendID]*advisoryOwner),
		pids:     make(map[lmgr.BackendID]string),
	}
}

var globalAdvisoryMgr = newAdvisoryManager()

func (m *advisoryManager) newOwnerLocked() *advisoryOwner {
	m.nextID++
	return &advisoryOwner{id: m.nextID, holds: make(map[advisoryHoldKey]advisoryCount)}
}

func (m *advisoryManager) sessionLocked(sess uintptr) *advisoryOwner {
	o := m.sessions[sess]
	if o == nil {
		o = m.newOwnerLocked()
		m.sessions[sess] = o
		m.pids[o.id] = advisorySessionPID(sess)
	}
	return o
}

func (m *advisoryManager) forgetIfIdleLocked(sess uintptr, o *advisoryOwner) {
	if len(o.holds) == 0 && !o.waiting {
		delete(m.sessions, sess)
		delete(m.pids, o.id)
	}
}

// ownerID is the lock identity of a session that has or awaits an advisory lock.
func (m *advisoryManager) ownerID(sess uintptr) lmgr.BackendID {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.sessions[sess]; o != nil {
		return o.id
	}
	return 0
}

func (o *advisoryOwner) count(h advisoryHoldKey, xactScoped bool) {
	c := o.holds[h]
	if xactScoped {
		c.xact++
	} else {
		c.session++
	}
	o.holds[h] = c
}

// tryAcquire takes the lock if it need not wait.
func (m *advisoryManager) tryAcquire(key advisoryKey, sess uintptr, xactScoped, shared bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.sessionLocked(sess)
	defer m.forgetIfIdleLocked(sess, o)
	h := advisoryHoldKey{key, advisoryMode(shared)}
	if m.locks.TryAcquire(o.id, key.tag(), h.mode) != nil {
		return false
	}
	o.count(h, xactScoped)
	return true
}

// acquire waits for the lock. deadlockTimeout is for the check of the lock
// manager, which finds the cycles of advisory locks only.
func (m *advisoryManager) acquire(ctx context.Context, key advisoryKey, sess uintptr, xactScoped, shared bool, deadlockTimeout time.Duration) error {
	if m.tryAcquire(key, sess, xactScoped, shared) {
		return nil
	}
	m.mu.Lock()
	o := m.sessionLocked(sess)
	o.waiting = true
	m.mu.Unlock()

	reg, procNum, hasActivity := activity.LookupCurrentGoroutine()
	if hasActivity {
		reg.WaitEventStart(procNum, activity.WaitTypeLock, activity.WaitAdvisoryLock)
	}
	h := advisoryHoldKey{key, advisoryMode(shared)}
	err := m.locks.AcquireWithTimeout(ctx, o.id, key.tag(), h.mode, deadlockTimeout)
	if hasActivity {
		reg.WaitEventEnd(procNum)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	o.waiting = false
	if err == nil {
		o.count(h, xactScoped)
		return nil
	}
	if errors.Is(err, lmgr.ErrDeadlockDetected) {
		err = deadlockError(err, func(b lmgr.BackendID) string { return m.pids[b] }, func(t lmgr.LockTag) string {
			return fmt.Sprintf("advisory lock [%d,%d,%d,%d]", t.DB, t.Rel, t.Block, t.Offset)
		})
	}
	m.forgetIfIdleLocked(sess, o)
	return err
}

// deadlockError is DeadLockReport.
func deadlockError(err error, pid func(lmgr.BackendID) string, describe func(lmgr.LockTag) string) *ExecError {
	ee := &ExecError{Code: "40P01", Message: "deadlock detected", Hint: "See server log for query details."}
	var de *lmgr.DeadlockError
	if !errors.As(err, &de) {
		return ee
	}
	lines := make([]string, len(de.Waits))
	for i, w := range de.Waits {
		waiter, blocker := pid(w.Backend), pid(de.Waits[(i+1)%len(de.Waits)].Backend)
		if waiter == "" || blocker == "" {
			return ee
		}
		lines[i] = fmt.Sprintf("Process %s waits for %s on %s; blocked by process %s.", waiter, w.Mode, describe(w.Tag), blocker)
	}
	ee.Detail = strings.Join(lines, "\n")
	return ee
}

// acquireAdvisory waits for an advisory lock, as an edge of the wait-for graph.
func (c *Context) acquireAdvisory(key advisoryKey, xactScoped, shared bool) error {
	sess := advisorySessionIDFromContext(c)
	m := globalAdvisoryMgr
	if m.tryAcquire(key, sess, xactScoped, shared) {
		return nil
	}
	ctx := c.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	o := m.sessionLocked(sess)
	o.waiting = true
	m.mu.Unlock()
	end, err := c.registerLockWait(waitAdvisory, func() []storage.TransactionID {
		var out []storage.TransactionID
		for _, b := range m.locks.Blockers(o.id, key.tag(), advisoryMode(shared)) {
			if n, ok := advisoryWaiterNode[b]; ok {
				out = append(out, n)
			}
		}
		return out
	})
	if err != nil {
		m.mu.Lock()
		o.waiting = false
		m.forgetIfIdleLocked(sess, o)
		m.mu.Unlock()
		return deadlockError(err, nil, nil)
	}
	defer end()
	err = m.acquire(ctx, key, sess, xactScoped, shared, c.deadlockTimeout())
	if err == nil {
		return nil
	}
	if ee, ok := err.(*ExecError); ok {
		return ee
	}
	return statementCanceled(err)
}

// release undoes one acquisition for the session.
func (m *advisoryManager) release(key advisoryKey, sess uintptr, shared bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.sessions[sess]
	h := advisoryHoldKey{key, advisoryMode(shared)}
	if o == nil || o.holds[h].session == 0 {
		return false
	}
	c := o.holds[h]
	c.session--
	m.setCountLocked(o, h, c)
	m.forgetIfIdleLocked(sess, o)
	return true
}

// releaseAtSubAbort lets ROLLBACK TO release a transaction-level lock that was
// just taken in a subtransaction (ResourceOwnerRelease).
func (c *Context) releaseAtSubAbort(key advisoryKey, shared bool) {
	bs, ok := c.Session.(*BasicSession)
	if !ok || bs == nil || bs.SavepointDepth() == 0 {
		return
	}
	m, sess, h := globalAdvisoryMgr, advisorySessionIDFromContext(c), advisoryHoldKey{key, advisoryMode(shared)}
	m.mu.Lock()
	o := m.sessions[sess]
	xacts := o.xacts
	m.mu.Unlock()
	bs.RecordSavepointUndo(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if c := o.holds[h]; o.xacts == xacts && c.xact > 0 {
			c.xact--
			m.setCountLocked(o, h, c)
			m.forgetIfIdleLocked(sess, o)
		}
	})
}

func (m *advisoryManager) setCountLocked(o *advisoryOwner, h advisoryHoldKey, c advisoryCount) {
	if c != (advisoryCount{}) {
		o.holds[h] = c
		return
	}
	delete(o.holds, h)
	m.locks.Release(o.id, h.key.tag(), h.mode)
}

func (m *advisoryManager) releaseMatching(sess uintptr, session, xact bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.sessions[sess]
	if o == nil {
		return
	}
	for h, c := range o.holds {
		if session {
			c.session = 0
		}
		if xact {
			c.xact = 0
			o.xacts++
		}
		m.setCountLocked(o, h, c)
	}
	m.forgetIfIdleLocked(sess, o)
}

func (m *advisoryManager) releaseAllSession(sess uintptr) { m.releaseMatching(sess, true, false) }
func (m *advisoryManager) releaseAllXact(sess uintptr)    { m.releaseMatching(sess, false, true) }
func (m *advisoryManager) releaseAll(sess uintptr)        { m.releaseMatching(sess, true, true) }

// AdvisoryLocksForPrepare are the advisory locks of the transaction that
// identity prepares (AtPrepare_Locks). A lock on an object that the session has
// too could not leave it (CheckForSessionAndXactLocks).
func AdvisoryLocksForPrepare(identity any) ([]xlog.TwoPhaseLock, error) {
	m := globalAdvisoryMgr
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.sessions[advisoryPointerID(identity)]
	if o == nil {
		return nil, nil
	}
	total := map[advisoryKey]advisoryCount{}
	var out []xlog.TwoPhaseLock
	for h, c := range o.holds {
		t := total[h.key]
		t.session += c.session
		t.xact += c.xact
		total[h.key] = t
		if t.session > 0 && t.xact > 0 {
			return nil, &ExecError{Code: "0A000", Message: "cannot PREPARE while holding both session-level and transaction-level locks on the same object"}
		}
		if c.xact > 0 {
			out = append(out, xlog.TwoPhaseLock{DB: h.key.db, Rel: h.key.hi, Key2: h.key.lo, Sub: uint16(h.key.sub), Advisory: true, Mode: int32(h.mode)})
		}
	}
	slices.SortFunc(out, func(a, b xlog.TwoPhaseLock) int {
		return cmp.Or(cmp.Compare(a.DB, b.DB), cmp.Compare(a.Sub, b.Sub), cmp.Compare(a.Rel, b.Rel), cmp.Compare(a.Key2, b.Key2), cmp.Compare(a.Mode, b.Mode))
	})
	return out, nil
}

// PrepareAdvisoryLocks gives the locks of identity's transaction to the prepared
// transaction, whose relation locks b has (PostPrepare_Locks).
func PrepareAdvisoryLocks(identity any, b lmgr.BackendID) {
	m := globalAdvisoryMgr
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := advisoryPointerID(identity)
	o := m.sessions[sess]
	if o == nil {
		return
	}
	var p *advisoryOwner
	for h, c := range o.holds {
		if c.xact == 0 {
			continue
		}
		if p == nil {
			p = m.newOwnerLocked()
			m.prepared[b] = p
		}
		m.locks.Move(h.key.tag(), o.id, p.id)
		p.holds[h] = c
		delete(o.holds, h)
		o.xacts++
	}
	m.forgetIfIdleLocked(sess, o)
}

// recoverAdvisoryLock is lock_twophase_recover for an advisory lock.
func recoverAdvisoryLock(b lmgr.BackendID, l xlog.TwoPhaseLock) {
	m := globalAdvisoryMgr
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.prepared[b]
	if p == nil {
		p = m.newOwnerLocked()
		m.prepared[b] = p
	}
	key := advisoryKey{db: l.DB, hi: l.Rel, lo: l.Key2, sub: uint32(l.Sub)}
	m.locks.GrantRecovered(p.id, key.tag(), lmgr.Mode(l.Mode))
	p.holds[advisoryHoldKey{key, lmgr.Mode(l.Mode)}] = advisoryCount{xact: 1}
}

// ReleasePreparedAdvisoryLocks ends the locks of a prepared transaction.
func ReleasePreparedAdvisoryLocks(b lmgr.BackendID) {
	m := globalAdvisoryMgr
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.prepared[b]; p != nil {
		m.locks.ReleaseAll(p.id)
		delete(m.prepared, b)
	}
}

// advisorySessionID returns a stable uintptr identity for a Session, used
// to track lock ownership.  For *BasicSession (the only implementation), this
// is the pointer value; nil returns 0.
func advisorySessionID(sess Session) uintptr {
	if sess == nil {
		return 0
	}
	return advisoryPointerID(sess)
}

func advisoryPointerID(v any) uintptr {
	if v == nil {
		return 0
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr && !rv.IsNil() {
		return uintptr(rv.Pointer())
	}
	return 0
}

// advisorySessionIDFromContext returns a stable session identity from an
// executor Context. Advisory locks must survive across statement boundaries
// within the same connection, so we use the Session pointer (which is
// per-connection, stable across statements) rather than BackendID (which
// goopg re-generates for every statement to assign fresh lock-manager slots).
// Using BackendID would cause the lock to appear "foreign" on the next
// statement from the same connection, causing self-deadlocks. M0097-0010.
func advisorySessionIDFromContext(ctx *Context) uintptr {
	if ctx == nil {
		return 0
	}
	// Prefer the per-connection AdvisorySessionIdentity (the SessionRegistry):
	// it is created once in serveConn and stays stable for the ENTIRE connection
	// lifetime, independent of explicit-transaction state. ctx.Session (the
	// BasicSession) is nil before the first BEGIN and non-nil afterward, so
	// keying advisory locks on it FLIPS the owner identity at the first BEGIN —
	// a pg_advisory_lock() taken in autocommit setup (SessionRegistry identity)
	// can then never be matched by a pg_advisory_unlock() issued after BEGIN
	// (BasicSession identity), so the lock leaks ("you don't own a lock" on
	// unlock) and every later acquirer of the same key blocks forever. Both
	// identities are per-connection stable (which is what the M0097-0010
	// self-deadlock fix needs); AdvisorySessionIdentity is simply the one that
	// also covers the autocommit-before-first-BEGIN window. M0118-0003.
	if ctx.AdvisorySessionIdentity != nil {
		if id := advisoryPointerID(ctx.AdvisorySessionIdentity); id != 0 {
			return id
		}
	}
	// Fallback to the BasicSession pointer (e.g. unit tests that wire only a
	// Session), then to the per-statement BackendID as a last resort.
	if ctx.Session != nil {
		return advisorySessionID(ctx.Session)
	}
	return uintptr(ctx.BackendID)
}

// ReleaseAdvisoryTransactionLocks releases all xact-scoped advisory locks for
// the given stable session identity. Used at transaction end.
func ReleaseAdvisoryTransactionLocks(identity any) {
	if id := advisoryPointerID(identity); id != 0 {
		globalAdvisoryMgr.releaseAllXact(id)
	}
	// Large-object descriptors are transaction-scoped too
	// (AtEOXact_LargeObject). M0149-0001h1a.
	ReleaseLargeObjectDescriptors(identity)
}

// ReleaseAllAdvisoryLocks releases EVERY advisory lock held by the given stable
// session identity, both session-scoped and transaction-scoped. PostgreSQL
// releases all advisory locks (regardless of scope) when a backend exits, so
// this must run on connection teardown — a session-scoped pg_advisory_lock()
// that the client never unlocked (or abandoned the connection while holding)
// would otherwise persist for the lifetime of the server process and block
// every future acquirer of the same key. M0118-0003.
func ReleaseAllAdvisoryLocks(identity any) {
	ReleaseLargeObjectDescriptors(identity)
	if id := advisoryPointerID(identity); id != 0 {
		globalAdvisoryMgr.releaseAll(id)
	}
}

// PgLockRows are the advisory locks in pg_locks, as pg_lock_status has them.
func (m *advisoryManager) PgLockRows() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rows [][]string
	for _, l := range m.locks.AllLocks() {
		granted := "f"
		if l.Granted {
			granted = "t"
		}
		rows = append(rows, []string{
			"advisory",                  // locktype
			fmt.Sprintf("%d", l.Tag.DB), // database
			"", "", "", "", "",          // relation, page, tuple, virtualxid, transactionid
			fmt.Sprintf("%d", l.Tag.Rel),    // classid
			fmt.Sprintf("%d", l.Tag.Block),  // objid
			fmt.Sprintf("%d", l.Tag.Offset), // objsubid
			"",                              // virtualtransaction
			m.pids[l.Backend],               // pid, NULL for a prepared transaction
			l.Mode.String(),                 // mode
			granted,                         // granted
			"f",                             // fastpath
			"",                              // waitstart
		})
	}
	return rows
}

// advisorySessionPIDs maps a connection's advisory identity (the pointer
// advisorySessionIDFromContext returns) to its backend pid string.
var (
	advisorySessionPIDMu sync.RWMutex
	advisorySessionPIDs  = map[uintptr]string{}
)

// RegisterAdvisorySessionPID records the backend pid of the connection whose
// advisory identity is identity, so its advisory locks show that pid in
// pg_locks. Called once per connection; UnregisterAdvisorySessionPID drops it.
func RegisterAdvisorySessionPID(identity any, pid uint32) {
	if id := advisoryPointerID(identity); id != 0 {
		advisorySessionPIDMu.Lock()
		advisorySessionPIDs[id] = fmt.Sprintf("%d", pid)
		advisorySessionPIDMu.Unlock()
	}
}

// UnregisterAdvisorySessionPID drops the mapping at connection teardown.
func UnregisterAdvisorySessionPID(identity any) {
	if id := advisoryPointerID(identity); id != 0 {
		advisorySessionPIDMu.Lock()
		delete(advisorySessionPIDs, id)
		advisorySessionPIDMu.Unlock()
	}
}

// advisorySessionPID returns the registered pid, or "0" for an identity with
// no connection (unit tests, internal sessions).
func advisorySessionPID(sess uintptr) string {
	advisorySessionPIDMu.RLock()
	pid, ok := advisorySessionPIDs[sess]
	advisorySessionPIDMu.RUnlock()
	if !ok {
		return "0"
	}
	return pid
}

// init registers the advisory lock row provider with the catalog package so
// pg_locks can include advisory lock state without creating an import cycle.
// M0097-0021.
func init() {
	catalog.AdvisoryLockRowsFunc = func() [][]string {
		return globalAdvisoryMgr.PgLockRows()
	}
}
