package vacuum

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// TestFreezePage pins heap_prepare_freeze_tuple and FreezeMultiXactId: what
// becomes of a tuple, and which ids the page has after it.
func TestFreezePage(t *testing.T) {
	const (
		aborted, lost  = 50, 51 // lost has no status
		running        = 150    // so is everything from 200 on
		horizon, limit = 140, 100
	)
	mxs := multixact.NewStoreAt(10)
	multi := func(m ...multixact.Member) storage.TransactionID {
		id, err := mxs.CreateFromMembers(m)
		if err != nil {
			t.Fatal(err)
		}
		return storage.TransactionID(id)
	}
	m := func(xid storage.TransactionID, st multixact.Status) multixact.Member {
		return multixact.Member{Xid: xid, Status: st}
	}
	const share, update = multixact.StatusForShare, multixact.StatusUpdate
	oldLocks := multi(m(20, share), m(30, share))
	oldUpdate := multi(m(20, share), m(180, update)) // committed after the horizon
	oldAborted := multi(m(20, share), m(aborted, update))
	oldestMulti := mxs.Next()
	runs := multi(m(20, share), m(running, share), m(250, share))
	young := multi(m(141, share), m(running, share))
	after := mxs.Next()
	const (
		frozen   = storage.HeapXminFrozen
		lock     = storage.HeapXmaxLockOnly | storage.HeapXmaxExclLock
		multiBit = storage.HeapXmaxIsMulti
		invalid  = storage.HeapXmaxInvalid
	)
	keep := storage.TransactionID(0xFFFFFFFF)
	for _, tc := range []struct {
		name                   string
		xmin, xmax             storage.TransactionID
		infomask               uint16
		wantXmax               storage.TransactionID // keep: the tuple stays as it is
		wantMask               uint16
		oldestXID, oldestMulti uint32
	}{
		{"old", 60, 0, invalid, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"not so old", 120, 0, invalid, keep, 0, 120, uint32(oldestMulti)},
		{"frozen", 60, 0, frozen | invalid, keep, 0, horizon, uint32(oldestMulti)},
		{"frozen by an old goopg", 2, 0, invalid, keep, 0, horizon, uint32(oldestMulti)},
		{"before the wraparound", 0xFFFFFFF0, 0, invalid, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"rolled back", aborted, 0, invalid, keep, 0, aborted, uint32(oldestMulti)},
		{"status not known", lost, 0, invalid, keep, 0, lost, uint32(oldestMulti)},
		{"deleted a short time ago", 60, 145, 0, 145, frozen, horizon, uint32(oldestMulti)},
		{"deletion rolled back", 60, aborted, 0, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"locked once", 60, 70, lock, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"old lockers", 60, oldLocks, multiBit | lock, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"old multi, updated a short time ago", 60, oldUpdate, multiBit, 180, frozen | storage.HeapXmaxCommitted, horizon, uint32(oldestMulti)},
		{"old multi, update rolled back", 60, oldAborted, multiBit, 0, frozen | invalid, horizon, uint32(oldestMulti)},
		{"young multi", 120, young, multiBit | lock, keep, 0, 120, uint32(oldestMulti)},
		{"multi that is not known", 60, 7, multiBit, 7, frozen | multiBit, horizon, 7},
	} {
		page := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(page); err != nil {
			t.Fatal(err)
		}
		tup := storage.NewHeapTuple(tc.xmin, tc.xmax, []byte("row"))
		tup.Header.Infomask = tc.infomask
		if _, err := storage.PageAddHeapTuple(page, tup); err != nil {
			t.Fatal(err)
		}
		f := &freezer{
			cut:     Cutoffs{OldestXmin: horizon, OldestMxact: oldestMulti, FreezeLimit: limit, MultiXactCutoff: oldestMulti},
			mxs:     mxs,
			running: func(x storage.TransactionID) bool { return x == running || x >= 200 },
			committed: func(x storage.TransactionID) bool {
				return x != aborted && x != lost && x != running && x < 200 || x > 1<<31
			},
		}
		slots, left, err := f.freezePage(page)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := storage.PageGetHeapTuple(page, 1)
		if err != nil {
			t.Fatal(err)
		}
		if tc.wantXmax == keep {
			if tc.wantXmax, tc.wantMask = tc.xmax, tc.infomask; len(slots) != 0 {
				t.Errorf("%s: frozen", tc.name)
			}
		}
		if h := got.Header; h.Xmin != tc.xmin || h.Xmax != tc.wantXmax || h.Infomask != tc.wantMask {
			t.Errorf("%s: xmin %d, xmax %d, infomask %#x; want %d, %d, %#x", tc.name, h.Xmin, h.Xmax, h.Infomask, tc.xmin, tc.wantXmax, tc.wantMask)
		}
		if uint32(left.xid) != tc.oldestXID || uint32(left.multi) != tc.oldestMulti {
			t.Errorf("%s: oldest ids %d and %d, want %d and %d", tc.name, left.xid, left.multi, tc.oldestXID, tc.oldestMulti)
		}
	}
	if mxs.Next() != after {
		t.Errorf("%d MultiXactIds were made", mxs.Next()-after)
	}

	// A lock that is still held stays, in a new multi without the old members.
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	tup := storage.NewHeapTuple(60, runs, []byte("row"))
	tup.Header.Infomask = multiBit | lock
	if _, err := storage.PageAddHeapTuple(page, tup); err != nil {
		t.Fatal(err)
	}
	f := &freezer{cut: Cutoffs{OldestXmin: horizon, OldestMxact: oldestMulti, FreezeLimit: limit, MultiXactCutoff: oldestMulti}, mxs: mxs,
		running: func(x storage.TransactionID) bool { return x >= running }}
	if _, left, err := f.freezePage(page); err != nil || left.xid != horizon || left.multi != oldestMulti {
		t.Errorf("held lock: oldest ids %+v, %v", left, err)
	}
	got, err := storage.PageGetHeapTuple(page, 1)
	if err != nil {
		t.Fatal(err)
	}
	members, _ := mxs.Members(multixact.MultiXactId(got.Header.Xmax))
	if len(members) != 2 || members[0].Xid != running || members[1].Xid != 250 {
		t.Errorf("held lock: xmax %d with members %v", got.Header.Xmax, members)
	}
}
