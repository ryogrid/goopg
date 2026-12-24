package vacuum

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// FreezeAges are the settings that decide what a VACUUM freezes: of the command,
// the table or the server.
type FreezeAges struct {
	MinAge, TableAge, MaxAge                int64
	MultiMinAge, MultiTableAge, MultiMaxAge int64
}

// DefaultFreezeAges are the boot values of the settings.
func DefaultFreezeAges() FreezeAges {
	return FreezeAges{MinAge: 50_000_000, TableAge: 150_000_000, MaxAge: 200_000_000,
		MultiMinAge: 5_000_000, MultiTableAge: 150_000_000, MultiMaxAge: 400_000_000}
}

// Read takes over the settings that get finds.
func (a *FreezeAges) Read(get func(name string) (int64, bool)) {
	for name, to := range map[string]*int64{
		"vacuum_freeze_min_age":               &a.MinAge,
		"vacuum_freeze_table_age":             &a.TableAge,
		"autovacuum_freeze_max_age":           &a.MaxAge,
		"vacuum_multixact_freeze_min_age":     &a.MultiMinAge,
		"vacuum_multixact_freeze_table_age":   &a.MultiTableAge,
		"autovacuum_multixact_freeze_max_age": &a.MultiMaxAge,
	} {
		if v, ok := get(name); ok && v >= 0 {
			*to = v
		}
	}
}

// HeldBackHint goes with Cutoffs.Warnings.
const HeldBackHint = "Close open transactions soon to avoid wraparound problems.\n" +
	"You might also need to commit or roll back old prepared transactions, or drop stale replication slots."

// before returns next minus age, but nothing that is no normal id
// (vacuum_get_cutoffs).
func before(next uint32, age int64, first uint32) uint32 {
	return max(next-uint32(age), first)
}

// GetCutoffs is vacuum_get_cutoffs. relFrozenXID and relMinMXID are the table's
// values, and horizon its oldest xmin. aggressive says that the table is so old
// that a VACUUM must not skip what it could freeze.
func GetCutoffs(mgr *transam.Manager, mxs *multixact.Store, horizon storage.TransactionID, relFrozenXID storage.TransactionID, relMinMXID multixact.MultiXactId, ages FreezeAges) (cut Cutoffs, aggressive bool) {
	cut = Cutoffs{RelFrozenXID: relFrozenXID, RelMinMXID: relMinMXID, OldestXmin: horizon, OldestMxact: mgr.OldestMulti()}
	const firstXID, firstMulti = uint32(storage.FirstNormalTransactionID), uint32(multixact.FirstMultiXactId)
	nextXID, nextMulti := uint32(mgr.NextXID()), firstMulti
	if mxs != nil {
		nextMulti = uint32(mxs.Next())
		ages.MultiMaxAge = mxs.FreezeMaxAge(ages.MultiMaxAge)
	}
	if storage.XIDPrecedes(cut.OldestXmin, storage.TransactionID(before(nextXID, ages.MaxAge, firstXID))) {
		cut.Warnings = append(cut.Warnings, "cutoff for removing and freezing tuples is far in the past")
	}
	if multixact.Precedes(cut.OldestMxact, multixact.MultiXactId(before(nextMulti, ages.MultiMaxAge, firstMulti))) {
		cut.Warnings = append(cut.Warnings, "cutoff for freezing multixacts is far in the past")
	}
	cut.FreezeLimit = storage.TransactionID(before(nextXID, min(ages.MinAge, ages.MaxAge/2), firstXID))
	if storage.XIDPrecedes(cut.OldestXmin, cut.FreezeLimit) {
		cut.FreezeLimit = cut.OldestXmin
	}
	cut.MultiXactCutoff = multixact.MultiXactId(before(nextMulti, min(ages.MultiMinAge, ages.MultiMaxAge/2), firstMulti))
	if multixact.Precedes(cut.OldestMxact, cut.MultiXactCutoff) {
		cut.MultiXactCutoff = cut.OldestMxact
	}
	oldXID := storage.TransactionID(before(nextXID, min(ages.TableAge, ages.MaxAge*95/100), firstXID))
	oldMulti := multixact.MultiXactId(before(nextMulti, min(ages.MultiTableAge, ages.MultiMaxAge*95/100), firstMulti))
	aggressive = relFrozenXID < storage.FirstNormalTransactionID || relMinMXID == multixact.InvalidMultiXactId || !storage.XIDPrecedes(oldXID, relFrozenXID) || !multixact.Precedes(oldMulti, relMinMXID)
	return cut, aggressive
}
