package executor

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/storage/lmgr/lockwait"
	"github.com/goopg/goopg/internal/utils/activity"
)

// The relation locks of the apply workers. PostgreSQL's workers lock each
// relation in logicalrep_rel_open and keep the lock to the end of the
// transaction. Without it VACUUM can truncate a page that a worker is about to
// write to, and TRUNCATE or ALTER TABLE can give the table another file.

// ApplyProc is what a logical replication worker has of a backend's PGPROC: the
// owner of its locks and its row in pg_stat_activity.
type ApplyProc struct {
	// LockID owns the worker's relation locks; NewLockID gives the next one,
	// when a prepared transaction has kept LockID.
	LockID    lmgr.BackendID
	NewLockID func() lmgr.BackendID
	PID       uint32
	// Activity is nil without a slot for the worker.
	Activity *activity.ActivityRegistry
	ProcNum  int32
	// WAL logs the AccessExclusiveLocks for the standbys.
	WAL *xlog.Writer
	// SyncRep: the worker's commits wait for the synchronous standbys as
	// subsynccommit says.
	SyncRep *xlog.SyncRep
	// Without VM a change would leave its page marked all-visible: index-only
	// scans then return deleted rows, and VACUUM skips the page.
	VM        *storage.VisibilityMap
	FSM       *storage.FSM
	MultiXact *multixact.Store
	// Settings gives a Context the worker's session settings: those of the
	// subscription's owner and database, as at a login.
	Settings func(ctx *Context)
}

// Open makes the worker's locks show its pid in pg_locks.
func (p *ApplyProc) Open() { RegisterLockBackendPID(p.LockID, p.PID) }

// Close releases what the worker still has.
func (p *ApplyProc) Close() {
	ReleaseTableLocks(p.LockID)
	UnregisterLockBackendPID(p.LockID)
	if p.Activity != nil {
		p.Activity.Unregister(strconv.FormatUint(uint64(p.PID), 10))
	}
}

// Attach makes waits of the calling goroutine show as the worker's.
func (p *ApplyProc) Attach() (detach func()) {
	if p == nil || p.Activity == nil {
		return func() {}
	}
	return activity.SwapCurrentGoroutine(p.Activity, p.ProcNum)
}

// Bind gives ctx the worker's identity for its locks and waits.
func (p *ApplyProc) Bind(ctx *Context) {
	if p == nil {
		return
	}
	ctx.TxnLockBackendID = p.LockID
	ctx.Activity, ctx.ProcNum = p.Activity, p.ProcNum
	ctx.VM, ctx.FSM, ctx.MultiXact, ctx.WAL = p.VM, p.FSM, p.MultiXact, p.WAL
	if p.Settings != nil {
		p.Settings(ctx)
	}
}

// SetProc gives the worker its lock identity; nil takes it away. The worker has
// no open transaction then.
func (w *ApplyWorker) SetProc(p *ApplyProc) { w.proc, w.heldRels = p, nil }

// SetContext sets the context whose end stops the worker, also while it waits.
func (w *ApplyWorker) SetContext(ctx context.Context) { w.ctx = ctx }

// ApplySetting is the GetSetting of a logical replication worker's Context
// without a session (ApplyProc.Settings): session_replication_role is replica, and of the server's settings those for
// lock waits count.
func ApplySetting(setting func(name string) (string, bool)) func(string) (string, bool) {
	return func(name string) (string, bool) {
		switch strings.ToLower(name) {
		case "session_replication_role":
			return "replica", true
		case "deadlock_timeout", "lock_timeout":
			if setting != nil {
				return setting(name)
			}
		}
		return "", false
	}
}

// ApplyWaitContext puts the lock_timeout of setting on ctx.
func ApplyWaitContext(ctx context.Context, setting func(name string) (string, bool)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if setting != nil {
		if v, ok := setting("lock_timeout"); ok {
			if ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return lockwait.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
			}
		}
	}
	return ctx
}

// newContext is a Context in the worker's transaction, without a snapshot.
func (w *ApplyWorker) newContext() *Context {
	ctx := NewContext()
	ctx.Pool = w.pool
	ctx.Catalog = w.cat
	ctx.TxnMgr = w.txnMgr
	ctx.Tx = w.currentTx
	ctx.CurrentDatabaseOid = w.dbOid()
	ctx.GetSetting = ApplySetting(w.setting)
	ctx.Ctx = ApplyWaitContext(w.ctx, w.setting)
	w.proc.Bind(ctx)
	return ctx
}

// lockRel takes mode on tbl to the end of the transaction. release undoes it,
// for a relation that turns out not to be needed. The caller looks the relation
// up again: it can have changed during the wait.
func (w *ApplyWorker) lockRel(tbl *catalog.Table, mode lmgr.Mode) (release func(), err error) {
	release = func() {}
	prev := w.heldRels[tbl.OID]
	if w.proc == nil || prev >= mode {
		return release, nil
	}
	ctx := w.newContext()
	rels := []storage.RelFileNode{w.cat.RelFileNode(tbl)}
	if im, ok := underlyingInMemory(w.cat); ok && mode == lmgr.RowExclusiveLock {
		if toast, has := im.ToastRelFileNode(rels[0]); has {
			rels = append(rels, toast)
		}
	}
	var taken []lmgr.LockTag
	for _, rel := range rels {
		tag := ctx.relLockTag(rel)
		if tableLockMgr.Holders(tag)[w.proc.LockID]&(1<<mode) != 0 {
			continue // a trigger function has it
		}
		if tableLockMgr.TryAcquire(w.proc.LockID, tag, mode) != nil {
			// With an xid the wait is seen by those who look for deadlocks.
			if err := ctx.MaterializeWriterXID(); err != nil {
				return release, err
			}
			w.currentTx.XID = ctx.Tx.XID
			if err := ctx.acquireRelLockTxn(rel, mode, false); err != nil {
				return release, err
			}
		}
		taken = append(taken, tag)
	}
	if mode == lmgr.AccessExclusiveLock && w.proc.WAL != nil {
		ctx.WAL = w.proc.WAL
		ctx.logAccessExclusiveLock(rels[0])
		w.currentTx.XID = ctx.Tx.XID
	}
	if w.heldRels == nil {
		w.heldRels = map[uint32]lmgr.Mode{}
	}
	w.heldRels[tbl.OID] = mode
	return func() {
		for _, tag := range taken {
			tableLockMgr.Release(w.proc.LockID, tag, mode)
		}
		w.heldRels[tbl.OID] = prev
	}, nil
}

// lockedRel looks a relation up and locks it, until what was locked is what is
// found: the relation can be renamed, dropped or altered during the wait.
func (w *ApplyWorker) lockedRel(mode lmgr.Mode, lookup func() *catalog.Table) (tbl *catalog.Table, release func(), err error) {
	release = func() {}
	for tbl = lookup(); tbl != nil; {
		oid := tbl.OID
		if release, err = w.lockRel(tbl, mode); err != nil {
			return nil, nil, err
		}
		if tbl = lookup(); tbl != nil && tbl.OID == oid {
			return tbl, release, nil
		}
		release()
	}
	return nil, func() {}, nil
}

// releaseLocks ends the worker's transaction for the lock manager.
func (w *ApplyWorker) releaseLocks() {
	w.heldRels = nil
	if w.proc != nil {
		ReleaseTableLocks(w.proc.LockID)
		w.reportState("idle")
	}
}

// rollbackTx rolls the open transaction back.
func (w *ApplyWorker) rollbackTx() {
	_ = w.txnMgr.Rollback(w.currentTx)
	w.inXact = false
	w.leaderHandle.Store(0)
	w.currentTx = transam.Transaction{}
	w.releaseLocks()
}

// handOverLocks leaves the locks to the prepared transaction (PostPrepare_Locks).
func (w *ApplyWorker) handOverLocks() {
	w.heldRels = nil
	if w.proc == nil {
		return
	}
	UnregisterLockBackendPID(w.proc.LockID)
	w.proc.LockID = w.proc.NewLockID()
	RegisterLockBackendPID(w.proc.LockID, w.proc.PID)
	w.reportState("idle")
}

func (w *ApplyWorker) lockID() lmgr.BackendID {
	if w.proc == nil {
		return 0
	}
	return w.proc.LockID
}

func (w *ApplyWorker) reportState(state string) {
	if w.proc != nil && w.proc.Activity != nil {
		w.proc.Activity.UpdateState(w.proc.ProcNum, state, "")
	}
}

// stopped is the error for one that the stop of the worker caused
// (ProcessInterrupts).
func (w *ApplyWorker) stopped(err error) error {
	if err == nil || w.ctx == nil || !errors.Is(w.ctx.Err(), context.Canceled) {
		return err
	}
	return &ExecError{Code: "57P01", Message: "terminating logical replication worker due to administrator command"}
}

// LockTableSyncTarget locks the relation with this OID for its initial copy
// (LogicalRepSyncTableStart), and takes the snapshot of ctx after that. busy
// says that the lock was not free within wait.
func LockTableSyncTarget(ctx *Context, oid, dbOid uint32, wait time.Duration) (tbl *catalog.Table, busy bool, err error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, false, errors.New("table synchronization needs an in-memory catalog")
	}
	saved := ctx.Ctx
	defer func() { ctx.Ctx = saved }()
	if saved == nil {
		saved = context.Background()
	}
	ctx.Ctx = lockwait.WithTimeout(saved, max(wait, time.Millisecond))
	for locked := false; ; locked = true {
		if tbl, ok = im.LookupTableByOID(oid, catalog.NamespaceDBOid(dbOid)); !ok {
			return nil, false, &ExecError{Code: "XX000", Message: "could not open relation with OID " + strconv.FormatUint(uint64(oid), 10)}
		}
		if locked {
			break
		}
		err := ctx.acquireWriteLockTxn(ctx.Catalog.RelFileNode(tbl))
		var ee *ExecError
		if errors.As(err, &ee) && ee.Code == "55P03" {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	applyFreshSnapshot(ctx)
	return tbl, false, nil
}

// HeldRelationLocks are the relation locks of a transaction that is being
// prepared (AtPrepare_Locks).
func HeldRelationLocks(b lmgr.BackendID) []xlog.TwoPhaseLock {
	if b == 0 {
		return nil
	}
	var out []xlog.TwoPhaseLock
	for _, h := range tableLockMgr.AllLocks() {
		if h.Backend == b && h.Granted && h.Tag.Block == 0 && h.Tag.Offset == 0 {
			out = append(out, xlog.TwoPhaseLock{DB: h.Tag.DB, Rel: h.Tag.Rel, Mode: int32(h.Mode)})
		}
	}
	slices.SortFunc(out, func(a, b xlog.TwoPhaseLock) int {
		return cmp.Or(cmp.Compare(a.DB, b.DB), cmp.Compare(a.Rel, b.Rel), cmp.Compare(a.Mode, b.Mode))
	})
	return out
}

// RecoverLocks gives b the locks that a prepared transaction had before
// the restart (lock_twophase_recover).
func RecoverLocks(b lmgr.BackendID, locks []xlog.TwoPhaseLock) {
	for _, l := range locks {
		if l.Advisory {
			recoverAdvisoryLock(b, l)
			continue
		}
		tableLockMgr.GrantRecovered(b, lmgr.LockTag{DB: l.DB, Rel: l.Rel}, lmgr.Mode(l.Mode))
	}
}
