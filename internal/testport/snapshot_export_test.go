package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SnapshotExport: pg_export_snapshot() and SET TRANSACTION SNAPSHOT
// (snapmgr.c ExportSnapshot / ImportSnapshot), which pg_dump --jobs uses so
// that its workers read the leader's snapshot. The importer sees what the
// exporter saw — not a row committed since, nor the exporter's own
// uncommitted one — and the name is gone once the exporter ends. 002_pg_dump
// died at `pg_dump --jobs 2` ("function pg_export_snapshot does not exist").
// M0110-0001r; messages are PG 18.3's.
func TestPort_SnapshotExport(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "snapshotexport")
	n.Start()
	n.SafePSQL("postgres", "create table t(a int); insert into t values (1)")

	leader := n.BackgroundPSQL("postgres", true)
	defer leader.Quit()
	leader.QuerySafe("begin isolation level repeatable read")
	leader.QuerySafe("insert into t values (2)")
	name := strings.TrimSpace(leader.QuerySafe("select pg_export_snapshot()"))
	if !strings.HasSuffix(name, "-1") || len(name) != len("00000000-00000000-1") {
		t.Fatalf("snapshot name %q", name)
	}
	n.SafePSQL("postgres", "insert into t values (3)") // committed after the export

	got := n.SafePSQL("postgres", "begin isolation level repeatable read read only; set transaction snapshot '"+name+"'; select string_agg(a::text, ',' order by a) from t; commit")
	if got != "1" {
		t.Errorf("importer saw %q, want 1 (not the exporter's 2, not the later 3)", got)
	}
	for _, tc := range []struct{ sql, want string }{
		{"begin; set transaction snapshot '" + name + "'", "a snapshot-importing transaction must have isolation level SERIALIZABLE or REPEATABLE READ"},
		{"begin isolation level serializable; set transaction snapshot '" + name + "'", "a serializable transaction cannot import a snapshot from a non-serializable transaction"},
		{"begin isolation level repeatable read; select 1; set transaction snapshot '" + name + "'", "SET TRANSACTION SNAPSHOT must be called before any query"},
		{"begin isolation level repeatable read; set transaction snapshot 'zz'", `invalid snapshot identifier: "zz"`},
		{"begin; savepoint a; select pg_export_snapshot()", "cannot export a snapshot from a subtransaction"},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.sql, out, err, tc.want)
		}
	}
	leader.QuerySafe("commit")
	if out, err := n.PSQL("postgres", "begin isolation level repeatable read; set transaction snapshot '"+name+"'"); err == nil ||
		!strings.Contains(err.Error(), `snapshot "`+name+`" does not exist`) {
		t.Errorf("after the exporter committed: %q, %v", out, err)
	}
}
