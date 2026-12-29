package testport

import (
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SlotWALAvailability runs the same steps on goopg and on PG 18.3 and
// checks wal_status and safe_wal_size as a slot falls behind: reserved, then
// extended (kept by max_slot_wal_keep_size beyond max_wal_size), unreserved
// (past the limit, not yet removed) and lost after a checkpoint. The limits
// are set by reload, as recovery/t/019_replslot_limit.pl does. M0149-0078b.
func TestPort_SlotWALAvailability(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server slot test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		node func(t *testing.T, name string) *tapnode.Node
	}{
		{"goopg", func(t *testing.T, n string) *tapnode.Node {
			return tapnode.NewGoopg(t, repo, n, "--wal-segsize=1")
		}},
		{"pg18", func(t *testing.T, n string) *tapnode.Node {
			return tapnode.NewPG(t, repo, n, "--wal-segsize=1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := tc.node(t, "primary")
			for _, l := range []string{"min_wal_size = 2MB", "max_wal_size = 4MB", "checkpoint_timeout = 1h", "autovacuum = off"} {
				node.AppendConf(l)
			}
			node.Start()
			P := func(sql string) string { t.Helper(); return node.SafePSQL("postgres", sql) }
			// state returns wal_status and the sign of safe_wal_size (null,
			// positive, or not positive).
			state := func() string {
				t.Helper()
				out := strings.SplitN(P("SELECT wal_status, coalesce(safe_wal_size::text, 'null') FROM pg_replication_slots WHERE slot_name = 'rep1'"), "|", 2)
				if len(out) != 2 {
					t.Fatalf("no slot row: %q", out)
				}
				if out[1] == "null" {
					return out[0] + "|null"
				}
				n, err := strconv.ParseInt(out[1], 10, 64)
				if err != nil {
					t.Fatalf("safe_wal_size %q: %v", out[1], err)
				}
				if n > 0 {
					return out[0] + "|positive"
				}
				return out[0] + "|not-positive"
			}
			check := func(step, want string) {
				t.Helper()
				if got := state(); got != want {
					t.Errorf("%s: %s, want %s", step, got, want)
				}
			}
			reload := func(sql string) {
				t.Helper()
				P(sql + "; SELECT pg_reload_conf()")
			}

			P("SELECT pg_create_physical_replication_slot('rep1', true)")
			check("created", "reserved|null")
			reload("ALTER SYSTEM SET max_slot_wal_keep_size = '6MB'")
			if !node.PollQueryUntil("postgres", "SELECT safe_wal_size IS NOT NULL FROM pg_replication_slots WHERE slot_name = 'rep1'", "t") {
				t.Fatal("safe_wal_size stayed NULL after the reload")
			}
			check("limit 6MB", "reserved|positive")
			// A WAL switch requests a checkpoint, also in PostgreSQL, if it is far
			// enough from the last one for max_wal_size. That would run at the
			// same time as the queries below and invalidate the slot.
			maxWALSize := func(v string) {
				t.Helper()
				reload("ALTER SYSTEM SET max_wal_size = '" + v + "'")
				if !node.PollQueryUntil("postgres", "SHOW max_wal_size", v) {
					t.Fatalf("max_wal_size did not become %s", v)
				}
			}
			maxWALSize("1GB")
			node.AdvanceWAL(6)
			maxWALSize("4MB")
			check("6 segments behind", "extended|positive")
			maxWALSize("1GB")
			node.AdvanceWAL(1)
			maxWALSize("4MB")
			check("7 segments behind", "unreserved|not-positive")
			// safe_wal_size is a bigint: 019 compares it with an integer.
			if got := P("SELECT pg_typeof(safe_wal_size), safe_wal_size <= 0 FROM pg_replication_slots WHERE slot_name = 'rep1'"); got != "bigint|t" {
				t.Errorf("safe_wal_size type and sign: %q, want bigint|t", got)
			}
			P("CHECKPOINT")
			check("after a checkpoint", "lost|null")
		})
	}
}
