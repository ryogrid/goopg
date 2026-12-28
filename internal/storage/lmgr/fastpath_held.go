package lmgr

import "sync"

// FastPathLocks holds one backend's weak relation locks outside the lock
// table: PGPROC's fpRelId / fpLockBits (storage/lmgr/lock.c). A statement
// outside a transaction block keeps the locks of the relations it uses here
// until it ends, so that a concurrent rewrite does not take a file from under
// it, without going through the lock manager's mutex.
//
// A backend that wants a strong lock raises the tag's strong count first and
// then moves the matching entries into the lock table
// (FastPathTransferRelationLocks), where they conflict, queue and take part in
// deadlock detection like any other holding. AcquireFastPath checks the count
// under fp.mu, so one of the two sees the other.
type FastPathLocks struct {
	lm      *LockManager
	mu      sync.Mutex
	backend BackendID
	held    []fastPathHolding
	// last is the position of the latest hit, and index has all positions once
	// there are many: a COPY asks for the lock of a partition for every row.
	last  int
	index map[LockTag]int
}

const fastPathIndexAt = 16

type fastPathHolding struct {
	tag   LockTag
	modes Mask
}

// NewFastPathLocks registers the fast-path slots of one connection. Close
// takes them out again.
func (lm *LockManager) NewFastPathLocks() *FastPathLocks {
	fp := &FastPathLocks{lm: lm}
	lm.mu.Lock()
	if lm.fastPaths == nil {
		lm.fastPaths = make(map[*FastPathLocks]struct{})
	}
	lm.fastPaths[fp] = struct{}{}
	lm.mu.Unlock()
	return fp
}

// Close releases what is left and ends the registration.
func (fp *FastPathLocks) Close() {
	if fp == nil {
		return
	}
	fp.Release()
	fp.lm.mu.Lock()
	delete(fp.lm.fastPaths, fp)
	fp.lm.mu.Unlock()
}

// Acquire records a weak lock of backend b on t until Release. It reports
// false when the lock has to go through the lock table.
func (fp *FastPathLocks) Acquire(b BackendID, t LockTag, m Mode) bool {
	if fp == nil || !EligibleForFastPath(m) {
		return false
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if fp.backend != b {
		if len(fp.held) != 0 {
			return false // another statement's locks are still in the slots
		}
		fp.backend = b
	}
	at := fp.find(t)
	if at >= 0 && fp.held[at].modes&bit(m) != 0 {
		return true
	}
	if fp.lm.strongCounts[fastPathBucket(t)].Load() != 0 {
		return false
	}
	if at >= 0 {
		fp.held[at].modes |= bit(m)
		return true
	}
	fp.last = len(fp.held)
	fp.held = append(fp.held, fastPathHolding{t, bit(m)})
	if fp.index != nil {
		fp.index[t] = fp.last
	}
	return true
}

// Holds reports whether b has the lock in the slots or in the lock table.
func (fp *FastPathLocks) Holds(b BackendID, t LockTag, m Mode) bool {
	fp.mu.Lock()
	at := fp.find(t)
	held := fp.backend == b && at >= 0 && fp.held[at].modes&bit(m) != 0
	fp.mu.Unlock()
	if held {
		return true
	}
	fp.lm.mu.Lock()
	defer fp.lm.mu.Unlock()
	st := fp.lm.states[t]
	return st != nil && st.holders[b]&bit(m) != 0
}

// ReleaseLock releases one lock of b, wherever it is.
func (fp *FastPathLocks) ReleaseLock(b BackendID, t LockTag, m Mode) {
	fp.mu.Lock()
	if at := fp.find(t); fp.backend == b && at >= 0 && fp.held[at].modes&bit(m) != 0 {
		if fp.held[at].modes &^= bit(m); fp.held[at].modes == 0 {
			fp.remove(at)
		}
	}
	fp.mu.Unlock()
	fp.lm.Release(b, t, m)
}

// find returns the position of t in held, or -1. The caller holds fp.mu.
func (fp *FastPathLocks) find(t LockTag) int {
	if fp.last < len(fp.held) && fp.held[fp.last].tag == t {
		return fp.last
	}
	if len(fp.held) < fastPathIndexAt {
		for i := range fp.held {
			if fp.held[i].tag == t {
				fp.last = i
				return i
			}
		}
		return -1
	}
	if fp.index == nil {
		fp.index = make(map[LockTag]int, 2*len(fp.held))
		for i := range fp.held {
			fp.index[fp.held[i].tag] = i
		}
	}
	if i, ok := fp.index[t]; ok {
		fp.last = i
		return i
	}
	return -1
}

// remove takes entry i out of the slots. The caller holds fp.mu.
func (fp *FastPathLocks) remove(i int) {
	last, tag := len(fp.held)-1, fp.held[i].tag
	fp.held[i] = fp.held[last]
	fp.held = fp.held[:last]
	if fp.index != nil {
		delete(fp.index, tag)
		if i < last {
			fp.index[fp.held[i].tag] = i
		}
	}
}

// clear empties the slots. The caller holds fp.mu.
func (fp *FastPathLocks) clear() {
	fp.held, fp.last, fp.index = fp.held[:0], 0, nil
}

// Release drops every lock still in the slots. Those a strong locker moved
// into the lock table go with the backend's ReleaseAll.
func (fp *FastPathLocks) Release() {
	if fp == nil {
		return
	}
	fp.mu.Lock()
	fp.clear()
	fp.mu.Unlock()
}

// beginStrongLocked is BeginStrongLockAcquire and
// FastPathTransferRelationLocks for a request of mode m on t: until the
// returned function runs, no weak lock on t enters a fast path. The caller
// holds lm.mu, also when it runs the returned function.
func (lm *LockManager) beginStrongLocked(t LockTag, st *lockState, m Mode) (end func()) {
	if strongModeMask&bit(m) == 0 {
		return func() {}
	}
	count := &lm.strongCounts[fastPathBucket(t)]
	count.Add(1)
	for fp := range lm.fastPaths {
		fp.mu.Lock()
		if i := fp.find(t); i >= 0 {
			st.holders[fp.backend] |= fp.held[i].modes
			st.granted |= fp.held[i].modes
			fp.remove(i)
		}
		fp.mu.Unlock()
	}
	return func() { count.Add(-1) }
}

// ExclusiveEpoch counts the grants and releases of AccessExclusiveLock.
// Whoever holds a weak lock on a relation and finds the count unchanged since
// before it read the catalog and took its snapshot knows that no transaction
// changed the relation in between: such a transaction would have held, and
// released, that lock. Without a weak lock, an unchanged count says that no
// transaction has begun to change a relation.
func (lm *LockManager) ExclusiveEpoch() uint64 { return lm.exclusiveEpoch.Load() }

// CatalogChanged moves ExclusiveEpoch: a transaction has changed relations, or
// its changes have become visible, whatever locks it holds.
func (lm *LockManager) CatalogChanged() { lm.exclusiveEpoch.Add(1) }

// noteExclusiveLocked counts the grant or release of the modes in mask. It has
// to run before a release becomes visible to a fast-path locker.
func (lm *LockManager) noteExclusiveLocked(mask Mask) {
	if mask&bit(AccessExclusiveLock) != 0 {
		lm.exclusiveEpoch.Add(1)
	}
}

// GrantRecovered gives b the lock without a look at conflicts: a prepared
// transaction had it before the restart (lock_twophase_recover).
func (lm *LockManager) GrantRecovered(b BackendID, t LockTag, m Mode) {
	if m <= NoLock || m > maxMode {
		return
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	st := lm.states[t]
	if st == nil {
		st = &lockState{holders: make(map[BackendID]Mask)}
		lm.states[t] = st
	}
	defer lm.beginStrongLocked(t, st, m)()
	st.holders[b] |= bit(m)
	st.granted |= bit(m)
	lm.noteExclusiveLocked(bit(m))
	lm.syncStrongLocked(t, st)
}

// MoveToTable puts the held locks into the lock table, where they stay when
// the slots go to another lock owner: PREPARE TRANSACTION
// (FastPathGetRelationLockEntry in AtPrepare_Locks).
func (fp *FastPathLocks) MoveToTable() {
	if fp == nil {
		return
	}
	fp.lm.mu.Lock()
	defer fp.lm.mu.Unlock()
	fp.mu.Lock()
	defer fp.mu.Unlock()
	for _, h := range fp.held {
		st := fp.lm.states[h.tag]
		if st == nil {
			st = &lockState{holders: make(map[BackendID]Mask)}
			fp.lm.states[h.tag] = st
		}
		st.holders[fp.backend] |= h.modes
		st.granted |= h.modes
	}
	fp.clear()
}
