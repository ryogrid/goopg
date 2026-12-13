package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PhysicalSlotReservesOnlyOnRequest runs the same steps on goopg and
// on PG 18.3: a physical slot has no restart_lsn or wal_status until it
// reserves WAL, and safe_wal_size is NULL exactly while
// max_slot_wal_keep_size is negative, also after a reload and a restart.
// Its OUT parameters are also usable as columns in FROM.
// (M0149-0078a, M0149-0078j; recovery/t/019_replslot_limit.pl, assertions 1
// and 14.)
func TestPort_PhysicalSlotReservesOnlyOnRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server slot test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		node func(t *testing.T, name string) *tapnode.Node
	}{
		{"goopg", func(t *testing.T, n string) *tapnode.Node { return tapnode.NewGoopg(t, repo, n) }},
		{"pg18", func(t *testing.T, n string) *tapnode.Node { return tapnode.NewPG(t, repo, n) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := tc.node(t, "primary")
			node.AppendConf("wal_level = replica")
			node.Start()
			node.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('s_res', true)")
			node.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('s_un')")

			check := func(when, want string) {
				t.Helper()
				got := node.SafePSQL("postgres", "SELECT string_agg(concat_ws(':', slot_name, restart_lsn IS NULL, confirmed_flush_lsn IS NULL, coalesce(wal_status, 'null'), safe_wal_size IS NULL), ' ' ORDER BY slot_name) FROM pg_replication_slots")
				if got != want {
					t.Errorf("%s: %q, want %q", when, got, want)
				}
			}
			const unlimited = "s_res:f:t:reserved:t s_un:t:t:null:t"
			const limited = "s_res:f:t:reserved:f s_un:t:t:null:f"
			check("created", unlimited)

			// max_slot_wal_keep_size is PGC_SIGHUP: a reload applies it.
			reload := func(size string) {
				t.Helper()
				node.AppendConf("max_slot_wal_keep_size = " + size)
				node.Reload()
				if !node.PollQueryUntil("postgres", "SELECT current_setting('max_slot_wal_keep_size') = '"+size+"'", "t") {
					t.Fatalf("the reload to %s did not take effect", size)
				}
			}
			reload("100MB")
			if !node.PollQueryUntil("postgres", "SELECT bool_and(safe_wal_size IS NOT NULL) FROM pg_replication_slots", "t") {
				t.Fatal("safe_wal_size stayed NULL under a limit")
			}
			check("limited", limited)
			node.Restart()
			check("restarted with a limit", limited)
			reload("-1")
			if !node.PollQueryUntil("postgres", "SELECT bool_and(safe_wal_size IS NULL) FROM pg_replication_slots", "t") {
				t.Fatal("safe_wal_size stayed set without a limit")
			}
			check("unlimited again", unlimited)

			// In FROM, the function's OUT parameters are columns that can be
			// named, typed and renamed: 019 assertion 14 runs
			// SELECT pg_walfile_name(lsn) FROM pg_create_physical_replication_slot('s2', true).
			// M0149-0078j.
			for _, q := range []struct{ sql, want string }{
				{"SELECT slot_name, lsn IS NULL, pg_typeof(slot_name), pg_typeof(lsn) FROM pg_create_physical_replication_slot('s_from')", "s_from|t|name|pg_lsn"},
				{"SELECT length(pg_walfile_name(lsn)) FROM pg_create_physical_replication_slot('s_wf', true)", "24"},
				{"SELECT r.n FROM pg_create_physical_replication_slot('s_al', true) AS r(n, l) WHERE l IS NOT NULL", "s_al"},
			} {
				if got := node.SafePSQL("postgres", q.sql); got != q.want {
					t.Errorf("%s: %q, want %q", q.sql, got, q.want)
				}
			}
		})
	}
}
