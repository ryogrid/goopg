package vacuum

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// TestGetCutoffs pins vacuum_get_cutoffs. In a young cluster the limit is
// freeze_min_age transactions in the past, so nothing has to be frozen
// (review/260831-2 CP-3, P0-E15).
func TestGetCutoffs(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		nextXID, oldestXmin, relxid storage.TransactionID
		nextMulti, relmulti         multixact.MultiXactId
		minAge                      int64
		freezeLimit                 storage.TransactionID
		multiCutoff                 multixact.MultiXactId
		aggressive                  bool
	}{
		{"fresh cluster", 100, 90, 3, 5, 1, 50_000_000, 4_244_967_396, 4_289_967_301, false},
		{"just below the min age", 50_000_000, 40_000_000, 3, 5, 1, 50_000_000, 3, 4_289_967_301, false},
		{"mature cluster, no clamp", 60_000_000, 59_000_000, 3, 5, 1, 50_000_000, 10_000_000, 4_289_967_301, false},
		{"mature cluster, clamped to oldestXmin", 60_000_000, 5_000_000, 3, 5, 1, 50_000_000, 5_000_000, 4_289_967_301, false},
		{"short age", 1_000, 950, 3, 5, 1, 100, 900, 4_289_967_301, false},
		{"old relfrozenxid", 160_000_000, 160_000_000, 3, 5, 1, 50_000_000, 110_000_000, 4_289_967_301, true},
		{"old relminmxid", 100, 90, 3, 160_000_000, 1, 50_000_000, 4_244_967_396, 155_000_000, true},
		{"unknown relfrozenxid", 100, 90, 0, 5, 1, 50_000_000, 4_244_967_396, 4_289_967_301, true},
	} {
		mgr, mxs := transam.NewManager(), multixact.NewStoreAt(tc.nextMulti)
		mgr.SetNextXID(tc.nextXID)
		mgr.SetMultiXacts(mxs)
		ages := DefaultFreezeAges()
		ages.MinAge = tc.minAge
		cut, aggressive := GetCutoffs(mgr, mxs, tc.oldestXmin, tc.relxid, tc.relmulti, ages)
		if cut.FreezeLimit != tc.freezeLimit || cut.MultiXactCutoff != tc.multiCutoff || aggressive != tc.aggressive {
			t.Errorf("%s: %+v, aggressive %v; want FreezeLimit %d, MultiXactCutoff %d, aggressive %v", tc.name, cut, aggressive, tc.freezeLimit, tc.multiCutoff, tc.aggressive)
		}
		if cut.OldestMxact != tc.nextMulti {
			t.Errorf("%s: OldestMxact %d without a transaction, want %d", tc.name, cut.OldestMxact, tc.nextMulti)
		}
	}
}

// Something old that holds the cutoffs back is worth a warning.
func TestGetCutoffsWarnings(t *testing.T) {
	mgr := transam.NewManager()
	mgr.SetNextXID(300_000_000)
	for xmin, want := range map[storage.TransactionID]int{99_999_999: 1, 100_000_000: 0} {
		if cut, _ := GetCutoffs(mgr, nil, xmin, 3, 1, DefaultFreezeAges()); len(cut.Warnings) != want {
			t.Errorf("oldest xmin %d: warnings %q, want %d", xmin, cut.Warnings, want)
		}
	}
}
