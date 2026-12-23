package transam

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// raceSnapshots runs writer until 4 readers have taken 100000 snapshots
// altogether.
func raceSnapshots(t *testing.T, writer func(), reader func(proc int32)) {
	var done atomic.Bool
	var writers, readers sync.WaitGroup
	writers.Go(func() {
		for !done.Load() && !t.Failed() {
			writer()
		}
	})
	for i := range int32(4) {
		readers.Go(func() {
			for n := 0; n < 25000 && !t.Failed(); n++ {
				reader(10 + i)
			}
		})
	}
	readers.Wait()
	done.Store(true)
	writers.Wait()
}

func beginWithXID(t *testing.T, m *Manager, proc int32) Transaction {
	tx, err := m.Begin(IsolationReadCommitted, proc)
	if err == nil {
		tx.XID, err = m.AssignXID(tx)
	}
	if err != nil {
		t.Error(err)
	}
	return tx
}

func snapshotAt(t *testing.T, m *Manager, proc int32) (Transaction, Snapshot) {
	tx, err := m.Begin(IsolationReadCommitted, proc)
	if err != nil {
		t.Error(err)
	}
	snap, err := m.SnapshotFor(tx)
	if err != nil {
		t.Error(err)
	}
	return tx, snap
}

// A snapshot that sees a transaction sees those that committed before it, too:
// they may have changed the same row.
func TestSnapshotSeesCommitsInOrder(t *testing.T) {
	m := NewManager()
	var pair atomic.Pointer[[2]storage.TransactionID]
	raceSnapshots(t, func() {
		first, second := beginWithXID(t, m, 1), beginWithXID(t, m, 900)
		pair.Store(&[2]storage.TransactionID{first.XID, second.XID})
		m.Commit(first)
		m.Commit(second)
	}, func(proc int32) {
		before := pair.Load()
		tx, snap := snapshotAt(t, m, proc)
		for _, p := range []*[2]storage.TransactionID{before, pair.Load()} {
			if p != nil && snap.SeesCommittedXID(p[1]) && !snap.SeesCommittedXID(p[0]) {
				t.Errorf("sees %d, which committed after %d, but not %d", p[1], p[0], p[0])
			}
		}
		m.Commit(tx)
	})
}

// A transaction that has just got its xid is in progress for every snapshot.
func TestSnapshotDuringXIDAssignment(t *testing.T) {
	m := NewManager()
	var running atomic.Uint32
	raceSnapshots(t, func() {
		tx := beginWithXID(t, m, 900)
		running.Store(uint32(tx.XID))
		for range 50 {
			_ = running.Load()
		}
		running.Store(0)
		m.Commit(tx)
	}, func(proc int32) {
		tx, snap := snapshotAt(t, m, proc)
		if xid := running.Load(); xid != 0 && snap.SeesCommittedXID(storage.TransactionID(xid)) && running.Load() == xid {
			t.Errorf("sees %d, which is running", xid)
		}
		m.Commit(tx)
	})
}

// No horizon is after a snapshot that is in use, whenever it was computed.
func TestHorizonBehindSnapshots(t *testing.T) {
	m := NewManager()
	var horizon atomic.Uint32
	raceSnapshots(t, func() {
		old, young := beginWithXID(t, m, 900), beginWithXID(t, m, 901)
		m.Commit(young)
		m.Commit(old)
		horizon.Store(uint32(m.OldestXmin()))
	}, func(proc int32) {
		tx, snap := snapshotAt(t, m, proc)
		for range 20 {
			if h := storage.TransactionID(horizon.Load()); h > snap.Xmin {
				t.Errorf("horizon %d, snapshot xmin %d", h, snap.Xmin)
				break
			}
		}
		m.Commit(tx)
	})
}
