package storage

import "testing"

// TestAbortedInsertIsDeadNotFrozen: a tuple whose inserter rolled back is
// pruned whatever the horizon, and neither freezing nor the all-visible test
// takes an xmin that is not known to have committed. P0-E15.
func TestAbortedInsertIsDeadNotFrozen(t *testing.T) {
	savedC, savedA := XidCommitted, XidAborted
	defer func() { XidCommitted, XidAborted = savedC, savedA }()
	const committed, aborted, unknown = 10, 11, 12
	XidCommitted = func(x TransactionID) bool { return x == committed }
	XidAborted = func(x TransactionID) bool { return x == aborted }
	page := func(xmins ...TransactionID) Page {
		p := make(Page, BlockSize)
		if err := InitPage(p); err != nil {
			t.Fatal(err)
		}
		for _, x := range xmins {
			if _, err := PageAddHeapTuple(p, NewHeapTuple(x, InvalidTransactionID, []byte("row"))); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}

	for _, tc := range []struct {
		name                  string
		xmins                 []TransactionID
		horizon               TransactionID
		dead, live            int
		allVisible, allFrozen bool
	}{
		{"committed", []TransactionID{committed}, 100, 0, 1, true, true},
		{"frozen", []TransactionID{FrozenTransactionID}, 100, 0, 1, true, true},
		{"aborted", []TransactionID{committed, aborted}, 100, 1, 1, false, false},
		{"aborted, above the horizon", []TransactionID{aborted}, 5, 1, 0, false, false},
		{"unknown", []TransactionID{committed, unknown}, 100, 0, 2, false, false},
	} {
		p := page(tc.xmins...)
		res, live, err := PageVacuumPrune(p, tc.horizon, false)
		if err != nil || len(res.Dead) != tc.dead || live != tc.live || res.ConflictHorizon != InvalidTransactionID {
			t.Errorf("%s: prune = %+v, live %d, %v; want %d dead, %d live", tc.name, res, live, err, tc.dead, tc.live)
		}
		fs, err := PageFreezeOldTuples(p, 100)
		if err != nil {
			t.Fatal(err)
		}
		for s := uint16(1); int(s) <= len(tc.xmins); s++ {
			if ht, err := PageGetHeapTuple(p, s); err == nil && tc.xmins[s-1] != committed && tc.xmins[s-1] != ht.Header.Xmin {
				t.Errorf("%s: xmin %d was frozen (%+v)", tc.name, tc.xmins[s-1], fs)
			}
		}
		if v, f := PageAllVisible(p, 100), PageAllFrozen(p, 100); v != tc.allVisible || f != tc.allFrozen {
			t.Errorf("%s: all-visible %v, all-frozen %v; want %v, %v", tc.name, v, f, tc.allVisible, tc.allFrozen)
		}
	}
}

// TestSetXmaxClearsHotUpdated: a delete after a rolled-back HOT update must not
// leave the bit that sends an index scan to the old new-version slot. P0-E15.
func TestSetXmaxClearsHotUpdated(t *testing.T) {
	p := make(Page, BlockSize)
	if err := InitPage(p); err != nil {
		t.Fatal(err)
	}
	if _, err := PageAddHeapTuple(p, NewHeapTuple(10, InvalidTransactionID, []byte("row"))); err != nil {
		t.Fatal(err)
	}
	if err := PageStampHotOldTuple(p, 1, 11, 0, 2); err != nil {
		t.Fatal(err)
	}
	if err := PageSetHeapTupleXmax(p, 1, 12); err != nil {
		t.Fatal(err)
	}
	if ht, err := PageGetHeapTuple(p, 1); err != nil || ht.Header.IsHotUpdated() {
		t.Errorf("HEAP_HOT_UPDATED still set (%v)", err)
	}
}
