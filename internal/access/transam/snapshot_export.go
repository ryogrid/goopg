package transam

// pg_export_snapshot() and SET TRANSACTION SNAPSHOT (snapmgr.c ExportSnapshot
// and ImportSnapshot): a transaction publishes its snapshot under a name that
// another transaction of the same database can adopt as its own first
// snapshot, as pg_dump --jobs does so that its workers read what the leader
// reads. PostgreSQL keeps the snapshot in a file under pg_snapshots until the
// exporting transaction ends; goopg keeps it in the manager for as long.
// M0110-0001r.

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/storage"
)

type exportedSnapshot struct {
	procNum  int32
	snap     Snapshot
	dbOid    uint32
	iso      IsolationLevel
	readOnly bool
}

type snapshotExports struct {
	mu     sync.Mutex
	byName map[string]*exportedSnapshot
	// lxid is the transaction number an exporting slot's names carry
	// (vxid.lxid); count its exports so far.
	lxid  map[int32]uint32
	count map[int32]int
	next  uint32
}

func (e *snapshotExports) dropFor(procNum int32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.count[procNum] == 0 {
		return
	}
	for name, x := range e.byName {
		if x.procNum == procNum {
			delete(e.byName, name)
		}
	}
	delete(e.lxid, procNum)
	delete(e.count, procNum)
}

// SnapshotImportError is an error of ImportSnapshot with its SQLSTATE.
type SnapshotImportError struct {
	Code, Message string
}

func (e *SnapshotImportError) Error() string { return e.Message }

// ExportSnapshot publishes snap, the active snapshot of tx, and returns its
// name ("%08X-%08X-%d": procNumber, lxid, the number of the export). The
// exporter's own XID and its committed subtransactions join the in-progress
// list, so an importer does not see its writes (ExportSnapshot's addTopXid).
func (m *Manager) ExportSnapshot(tx Transaction, snap Snapshot, dbOid uint32, readOnly bool) (string, error) {
	procNum := int32(tx.Handle) - 1
	if procNum < 0 || int(procNum) >= len(m.procArray.slots) || m.procArray.slots[procNum].inTxn.Load() == 0 {
		return "", ErrUnknownTransaction
	}
	snap = snap.Clone()
	if tx.XID != storage.InvalidTransactionID {
		for _, x := range append([]storage.TransactionID{tx.XID}, m.SubxidsOf(tx.XID, true)...) {
			if !slices.Contains(snap.InProgress, x) {
				snap.InProgress = append(snap.InProgress, x)
			}
		}
	}
	e := &m.exports
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.byName == nil {
		e.byName, e.lxid, e.count = map[string]*exportedSnapshot{}, map[int32]uint32{}, map[int32]int{}
	}
	if _, ok := e.lxid[procNum]; !ok {
		e.next++
		e.lxid[procNum] = e.next
	}
	e.count[procNum]++
	name := fmt.Sprintf("%08X-%08X-%d", procNum, e.lxid[procNum], e.count[procNum])
	e.byName[name] = &exportedSnapshot{procNum: procNum, snap: snap, dbOid: dbOid, iso: tx.Isolation, readOnly: readOnly}
	return name, nil
}

// ImportSnapshot makes the snapshot exported as name tx's transaction
// snapshot, with ImportSnapshot's checks after the ones of its caller (no
// snapshot taken yet, a REPEATABLE READ or SERIALIZABLE transaction).
func (m *Manager) ImportSnapshot(tx Transaction, name string, dbOid uint32, readOnly bool) error {
	if strings.Trim(name, "0123456789ABCDEF-") != "" {
		return &SnapshotImportError{Code: "22023", Message: fmt.Sprintf("invalid snapshot identifier: \"%s\"", name)}
	}
	e := &m.exports
	e.mu.Lock()
	x := e.byName[name]
	e.mu.Unlock()
	if x == nil {
		return &SnapshotImportError{Code: "42704", Message: fmt.Sprintf("snapshot \"%s\" does not exist", name)}
	}
	if tx.Isolation == IsolationSerializable {
		if x.iso != IsolationSerializable {
			return &SnapshotImportError{Code: "0A000", Message: "a serializable transaction cannot import a snapshot from a non-serializable transaction"}
		}
		if x.readOnly && !readOnly {
			return &SnapshotImportError{Code: "0A000", Message: "a non-read-only serializable transaction cannot import a snapshot from a read-only transaction"}
		}
	}
	if x.dbOid != dbOid {
		return &SnapshotImportError{Code: "0A000", Message: "cannot import a snapshot from a different database"}
	}
	procNum := int32(tx.Handle) - 1
	if procNum < 0 || int(procNum) >= len(m.procArray.slots) {
		return ErrUnknownTransaction
	}
	s := &m.procArray.slots[procNum]
	if s.inTxn.Load() == 0 {
		return ErrUnknownTransaction
	}
	// SetTransactionSnapshot: the exporter, still running, holds the xmin
	// horizon; the importer now holds it too.
	snap := x.snap.Clone()
	s.snapMu.Lock()
	s.xmin.Store(min(s.xmin.Load(), uint64(snap.Xmin)))
	s.snapMu.Unlock()
	s.firstSnap = &snap
	s.pinnedSnap.Store(true)
	if tx.Isolation == IsolationSerializable {
		m.stampSerializableSnapshotSeqNo(tx.Handle)
	}
	return nil
}
