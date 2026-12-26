package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// goopg as a standby of PostgreSQL decodes PostgreSQL's records. Some of them
// goopg itself does not write: an update that is not HOT as one record, the rows
// of a COPY in one record, and the old key of a delete.
func TestLogicalDecodingOfPGPrimary(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewPG(t, repo, "primary")
	primary.AppendConf("wal_level = logical\nautovacuum = off")
	primary.Start()
	primary.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY, b text); CREATE INDEX ON t (b);"+
		"INSERT INTO t VALUES (1, 'one'), (2, 'two'); SELECT pg_create_physical_replication_slot('phys')")
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("b"), true)
	standby.AppendConf("primary_slot_name = 'phys'\nhot_standby_feedback = on")
	standby.Start()
	standby.CreateLogicalSlotOnStandby(primary, "s", "postgres")

	step := func(name, sql, want string) {
		t.Helper()
		primary.SafePSQL("postgres", sql)
		lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
		if !standby.PollQueryUntil("postgres", "SELECT pg_last_wal_replay_lsn() >= '"+lsn+"'", "t") {
			t.Fatalf("%s: the standby did not replay it", name)
		}
		got := standby.SafePSQL("postgres", "SELECT data FROM pg_logical_slot_get_changes('s', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1') WHERE data LIKE 'table%'")
		if got != want {
			t.Errorf("%s: decoded\n%s\nwant\n%s", name, got, want)
		}
	}
	const p = "table public.t: "
	step("update of an indexed column", "UPDATE t SET b = 'uno' WHERE a = 1", p+"UPDATE: a[integer]:1 b[text]:'uno'")
	step("update of the key", "UPDATE t SET a = 20 WHERE a = 2", p+"UPDATE: old-key: a[integer]:2 new-tuple: a[integer]:20 b[text]:'two'")
	step("update to another page", "ALTER TABLE t ALTER b SET STORAGE PLAIN; UPDATE t SET b = repeat('x', 2000) WHERE a = 1; UPDATE t SET b = repeat('y', 2500)",
		p+"UPDATE: a[integer]:1 b[text]:'"+strings.Repeat("x", 2000)+"'\n"+
			p+"UPDATE: a[integer]:20 b[text]:'"+strings.Repeat("y", 2500)+"'\n"+
			p+"UPDATE: a[integer]:1 b[text]:'"+strings.Repeat("y", 2500)+"'")
	step("copy", "COPY t FROM STDIN;\n30\tcopied\n31\tcopied too\n\\.\n", p+"INSERT: a[integer]:30 b[text]:'copied'\n"+p+"INSERT: a[integer]:31 b[text]:'copied too'")
	step("insert on conflict", "INSERT INTO t VALUES (40, 'new'), (30, 'new') ON CONFLICT (a) DO UPDATE SET b = 'conflict'",
		p+"INSERT: a[integer]:40 b[text]:'new'\n"+p+"UPDATE: a[integer]:30 b[text]:'conflict'")
	step("delete", "DELETE FROM t WHERE a = 40", p+"DELETE: a[integer]:40")
}
