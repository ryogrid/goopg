package executor

import (
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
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

// restoreSubscriptionStats is for a DROP SUBSCRIPTION that is rolled back.
func restoreSubscriptionStats(subOID uint32, st SubscriptionStats) {
	subStats.mu.Lock()
	subStats.entries[subOID] = &st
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

// resetSubscriptionStats is pgstat_reset for one subscription: it zeroes the
// entry and stamps its reset time. Without an entry it does nothing.
func resetSubscriptionStats(subOID uint32, now time.Time) {
	subStats.mu.Lock()
	defer subStats.mu.Unlock()
	if e := subStats.entries[subOID]; e != nil {
		*e = SubscriptionStats{Reset: now}
	}
}

// resetAllSubscriptionStats is pgstat_reset_of_kind(PGSTAT_KIND_SUBSCRIPTION):
// every entry gets the same reset time.
func resetAllSubscriptionStats(now time.Time) {
	subStats.mu.Lock()
	defer subStats.mu.Unlock()
	for _, e := range subStats.entries {
		*e = SubscriptionStats{Reset: now}
	}
}

// procOIDStatResetSubscriptionStats is pg_stat_reset_subscription_stats.
const procOIDStatResetSubscriptionStats = 6232

// evalPgStatResetSubscriptionStats is pg_stat_reset_subscription_stats(oid)
// (pgstatfuncs.c): NULL resets every subscription and OID 0 is an error. PG
// checks EXECUTE, which is revoked from PUBLIC, before it evaluates the
// argument (ExecInitFunc). The reset is not undone by a rollback.
// M0149-0082c.
func evalPgStatResetSubscriptionStats(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 1 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(),
			Message: "function pg_stat_reset_subscription_stats does not exist"}
	}
	if err := checkRevokedFunctionExecute(ctx, procOIDStatResetSubscriptionStats, "pg_stat_reset_subscription_stats"); err != nil {
		return Datum{}, err
	}
	d, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	// PgStat times have microsecond resolution (TimestampTz).
	now := time.Now().Truncate(time.Microsecond)
	if d.IsNull() {
		resetAllSubscriptionStats(now)
		return NewStringDatum(""), nil
	}
	pos := x.Args[0].Pos()
	if d.Kind == KindInt {
		pos = 0 // a run-time cast; only a literal's input error has a position
	}
	if d, err = evalCast(d, "oid", pos, ctx); err != nil {
		return Datum{}, err
	}
	subOID := uint32(d.Int)
	if subOID == 0 {
		return Datum{}, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid subscription OID %d", subOID)}
	}
	resetSubscriptionStats(subOID, now)
	return NewStringDatum(""), nil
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
