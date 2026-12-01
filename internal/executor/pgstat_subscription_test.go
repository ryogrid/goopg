package executor

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// TestSubscriptionStatsEntry pins the life of a subscription's statistics
// entry: made by CREATE, counted by type, visible to pg_stat_have_stats until
// DROP, and not brought back by a worker that reports after the drop. An entry
// lost in a crash is made again by the next report. M0149-0082a.
func TestSubscriptionStatsEntry(t *testing.T) {
	ps := catalog.NewPubSub()
	sub, err := ps.CreateSubscription("s", "host=remote", []string{"p"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer dropSubscriptionStats(sub.OID)
	have := func(when string, dboid uint32, want bool) {
		t.Helper()
		if got, err := haveStats("subscription", dboid, uint64(sub.OID)); err != nil || got != want {
			t.Errorf("%s: pg_stat_have_stats(dboid %d) = %v, %v; want %v", when, dboid, got, err, want)
		}
	}
	have("before CREATE", 0, false)
	createSubscriptionStats(sub.OID)
	have("after CREATE", 0, true)
	have("after CREATE", 5, false) // subscriptions are shared objects

	ReportSubscriptionError(ps, sub.OID, true)
	ReportSubscriptionError(ps, sub.OID, false)
	ReportSubscriptionError(ps, sub.OID, false)
	for i, kind := range subConflictTypes {
		for n := 0; n <= i; n++ {
			reportSubscriptionConflict(ps, sub.OID, kind)
		}
	}
	want := SubscriptionStats{ApplyErrors: 1, SyncErrors: 2, Conflicts: [7]int64{1, 2, 3, 4, 5, 6, 7}}
	if got, ok := SubscriptionStatsFor(sub.OID); !ok || got != want {
		t.Errorf("stats = %+v, %v; want %+v", got, ok, want)
	}

	// After a crash, the next report makes the entry again.
	dropSubscriptionStats(sub.OID)
	ReportSubscriptionError(ps, sub.OID, true)
	if got, ok := SubscriptionStatsFor(sub.OID); !ok || got != (SubscriptionStats{ApplyErrors: 1}) {
		t.Errorf("after a lost entry: %+v, %v", got, ok)
	}

	// DROP SUBSCRIPTION removes the subscription, then its entry.
	if err := ps.DropSubscription("s"); err != nil {
		t.Fatal(err)
	}
	dropSubscriptionStats(sub.OID)
	ReportSubscriptionError(ps, sub.OID, true)
	reportSubscriptionConflict(ps, sub.OID, "insert_exists")
	have("a report after DROP", 0, false)
}

// TestSubscriptionStatsFile: the entry has PgStat_StatSubEntry's layout,
// survives a clean shutdown through pg_stat/pgstat.stat, and is discarded by
// crash recovery. M0149-0082a.
func TestSubscriptionStatsFile(t *testing.T) {
	dir := t.TempDir()
	defer resetAllCumulativeStats()
	const oid = 16999
	want := SubscriptionStats{ApplyErrors: 11, SyncErrors: 12, Conflicts: [7]int64{1, 2, 3, 4, 5, 6, 7},
		Reset: time.Date(2026, 1, 2, 3, 4, 5, 678901000, time.UTC)}

	b := want.encode()
	if len(b) != pgstatSubEntryLen {
		t.Fatalf("entry is %d bytes, want %d", len(b), pgstatSubEntryLen)
	}
	for i, v := range []int64{11, 12, 1, 2, 3, 4, 5, 6, 7, timestampTz(want.Reset)} {
		if got := int64(binary.LittleEndian.Uint64(b[i*8:])); got != v {
			t.Errorf("field %d = %d, want %d", i, got, v)
		}
	}

	set := func() {
		subStats.mu.Lock()
		e := want
		subStats.entries = map[uint32]*SubscriptionStats{oid: &e}
		subStats.mu.Unlock()
	}
	set()
	WritePgStatFile(dir)
	resetAllCumulativeStats()
	if _, ok := SubscriptionStatsFor(oid); ok {
		t.Fatal("the reset kept the entry")
	}
	RestorePgStatFile(dir)
	if got, ok := SubscriptionStatsFor(oid); !ok || !got.Reset.Equal(want.Reset) ||
		got.ApplyErrors != 11 || got.SyncErrors != 12 || got.Conflicts != want.Conflicts {
		t.Errorf("after a clean restart: %+v, %v", got, ok)
	}

	set()
	WritePgStatFile(dir)
	DiscardPgStatFile(dir)
	if _, ok := SubscriptionStatsFor(oid); ok {
		t.Error("crash recovery kept the entry")
	}
	if _, err := os.Stat(filepath.Join(dir, pgstatStatFile)); !os.IsNotExist(err) {
		t.Errorf("the statistics file is still there (err %v)", err)
	}
}
