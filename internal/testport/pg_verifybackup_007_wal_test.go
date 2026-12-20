package testport

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup007Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/007_wal.pl makes (prove against goopg
// and PG 18.3: Tests=9): base backup 1; missing pg_wal command_fails_like 2;
// two command_ok 2; corrupt WAL command_fails_like 2; base backup 2 and its
// verify 2.
const verifybackup007Assertions = 9

// TestPort_PgVerifybackup007Wal is the faithful M0095-0005g port of
// postgres/src/bin/pg_verifybackup/t/007_wal.pl, transcribed in order over
// the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 007: a/n").
func TestPort_PgVerifybackup007Wal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 007 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup007Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup007Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup007Assertions)
		}
	}()

	// Start up the server and take a backup.
	// $primary->init(allows_streaming => 1); $primary->start;
	primary := tapnode.NewGoopg(t, repo, "primary")
	for _, line := range []string{
		// Cluster.pm init, then its allows_streaming block.
		"log_line_prefix = '%m [%p] %q%a '",
		"log_statement = all",
		"wal_level = replica",
		"max_wal_senders = 10",
		"max_replication_slots = 10",
		"autovacuum_worker_slots = 3",
		"wal_log_hints = on",
		"hot_standby = on",
		"shared_buffers = 1MB",
		"max_connections = 10",
		"max_wal_size = 128MB",
	} {
		primary.AppendConf(line)
	}
	primary.Start()
	p.node = primary
	p.setEnv("PGHOST", primary.Host())
	p.setEnv("PGPORT", primary.Port())
	p.setEnv("PGUSER", primary.User())
	backupDir := filepath.Join(p.basedir, "backup")
	backupPath := filepath.Join(backupDir, "test_wal")
	p.commandOK([]string{"pg_basebackup", "--pgdata", backupPath, "--no-sync", "--checkpoint", "fast"},
		"base backup ok")

	// Rename pg_wal.
	originalPgWal := filepath.Join(backupPath, "pg_wal")
	relocatedPgWal := filepath.Join(backupDir, "relocated_pg_wal")
	if err := os.Rename(originalPgWal, relocatedPgWal); err != nil {
		t.Fatalf("rename pg_wal: %v", err)
	}

	// WAL verification should fail.
	p.commandFailsLike([]string{"pg_verifybackup", backupPath},
		`WAL parsing failed for timeline 1`,
		"missing pg_wal causes failure")

	// Should work if we skip WAL verification.
	p.commandOK([]string{"pg_verifybackup", "--no-parse-wal", backupPath},
		"missing pg_wal OK if not verifying WAL")

	// Should also work if we specify the correct WAL location.
	p.commandOK([]string{"pg_verifybackup", "--wal-directory", relocatedPgWal, backupPath},
		"--wal-directory can be used to specify WAL directory")

	// Move directory back to original location.
	if err := os.Rename(relocatedPgWal, originalPgWal); err != nil {
		t.Fatalf("rename pg_wal back: %v", err)
	}

	// Get a list of files in that directory that look like WAL files.
	entries, err := os.ReadDir(originalPgWal)
	if err != nil {
		t.Fatal(err)
	}
	walName := regexp.MustCompile(`^[0-9A-F]{24}$`)
	var walfiles []string
	for _, e := range entries {
		if walName.MatchString(e.Name()) {
			walfiles = append(walfiles, e.Name())
		}
	}
	// slurp_dir returns readdir order; any WAL file serves, so take the
	// first in name order to keep the port deterministic.
	sort.Strings(walfiles)
	if len(walfiles) == 0 {
		t.Fatalf("no WAL files in %s", originalPgWal)
	}

	// Replace the contents of one of the files with garbage of equal length.
	walCorruptionTarget := filepath.Join(originalPgWal, walfiles[0])
	st, err := os.Stat(walCorruptionTarget)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walCorruptionTarget, []byte(strings.Repeat("w", int(st.Size()))), 0o600); err != nil {
		t.Fatalf("open %s: %v", walCorruptionTarget, err)
	}

	// WAL verification should fail.
	p.commandFailsLike([]string{"pg_verifybackup", backupPath},
		`WAL parsing failed for timeline 1`,
		"corrupt WAL file causes failure")

	// Check that WAL-Ranges has correct values with a history file and a
	// timeline > 1. Rather than plugging in a new standby, do a
	// self-promotion of this node.
	primary.Stop(tapnode.StopFast)
	// $primary->append_conf('standby.signal', '');
	f, err := os.OpenFile(filepath.Join(primary.DataDir(), "standby.signal"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	primary.Start()
	primary.Promote()
	primary.SafePSQL("postgres", "SELECT pg_switch_wal()")
	backupPath2 := filepath.Join(backupDir, "test_tli")
	// The base backup run below does a checkpoint, that removes the first
	// segment of the current timeline.
	p.commandOK([]string{"pg_basebackup", "--pgdata", backupPath2, "--no-sync", "--checkpoint", "fast"},
		"base backup 2 ok")
	p.commandOK([]string{"pg_verifybackup", backupPath2},
		"valid base backup with timeline > 1")
}
