package xlog

import (
	"encoding/binary"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestReplayedCatalogChange: the commit that makes a change of the catalogs
// visible refreshes the catalog of a standby, not the next one in the WAL.
func TestReplayedCatalogChange(t *testing.T) {
	sr := &StreamReplayer{}
	sr.SetCatalogReplayHook(100, func() {})
	change := func(xid uint32, rel storage.RelFileNode) {
		sr.noteCatalogBlocks(Record{XLog: &XLogDecodedRecord{Header: XLogRecord{XID: xid}, Blocks: []XLogBlockRef{{Rel: rel}}}})
	}
	ends := func(xid storage.TransactionID, invals, committed bool, sub ...storage.TransactionID) bool {
		t.Helper()
		main := make([]byte, 8)
		main = binary.LittleEndian.AppendUint32(main, map[bool]uint32{true: xactXinfoHasInvals}[invals]|map[bool]uint32{true: xactXinfoHasSubxacts}[len(sub) > 0])
		main = appendXactSubxacts(main, sub)
		x := &XLogDecodedRecord{Header: XLogRecord{Rmid: RmgrXact, Info: xlogXactCommit | xlogXactHasInfo}, MainData: append(main, 0, 0, 0, 0)}
		return sr.changedCatalogs(Record{XLog: x}, xid, committed)
	}
	change(101, storage.RelFileNode{DBOid: 5, RelOid: 1259})
	change(102, storage.RelFileNode{DBOid: 5, RelOid: 16384})
	change(103, storage.RelFileNode{DBOid: 0, RelOid: 1260})
	change(105, storage.RelFileNode{DBOid: 5, RelOid: 2610})
	if ends(102, false, true) {
		t.Error("a change of a user relation counts")
	}
	if !ends(101, false, true) {
		t.Error("the commit after another one does not count")
	}
	if ends(101, false, true) {
		t.Error("a transaction counts twice")
	}
	if ends(103, false, false) || ends(103, false, true) {
		t.Error("an aborted transaction counts")
	}
	if !ends(104, false, true, 105) {
		t.Error("a subtransaction does not count")
	}
	if !ends(106, true, true) {
		t.Error("the invalidations of the commit record do not count")
	}
	if !ends(99, false, true) {
		t.Error("a transaction from before the start does not count")
	}
	change(0, storage.RelFileNode{DBOid: 5, RelOid: 2610})
	if !ends(107, false, true) {
		t.Error("a change in place does not count")
	}
}
