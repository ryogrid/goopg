package transam

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// A version that this transaction wrote and updated while others had it locked has a
// MultiXactId as its xmax, which can also be the number of this transaction.
func TestOwnVersionWithMultiXmax(t *testing.T) {
	const own, other = 100, 90
	mxs := multixact.NewStore()
	create := func(members ...multixact.Member) storage.TransactionID {
		id, err := mxs.CreateFromMembers(members)
		if err != nil {
			t.Fatal(err)
		}
		return storage.TransactionID(id)
	}
	locker := multixact.Member{Xid: other, Status: multixact.StatusForKeyShare}
	updated := create(locker, multixact.Member{Xid: own, Status: multixact.StatusNoKeyUpdate})
	rolledBack := create(locker, multixact.Member{Xid: other + 1, Status: multixact.StatusNoKeyUpdate})
	locked := create(locker, multixact.Member{Xid: other + 1, Status: multixact.StatusForKeyShare})
	const isMulti = storage.HeapXmaxIsMulti | storage.HeapXmaxKeyShrLock
	for _, tc := range []struct {
		name       string
		xmax, self storage.TransactionID
		infomask   uint16
		cid        storage.TransactionID
		curcid     storage.CommandId
		want       bool
	}{
		{"updated by an earlier command", updated, own, isMulti, 1, 2, false},
		{"locked", locked, own, isMulti | storage.HeapXmaxLockOnly, 1, 2, true},
		{"locked, written by this command", locked, own, isMulti | storage.HeapXmaxLockOnly, 2, 2, false},
		{"updated by a subtransaction that rolled back", rolledBack, own, isMulti, 1, 2, true},
		{"the same, and the multi has the number of this transaction", rolledBack, rolledBack, isMulti, 1, 2, true},
	} {
		h := storage.HeapTupleHeader{Xmin: tc.self, Xmax: tc.xmax, Infomask: tc.infomask, Xvac: tc.cid}
		if got := TupleVisible(h, Snapshot{}, tc.self, tc.curcid, nil, mxs); got != tc.want {
			t.Errorf("TupleVisible: %s: %t", tc.name, got)
		}
		if got := TupleVisibleSubxact(h, Snapshot{}, tc.self, NoSubxacts{}, tc.curcid, nil, mxs); got != tc.want {
			t.Errorf("TupleVisibleSubxact: %s: %t", tc.name, got)
		}
	}
}
