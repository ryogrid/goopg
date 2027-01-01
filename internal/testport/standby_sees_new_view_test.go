package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_GoopgStandbySeesViewCreatedAfterStart: a view (and a materialized
// view) created on the primary after a goopg standby has started is in the
// standby's pg_class and can be queried there, as on a PostgreSQL 18.3
// standby, whose relcache is invalidated by the replayed commit. M0150-0006
// found the standby without the view until a restart.
func TestPort_GoopgStandbySeesViewCreatedAfterStart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.AppendConf("wal_level = replica\n")
	primary.Start()
	primary.SafePSQL("postgres", "CREATE TABLE base (a int); INSERT INTO base VALUES (1), (2)")
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("bkp"), true)
	standby.Start()

	primary.SafePSQL("postgres", "CREATE VIEW v AS SELECT a * 10 AS b FROM base")
	primary.SafePSQL("postgres", "CREATE MATERIALIZED VIEW mv AS SELECT sum(a) AS s FROM base")
	lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	if !standby.PollQueryUntil("postgres", "SELECT pg_last_wal_replay_lsn() >= '"+lsn+"'::pg_lsn", "t") {
		t.Fatalf("the standby did not replay %s", lsn)
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT string_agg(relname || ':' || relkind::text, ',' ORDER BY relname) FROM pg_class WHERE relname IN ('v', 'mv')", "mv:m,v:v"},
		{"SELECT string_agg(b::text, ',' ORDER BY b) FROM v", "10,20"},
		{"SELECT s FROM mv", "3"},
		{"SELECT pg_get_viewdef('v'::regclass)", " SELECT (a * 10) AS b\n   FROM base;"},
	} {
		if !standby.PollQueryUntil("postgres", "SELECT ("+c.q+") IS NOT DISTINCT FROM $q$"+c.want+"$q$", "t") {
			got, _ := standby.PSQL("postgres", c.q)
			t.Errorf("on the standby: %s: %q, want %q", c.q, got, c.want)
		}
	}
}
