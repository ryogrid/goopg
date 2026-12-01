package executor

import (
	"encoding/binary"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// Subscription statistics (pgstat_subscription.c). CREATE SUBSCRIPTION makes
// the entry and DROP SUBSCRIPTION removes it. Entries are written to the
// statistics file at a clean shutdown and thrown away by crash recovery, like
// every other kind. PG collects counts in the worker and flushes them later;
// goopg's are visible at once. M0149-0082a.

// subConflictTypes lists the conflict types in ConflictType order
// (conflict.h), the order of conflict_count and of the view's columns.
var subConflictTypes = [...]string{
	"insert_exists", "update_origin_differs", "update_exists", "update_missing",
	"delete_origin_differs", "delete_missing", "multiple_unique_conflicts",
}

// SubscriptionStats is PgStat_StatSubEntry.
type SubscriptionStats struct {
	ApplyErrors, SyncErrors int64
	Conflicts               [len(subConflictTypes)]int64
	Reset                   time.Time // zero: never reset
}

var subStats = struct {
	mu      sync.Mutex
	entries map[uint32]*SubscriptionStats
}{entries: map[uint32]*SubscriptionStats{}}

// createSubscriptionStats is pgstat_create_subscription: a new, zeroed entry.
func createSubscriptionStats(subOID uint32) {
	subStats.mu.Lock()
	subStats.entries[subOID] = &SubscriptionStats{}
	subStats.mu.Unlock()
}

// dropSubscriptionStats is pgstat_drop_subscription. The caller has already
// removed the subscription from the registry (reportSubscriptionStats).
func dropSubscriptionStats(subOID uint32) {
	subStats.mu.Lock()
	delete(subStats.entries, subOID)
	subStats.mu.Unlock()
}

// SubscriptionStatsFor is pgstat_fetch_stat_subscription. A subscription
// without an entry has zero statistics and ok = false.
func SubscriptionStatsFor(subOID uint32) (st SubscriptionStats, ok bool) {
	subStats.mu.Lock()
	defer subStats.mu.Unlock()
	if e := subStats.entries[subOID]; e != nil {
		return *e, true
	}
	return SubscriptionStats{}, false
}

// reportSubscriptionStats updates a subscription's entry. A missing entry
// (after a crash) is made again, but only while the subscription exists: a
// worker that is still stopping must not bring back what DROP SUBSCRIPTION
// removed. DROP removes the subscription first and the entry afterwards, under
// the lock held here, so the check cannot miss it.
func reportSubscriptionStats(ps *catalog.PubSub, subOID uint32, update func(*SubscriptionStats)) {
	if ps == nil || subOID == 0 {
		return
	}
	subStats.mu.Lock()
	defer subStats.mu.Unlock()
	e := subStats.entries[subOID]
	if e == nil {
		if _, ok := ps.LookupSubscriptionByOID(subOID); !ok {
			return
		}
		e = &SubscriptionStats{}
		subStats.entries[subOID] = e
	}
	update(e)
}

// ReportSubscriptionError is pgstat_report_subscription_error: a worker of
// the subscription failed, either while applying changes (isApply) or while
// synchronizing a table.
func ReportSubscriptionError(ps *catalog.PubSub, subOID uint32, isApply bool) {
	reportSubscriptionStats(ps, subOID, func(e *SubscriptionStats) {
		if isApply {
			e.ApplyErrors++
		} else {
			e.SyncErrors++
		}
	})
}

// reportSubscriptionConflict is pgstat_report_subscription_conflict.
func reportSubscriptionConflict(ps *catalog.PubSub, subOID uint32, kind string) {
	for i, name := range subConflictTypes {
		if name == kind {
			reportSubscriptionStats(ps, subOID, func(e *SubscriptionStats) { e.Conflicts[i]++ })
			return
		}
	}
}

// encode returns the entry as PgStat_StatSubEntry.
func (st *SubscriptionStats) encode() []byte {
	vals := append([]int64{st.ApplyErrors, st.SyncErrors}, st.Conflicts[:]...)
	vals = append(vals, timestampTz(st.Reset))
	b := make([]byte, 0, pgstatSubEntryLen)
	for _, v := range vals {
		b = binary.LittleEndian.AppendUint64(b, uint64(v))
	}
	return b
}

// decodeSubscriptionStats parses a PgStat_StatSubEntry.
func decodeSubscriptionStats(b []byte) *SubscriptionStats {
	get := func(i int) int64 { return int64(binary.LittleEndian.Uint64(b[i*8:])) }
	st := &SubscriptionStats{ApplyErrors: get(0), SyncErrors: get(1)}
	for i := range st.Conflicts {
		st.Conflicts[i] = get(2 + i)
	}
	st.Reset = fromTimestampTz(get(2 + len(st.Conflicts)))
	return st
}
