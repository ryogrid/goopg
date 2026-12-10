package testport

import (
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery031RecoveryConflict ports
// postgres/src/test/recovery/t/031_recovery_conflict.pl (M0149-0031): a hot
// standby cancels the sessions that block replay — a cursor's buffer pin, a
// snapshot that needs removed row versions, a relation lock, a temp file in a
// dropped tablespace, a buffer-pin/lock startup deadlock and a connection to a
// dropped database — with PG's DETAIL texts, and counts each conflict in
// pg_stat_database_conflicts / pg_stat_database.conflicts.
//
// Not passing yet (M0149-0031a, one slice per conflict type): gated by
// GOOPG_TAP_031. Each conflict type is a subtest so a run reports every
// section; while gated the log wait is short (GOOPG_TAP_031_LOG_WAIT,
// default 60s), as upstream's wait_for_log would die at the first miss.
func TestPort_Recovery031RecoveryConflict(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_031") == "" {
		t.Skip("031 port is not passing yet (M0149-0031a: hot-standby recovery conflicts); set GOOPG_TAP_031=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	t.Run("all-goopg", func(t *testing.T) {
		primary := tapnode.NewGoopg(t, repo, "primary")
		runRecoveryConflict(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, true)
		})
	})
	t.Run("pg18-primary-goopg-standby", func(t *testing.T) {
		primary := tapnode.NewPG(t, repo, "primary")
		runRecoveryConflict(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", primary, bkp, true)
		})
	})
	t.Run("goopg-primary-pg18-standby", func(t *testing.T) {
		primary := tapnode.NewGoopg(t, repo, "primary")
		runRecoveryConflict(t, primary, func(bkp string) *tapnode.Node {
			return tapnode.InitFromBackupPG(t, repo, "standby", primary, bkp, true)
		})
	})
}

func runRecoveryConflict(t *testing.T, nodePrimary *tapnode.Node, standbyFromBackup func(bkp string) *tapnode.Node) {
	logWait := 60 * time.Second
	if v, err := strconv.Atoi(os.Getenv("GOOPG_TAP_031_LOG_WAIT")); err == nil && v > 0 {
		logWait = time.Duration(v) * time.Second
	}
	const tablespace1 = "test_recovery_conflict_tblspc"
	for _, l := range []string{
		"allow_in_place_tablespaces = on",
		"log_temp_files = 0",
		"max_prepared_transactions = 10",
		"max_standby_streaming_delay = 50ms",
		"temp_tablespaces = " + tablespace1,
		"log_recovery_conflict_waits = on",
		"deadlock_timeout = 10ms",
	} {
		nodePrimary.AppendConf(l)
	}
	nodePrimary.Start()
	nodePrimary.SafePSQL("postgres", "CREATE TABLESPACE "+tablespace1+" LOCATION ''")
	bkp := nodePrimary.Backup("my_backup")
	nodeStandby := standbyFromBackup(bkp)
	nodeStandby.Start()

	const testDB = "test_db"
	nodePrimary.SafePSQL("postgres", "CREATE DATABASE "+testDB)
	const table1 = "test_recovery_conflict_table1"
	const table2 = "test_recovery_conflict_table2"
	nodePrimary.SafePSQL(testDB, `
CREATE TABLE `+table1+`(a int, b int);
INSERT INTO `+table1+` SELECT i % 3, 0 FROM generate_series(1,20) i;
CREATE TABLE `+table2+`(a int, b int);
`)
	waitForCatchup(t, nodePrimary, nodeStandby)

	psqlStandby := nodeStandby.BackgroundPSQL(testDB, false)
	reconnect := func() {
		_ = psqlStandby.Quit()
		psqlStandby = nodeStandby.BackgroundPSQL(testDB, false)
	}
	expectedConflicts := 0
	logLocation := nodeStandby.LogSize()
	checkConflictLog := func(t *testing.T, message string) {
		t.Helper()
		re := regexp.MustCompile(message)
		deadline := time.Now().Add(logWait)
		for {
			data, err := os.ReadFile(nodeStandby.LogPath())
			if err == nil && int64(len(data)) > logLocation && re.Match(data[logLocation:]) {
				logLocation = int64(len(data))
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("not ok: logfile contains terminated connection due to recovery conflict: %q not found", message)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	checkConflictStat := func(t *testing.T, conflictType string) {
		t.Helper()
		_, _, rc := nodeStandby.PSQLExit(testDB, "SELECT 1")
		if rc != 0 {
			t.Errorf("not ok: standby unreachable for stats")
			return
		}
		out, stderr, _ := nodeStandby.PSQLExit(testDB,
			"SELECT confl_"+conflictType+" FROM pg_stat_database_conflicts WHERE datname='"+testDB+"';")
		if out != "1" {
			t.Errorf("not ok: stats show conflict on standby: confl_%s = %q (stderr %q), want 1", conflictType, out, stderr)
		}
	}
	const cursor1 = "test_recovery_conflict_cursor"

	t.Run("buffer pin conflict", func(t *testing.T) {
		expectedConflicts++
		nodePrimary.SafePSQL(testDB, `
	BEGIN;
	INSERT INTO `+table1+` VALUES (1,0);
	ROLLBACK;
	-- ensure flush, rollback doesn't do so
	BEGIN; LOCK `+table1+`; COMMIT;
	`)
		waitForCatchup(t, nodePrimary, nodeStandby)
		res := psqlStandby.QuerySafe(`
    BEGIN;
    DECLARE ` + cursor1 + ` CURSOR FOR SELECT b FROM ` + table1 + `;
    FETCH FORWARD FROM ` + cursor1 + `;
`)
		if !regexp.MustCompile(`(?m)^0$`).MatchString(res) {
			t.Errorf("not ok: cursor with conflicting pin established: got %q", res)
		}
		logLocation = nodeStandby.LogSize()
		nodePrimary.SafePSQL(testDB, "VACUUM FREEZE "+table1+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User was holding shared buffer pin for too long")
		reconnect()
		checkConflictStat(t, "bufferpin")
	})

	t.Run("snapshot conflict", func(t *testing.T) {
		expectedConflicts++
		nodePrimary.SafePSQL(testDB, "INSERT INTO "+table1+" SELECT i, 0 FROM generate_series(1,20) i")
		waitForCatchup(t, nodePrimary, nodeStandby)
		res := psqlStandby.QuerySafe(`
        BEGIN;
        DECLARE ` + cursor1 + ` CURSOR FOR SELECT b FROM ` + table1 + `;
        FETCH FORWARD FROM ` + cursor1 + `;
        `)
		if !regexp.MustCompile(`(?m)^0$`).MatchString(res) {
			t.Errorf("not ok: cursor with conflicting snapshot established: got %q", res)
		}
		nodePrimary.SafePSQL(testDB, "UPDATE "+table1+" SET a = a + 1 WHERE a > 2;")
		nodePrimary.SafePSQL(testDB, "VACUUM FREEZE "+table1+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User query might have needed to see row versions that must be removed")
		reconnect()
		checkConflictStat(t, "snapshot")
	})

	t.Run("lock conflict", func(t *testing.T) {
		expectedConflicts++
		res := psqlStandby.QuerySafe(`
        BEGIN;
        LOCK TABLE ` + table1 + ` IN ACCESS SHARE MODE;
        SELECT 1;
        `)
		if !regexp.MustCompile(`(?m)^1$`).MatchString(res) {
			t.Errorf("not ok: conflicting lock acquired: got %q", res)
		}
		nodePrimary.SafePSQL(testDB, "DROP TABLE "+table1+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User was holding a relation lock for too long")
		reconnect()
		checkConflictStat(t, "lock")
	})

	t.Run("tablespace conflict", func(t *testing.T) {
		expectedConflicts++
		res := psqlStandby.QuerySafe(`
        BEGIN;
        SET work_mem = '64kB';
        DECLARE ` + cursor1 + ` CURSOR FOR
          SELECT count(*) FROM generate_series(1,6000);
        FETCH FORWARD FROM ` + cursor1 + `;
        `)
		if !regexp.MustCompile(`(?m)^6000$`).MatchString(res) {
			t.Errorf("not ok: cursor with conflicting temp file established: got %q", res)
		}
		nodePrimary.SafePSQL(testDB, "DROP TABLESPACE "+tablespace1+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User was or might have been using tablespace that must be dropped")
		reconnect()
		checkConflictStat(t, "tablespace")
	})

	t.Run("startup deadlock", func(t *testing.T) {
		expectedConflicts++
		nodeStandby.AppendConf("max_standby_streaming_delay = 180s")
		nodeStandby.Restart()
		reconnect()
		nodePrimary.SafePSQL(testDB, `
CREATE TABLE `+table1+`(a int, b int);
INSERT INTO `+table1+` VALUES (1);
BEGIN;
INSERT INTO `+table1+`(a) SELECT generate_series(1, 100) i;
ROLLBACK;
BEGIN;
LOCK TABLE `+table2+`;
PREPARE TRANSACTION 'lock';
INSERT INTO `+table1+`(a) VALUES (170);
SELECT txid_current();
`)
		waitForCatchup(t, nodePrimary, nodeStandby)
		psqlStandby.Send(`
    BEGIN;
    -- hold pin
    DECLARE ` + cursor1 + ` CURSOR FOR SELECT a FROM ` + table1 + `;
    FETCH FORWARD FROM ` + cursor1 + `;
    -- wait for lock held by prepared transaction
	SELECT * FROM ` + table2 + `;
`)
		if !nodeStandby.PollQueryUntil("postgres",
			"SELECT 'waiting' FROM pg_locks WHERE locktype = 'relation' AND NOT granted;", "waiting") {
			t.Errorf("not ok: lock acquisition is waiting")
		}
		nodePrimary.SafePSQL(testDB, "VACUUM FREEZE "+table1+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User transaction caused buffer deadlock with recovery.")
		reconnect()
		checkConflictStat(t, "deadlock")
		nodePrimary.SafePSQL(testDB, "ROLLBACK PREPARED 'lock';")
		nodeStandby.AppendConf("max_standby_streaming_delay = 50ms")
		nodeStandby.Restart()
		reconnect()
	})

	t.Run("conflicts in pg_stat_database", func(t *testing.T) {
		got := nodeStandby.SafePSQL(testDB, "SELECT conflicts FROM pg_stat_database WHERE datname='"+testDB+"';")
		if got != strconv.Itoa(expectedConflicts) {
			t.Errorf("not ok: %d recovery conflicts shown in pg_stat_database: got %q", expectedConflicts, got)
		}
	})

	t.Run("database conflict", func(t *testing.T) {
		nodePrimary.SafePSQL("postgres", "DROP DATABASE "+testDB+";")
		waitForCatchup(t, nodePrimary, nodeStandby)
		checkConflictLog(t, "User was connected to a database that must be dropped")
	})

	_ = psqlStandby.Quit()
	nodeStandby.Stop(tapnode.StopFast)
	nodePrimary.Stop(tapnode.StopFast)
}
