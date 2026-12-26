package autovacuum

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

// autovacuum_vacuum_max_threshold in the configuration file reaches
// relation_needs_vacanalyze: 100000000 by default, any value from 0 on is the
// limit, and -1 is none (M0122-0008).
func TestAutovacuumVacuumMaxThresholdFollowsPG(t *testing.T) {
	tbl := &catalog.Table{OID: 501, Stats: &catalog.TableStats{RowCount: 1_000_000_000, Pages: 1, Analyzed: true}}
	for _, tc := range []struct {
		set  string // "" = default
		dead int64
		want bool
	}{
		{"", 100_000_000, false},
		{"", 100_000_128, true},
		{"0", 1, true},
		{"-1", 100_000_128, false},
		{"5000", 5000, false},
		{"5000", 5001, true},
	} {
		r := misc.BuildDefaultRegistry()
		if tc.set != "" {
			if err := r.ApplyConfigEntries([]misc.ConfigEntry{{Name: "autovacuum_vacuum_max_threshold", Value: tc.set}}); err != nil {
				t.Fatal(err)
			}
		}
		l := NewLauncher(nil, nil, catalog.NewInMemory())
		l.GUCs = r
		ctx := l.newContext()
		executor.SetDeadRowsForTest(ctx, tbl.OID, tc.dead)
		if got := executor.AutovacuumNeeds(ctx, tbl, executor.FrozenIDs{XID: storage.InvalidTransactionID}).Vacuum; got != tc.want {
			t.Errorf("autovacuum_vacuum_max_threshold=%q with %d dead rows: %v", tc.set, tc.dead, got)
		}
	}
}
