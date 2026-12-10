package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery008FsmTruncation ports
// postgres/src/test/recovery/t/008_fsm_truncation.pl (M0149-0009): a
// standby replays a VACUUM that truncates the heap (and with it the FSM and
// VM forks), restarts from a restartpoint taken in between, and once
// promoted an INSERT guided by the replayed free space map must succeed —
// an FSM still naming truncated blocks made it fail.
func TestPort_Recovery008FsmTruncation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// M0149 C3: the all-goopg run plus both mixed pairings with PG 18.3.
	t.Run("all-goopg", func(t *testing.T) {
		primary := tapnode.NewGoopg(t, repo, "primary")
		runFsmTruncation(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, true)
		})
	})
	t.Run("pg18-primary-goopg-standby", func(t *testing.T) {
		primary := tapnode.NewPG(t, repo, "primary")
		runFsmTruncation(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, true)
		})
	})
	t.Run("goopg-primary-pg18-standby", func(t *testing.T) {
		primary := tapnode.NewGoopg(t, repo, "primary")
		runFsmTruncation(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupPG(t, repo, "standby", primary, bkp, true)
		})
	})
}

// runFsmTruncation is the body of 008_fsm_truncation.pl for one
// primary/standby pairing. $node->psql ignores errors, so the steps use
// PSQLExit and only the final INSERT's exit code is asserted.
func runFsmTruncation(t *testing.T, nodePrimary *tapnode.Node, standbyFromBackup func(bkp string) *tapnode.Node) {
	psql := func(n *tapnode.Node, sql string) int {
		t.Helper()
		_, stderr, rc := n.PSQLExit("postgres", sql)
		if rc != 0 {
			t.Logf("%s psql (rc %d): %s", n.Name(), rc, stderr)
		}
		return rc
	}

	nodePrimary.AppendConf("wal_log_hints = on")
	nodePrimary.AppendConf("max_prepared_transactions = 5")
	nodePrimary.AppendConf("autovacuum = off")
	nodePrimary.Start()

	bkp := nodePrimary.Backup("primary_backup")
	nodeStandby := standbyFromBackup(bkp)
	nodeStandby.Start()

	psql(nodePrimary, `
create table testtab (a int, b char(100));
insert into testtab select generate_series(1,1000), 'foo';
insert into testtab select generate_series(1,1000), 'foo';
delete from testtab where ctid > '(8,0)';
`)

	// Take a lock on the table to prevent following vacuum from truncating it
	psql(nodePrimary, `
begin;
lock table testtab in row share mode;
prepare transaction 'p1';
`)

	// Vacuum, update FSM without truncation
	psql(nodePrimary, "vacuum verbose testtab")

	// Force a checkpoint
	psql(nodePrimary, "checkpoint")

	// Now do some more insert/deletes, another vacuum to ensure full-page
	// writes are done
	psql(nodePrimary, `
insert into testtab select generate_series(1,1000), 'foo';
delete from testtab where ctid > '(8,0)';
vacuum verbose testtab;
`)

	// Ensure all buffers are now clean on the standby
	psql(nodeStandby, "checkpoint")

	// Release the lock, vacuum again which should lead to truncation
	psql(nodePrimary, `
rollback prepared 'p1';
vacuum verbose testtab;
`)

	psql(nodePrimary, "checkpoint")
	untilLSN := nodePrimary.SafePSQL("postgres", "SELECT pg_current_wal_lsn();")

	// Wait long enough for standby to receive and apply all WAL
	caughtup := "SELECT '" + untilLSN + "'::pg_lsn <= pg_last_wal_replay_lsn()"
	if !nodeStandby.PollQueryUntil("postgres", caughtup, "t") {
		t.Fatalf("Timed out while waiting for standby to catch up")
	}

	// Promote the standby
	nodeStandby.Promote()
	psql(nodeStandby, "checkpoint")

	// Restart to discard in-memory copy of FSM
	nodeStandby.Restart()

	// Insert should work on standby
	if rc := psql(nodeStandby, "insert into testtab select generate_series(1,1000), 'foo';"); rc != 0 {
		t.Errorf("not ok: INSERT succeeds with truncated relation FSM: psql exit %d, want 0", rc)
	}
	nodeStandby.Stop(tapnode.StopFast)
	nodePrimary.Stop(tapnode.StopFast)
}
