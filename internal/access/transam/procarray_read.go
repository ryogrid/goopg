package transam

import (
	"slices"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// PostgreSQL reads the proc array under ProcArrayLock and assigns xids under
// XidGenLock. Here it is read without a lock, and three rules give the same
// answers:
//
//   - An xid is in its slot before the counter passes it (assignXID). A reader
//     loads the counter first, so it finds every running xid below it.
//   - Transactions end one after the other and are written down in endedXIDs
//     before their slot is cleared. A reader counts those that end while it goes
//     over the slots as running: it sees the state when it began. So if B ended
//     after A, whoever sees the end of B sees that of A.
//   - A snapshot announces a lower bound of its xmin before it looks at the slots.
//     A horizon that misses the announcement began earlier, when the oldest
//     running xid was not younger.

// endedXIDs is a ring of the last xids that ended. An entry has the low half of
// its number beside the xid.
type endedXIDs struct {
	mu    sync.Mutex
	count atomic.Uint64
	ring  [4096]atomic.Uint64
}

// end clears the slot s, whose transaction xid has ended (ProcArrayEndTransaction).
func (e *endedXIDs) end(s *procSlot, xid storage.TransactionID) {
	e.mu.Lock()
	n := e.count.Add(1) - 1
	e.ring[n%uint64(len(e.ring))].Store(uint64(uint32(n))<<32 | uint64(uint32(xid)))
	s.xid.Store(0)
	e.mu.Unlock()
}

// since calls fn for the xids that ended after the count was start. It is false
// if the ring does not have all of them any more.
func (e *endedXIDs) since(start uint64, fn func(storage.TransactionID)) bool {
	for n := start; n < e.count.Load(); n++ {
		entry := e.ring[n%uint64(len(e.ring))].Load()
		if uint32(entry>>32) != uint32(n) {
			if e.count.Load()-n >= uint64(len(e.ring)) {
				return false
			}
			continue // not written yet, so the slot still had the xid
		}
		fn(storage.TransactionID(uint32(entry)))
	}
	return true
}

// assignXID gives the slot the next xid, which is returned. An xid too close to
// the wraparound does not get into the slot.
func (m *Manager) assignXID(s *procSlot) storage.TransactionID {
	m.xidMu.Lock()
	defer m.xidMu.Unlock()
	if next := m.xidgen.Peek(); next <= xidMaxSafe {
		if mxs := m.multis.Load(); mxs != nil {
			s.oldestMulti.Store(uint32(mxs.Next()))
		}
		s.xid.Store(uint64(next))
	}
	return m.xidgen.Allocate()
}

// allocateSubXID is assignXID for an xid that no slot has.
func (m *Manager) allocateSubXID() storage.TransactionID {
	m.xidMu.Lock()
	defer m.xidMu.Unlock()
	return m.xidgen.Allocate()
}

// runningXIDs gives the next xid and the running ones below it, unsorted.
func (m *Manager) runningXIDs() (next storage.TransactionID, running []storage.TransactionID) {
	running = make([]storage.TransactionID, 0, 16)
	for {
		start := m.ended.count.Load()
		next = m.xidgen.Peek()
		running = running[:0]
		for i := range m.procArray.slots {
			if xid := storage.TransactionID(m.procArray.slots[i].xid.Load()); xid != 0 && xid < next {
				running = append(running, xid)
			}
		}
		if m.ended.since(start, func(xid storage.TransactionID) {
			if xid < next && !slices.Contains(running, xid) {
				running = append(running, xid)
			}
		}) {
			return next, running
		}
	}
}

// oldestProcXmin is the lowest xid that is running or, with snapshots, that a
// snapshot in use takes for running.
func (m *Manager) oldestProcXmin(snapshots bool) storage.TransactionID {
	for {
		start := m.ended.count.Load()
		result := m.xidgen.Peek()
		for i := range m.procArray.slots {
			s := &m.procArray.slots[i]
			if s.inTxn.Load() == 0 {
				continue
			}
			if xid := s.xid.Load(); xid != 0 {
				result = min(result, storage.TransactionID(xid))
			}
			if xmin := s.xmin.Load(); snapshots && xmin != ^uint64(0) {
				result = min(result, storage.TransactionID(xmin))
			}
		}
		if m.ended.since(start, func(xid storage.TransactionID) { result = min(result, xid) }) {
			return result
		}
	}
}

// OldestMulti is GetOldestMultiXactId: no running transaction is a member of a
// MultiXactId before it.
func (m *Manager) OldestMulti() multixact.MultiXactId {
	mxs := m.multis.Load()
	if mxs == nil {
		return multixact.FirstMultiXactId
	}
	oldest := mxs.Next()
	for i := range m.procArray.slots {
		s := &m.procArray.slots[i]
		if s.inTxn.Load() == 0 || s.xid.Load() == 0 {
			continue
		}
		multi := multixact.MultiXactId(s.oldestMulti.Load())
		if multi == multixact.InvalidMultiXactId {
			multi = max(mxs.Counters().Oldest, multixact.FirstMultiXactId)
		}
		if multixact.Precedes(multi, oldest) {
			oldest = multi
		}
	}
	return oldest
}

// Running are transactions that ran at one time, also those without an xid.
type Running map[*procSlot]uint32

// RunningNow returns the transactions that run now.
func (m *Manager) RunningNow() Running {
	r := Running{}
	for i := range m.procArray.slots {
		s := &m.procArray.slots[i]
		// In this order: a transaction that ends in between is not missed, only
		// taken for one that runs on.
		serial := s.serial.Load()
		if s.inTxn.Load() != 0 {
			r[s] = serial
		}
	}
	return r
}

// Ended says whether all of them have ended.
func (r Running) Ended() bool {
	for s, serial := range r {
		if s.serial.Load() == serial {
			return false
		}
	}
	return true
}

// SetMultiXacts tells the manager where MultiXactIds come from.
func (m *Manager) SetMultiXacts(mxs *multixact.Store) { m.multis.Store(mxs) }

// captureSnapshotFor takes a snapshot for the transaction in the slot s, whose
// xmin is the lowest of its snapshots.
func (m *Manager) captureSnapshotFor(s *procSlot) Snapshot {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	before := s.xmin.Load()
	s.xmin.Store(min(before, max(m.lastXmin.Load(), uint64(FirstNormalTransactionID))))
	snap := m.captureSnapshot()
	s.xmin.Store(min(before, uint64(snap.Xmin)))
	for {
		last := m.lastXmin.Load()
		if uint64(snap.Xmin) <= last || m.lastXmin.CompareAndSwap(last, uint64(snap.Xmin)) {
			return snap
		}
	}
}
