package transam

import (
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// procarray.go — per-backend slot array for lock-free MVCC snapshot construction.
// Each procSlot occupies exactly one CPU cache line (64 B) to prevent false sharing.

// DefaultProcArraySize is the number of per-backend slots in the ProcArray.
// It caps the number of concurrent connections + background workers.
const DefaultProcArraySize = 1024

const defaultProcArraySize = DefaultProcArraySize

// ReservedPreparedSlots is the number of high proc-array slots reserved for
// detached prepared transactions (DetachToDedicatedSlot). Connections and
// internal auto-assigned transactions only use the low region [0, ConnSlotCount),
// so a parked prepared transaction's slot is never clobbered by a backend that
// reuses a procNum. M0118-0009 (stats — cross-backend two-phase commit).
const ReservedPreparedSlots = 64

// ConnSlotCount is the number of proc-array slots available to connections and
// internal auto-assigned transactions (the low region). The reserved prepared-
// transaction region is [ConnSlotCount, DefaultProcArraySize). M0118-0009.
const ConnSlotCount = DefaultProcArraySize - ReservedPreparedSlots

// reservedInternalSlots of them are never given to a connection. A VACUUM or a
// CREATE ROLE has a transaction of its own besides its connection's, and would
// find no slot for it when connections hold all of them.
const reservedInternalSlots = 32

// procSlot holds per-backend transaction state. Layout is fixed at 64 bytes.
//
//	offset  0: xid       (8 B) — write-XID; 0 = no active write-xact
//	offset  8: xmin      (8 B) — lowest Xmin seen; ^uint64(0) = none
//	offset 16: firstSnap (8 B) — RR/SSI pinned snapshot; nil = RC
//	offset 24: snapshotXmin (4 B)
//	offset 28: isolation (4 B)
//	offset 32: inTxn     (4 B) — 1 = active txn; 0 = idle
//	offset 36: pinnedSnap, connHeld, snapMu, _pad
type procSlot struct {
	xid          atomic.Uint64 // write-XID; 0 = no active write-xact
	xmin         atomic.Uint64 // lowest Xmin seen; ^uint64(0) = none
	firstSnap    *Snapshot     // RR/SSI pinned snapshot; nil = RC
	snapshotXmin uint32        // running min Xmin for OldestXmin
	isolation    int32         // IsolationLevel stored as int32
	inTxn        atomic.Uint32 // 1 = active txn; 0 = idle
	pinnedSnap   atomic.Bool   // true once an RR/SSI snapshot is pinned for the txn
	connHeld     atomic.Uint32 // slotFree, slotOfConn or slotOfTxn
	snapMu       sync.Mutex    // one snapshot of the transaction at a time
	// oldestMulti is the next MultiXactId when the transaction got its xid
	// (OldestMemberMXactId): it is in none before. Zero is a restored prepared
	// transaction, which can be in any.
	oldestMulti atomic.Uint32
	serial      atomic.Uint32 // counts the transactions that ended here
	n           int32         // the index of the slot; pads it to 64 B
}

// ProcArray is the shared array of per-backend transaction slots.
type ProcArray struct {
	slots []procSlot
	// writing has a bit for each slot that can hold an xid, so that a snapshot reads
	// only those. setXID sets it before the xid.
	writing []atomic.Uint64
}

// newProcArray allocates a fresh slot array of size n.
func newProcArray(n int) ProcArray {
	a := ProcArray{slots: make([]procSlot, n), writing: make([]atomic.Uint64, (n+63)/64)}
	for i := range a.slots {
		a.slots[i].n = int32(i)
	}
	return a
}

// Ensure the compiler keeps storage import live (TransactionID used by callers).
var _ storage.TransactionID

func (a *ProcArray) setXID(s *procSlot, xid uint64) {
	a.writing[s.n/64].Or(1 << (s.n % 64))
	s.xid.Store(xid)
}

// clearXID is for the end of the transaction, before another can get the slot.
func (a *ProcArray) clearXID(s *procSlot) {
	s.xid.Store(0)
	a.writing[s.n/64].And(^uint64(1 << (s.n % 64)))
}

// writers calls fn with each xid in a slot.
func (a *ProcArray) writers(fn func(xid storage.TransactionID)) {
	for w := range a.writing {
		for set := a.writing[w].Load(); set != 0; set &= set - 1 {
			if xid := a.slots[w*64+bits.TrailingZeros64(set)].xid.Load(); xid != 0 {
				fn(storage.TransactionID(xid))
			}
		}
	}
}

// Who owns a slot, besides the transaction in it: a connection, for all its
// transactions, or a transaction that Begin found a slot for, until its end.
const (
	slotFree = iota
	slotOfConn
	slotOfTxn
)

// release ends the transaction in the slot, whose other fields are cleared.
func (s *procSlot) release() {
	s.serial.Add(1)
	s.inTxn.Store(0)
	s.connHeld.CompareAndSwap(slotOfTxn, slotFree)
}
