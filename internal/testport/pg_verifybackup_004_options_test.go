package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup004Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/004_options.pl makes (prove against
// goopg and PG 18.3: Tests=32): base backup 1; the --quiet IPC::Run block
// (ok, is, is) 3; --format=plain 1; six command_fails_like at 2 each = 12;
// two command_like at 3 each = 6; command_checks_all (status + one stdout +
// one stderr) 3; the two later IPC::Run blocks at 3 each = 6.
const verifybackup004Assertions = 32

// TestPort_PgVerifybackup004Options is the faithful M0095-0005d port of
// postgres/src/bin/pg_verifybackup/t/004_options.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 004: a/n").
func TestPort_PgVerifybackup004Options(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 004 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup004Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup004Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup004Assertions)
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
	backupPath := filepath.Join(p.basedir, "backup", "test_options")
	p.commandOK([]string{"pg_basebackup", "--pgdata", backupPath, "--no-sync", "--checkpoint", "fast"},
		"base backup ok")

	// Verify that pg_verifybackup --quiet succeeds and produces no output.
	stdout, stderr, result := p.utilsRun([]string{"pg_verifybackup", "--quiet", backupPath})
	p.ok(result, "--quiet succeeds: exit code 0")
	p.is(stdout, "", "--quiet succeeds: no stdout")
	p.is(stderr, "", "--quiet succeeds: no stderr")

	// Should still work if we specify --format=plain.
	p.commandOK([]string{"pg_verifybackup", "--format", "plain", backupPath},
		"verifies with --format=plain")

	// Should not work if we specify --format=y because that's invalid.
	p.commandFailsLike([]string{"pg_verifybackup", "--format", "y", backupPath},
		`invalid backup format "y", must be "plain" or "tar"`,
		"does not verify with --format=y")

	// Should produce a lengthy list of errors; we test for just one of those.
	p.commandFailsLike([]string{"pg_verifybackup", "--format", "tar", "--no-parse-wal", backupPath},
		`"pg_multixact" is not a regular file`,
		"does not verify with --format=tar --no-parse-wal")

	// Test invalid options
	p.commandFailsLike([]string{"pg_verifybackup", "--progress", "--quiet", backupPath},
		`cannot specify both -P/--progress and -q/--quiet`,
		"cannot use --progress and --quiet at the same time")

	// Corrupt the PG_VERSION file.
	versionPathname := filepath.Join(backupPath, "PG_VERSION")
	versionContents := p.slurpFile(versionPathname)
	if err := os.WriteFile(versionPathname, []byte(strings.Repeat("q", len(versionContents))), 0o600); err != nil {
		t.Fatalf("open %s: %v", versionPathname, err)
	}

	// Verify that pg_verifybackup -q now fails.
	p.commandFailsLike([]string{"pg_verifybackup", "--quiet", backupPath},
		`checksum mismatch for file "PG_VERSION"`,
		"--quiet checksum mismatch")

	// Since we didn't change the length of the file, verification should
	// succeed if we ignore checksums. Check that we get the right message, too.
	p.commandLike([]string{"pg_verifybackup", "--skip-checksums", backupPath},
		`backup successfully verified`,
		"--skip-checksums skips checksumming")

	// Validation should succeed if we ignore the problem file. Also, check
	// the progress information.
	p.utilsCommandChecksAll([]string{"pg_verifybackup", "--progress", "--ignore", "PG_VERSION", backupPath}, 0,
		[]string{`backup successfully verified`},
		[]string{`(\d+/\d+ kB \(\d+%\) verified)+`},
		"--ignore ignores problem file")

	// PG_VERSION is already corrupt; let's try also removing all of pg_xact.
	if err := os.RemoveAll(filepath.Join(backupPath, "pg_xact")); err != nil {
		t.Fatal(err)
	}

	// We're ignoring the problem with PG_VERSION, but not the problem with
	// pg_xact, so verification should fail here.
	p.commandFailsLike([]string{"pg_verifybackup", "--ignore", "PG_VERSION", backupPath},
		`pg_xact.*is present in the manifest but not on disk`,
		"--ignore does not ignore all problems")

	// If we use --ignore twice, we should be able to ignore all of the problems.
	p.commandLike([]string{"pg_verifybackup", "--ignore", "PG_VERSION", "--ignore", "pg_xact", backupPath},
		`backup successfully verified`,
		"multiple --ignore options work")

	// Verify that when --ignore is not used, both problems are reported.
	_, stderr, result = p.utilsRun([]string{"pg_verifybackup", backupPath})
	p.ok(!result, "multiple problems: fails")
	p.like(stderr, `pg_xact.*is present in the manifest but not on disk`,
		"multiple problems: missing files reported")
	p.like(stderr, `checksum mismatch for file "PG_VERSION"`,
		"multiple problems: checksum mismatch reported")

	// Verify that when --exit-on-error is used, only the problem detected
	// first is reported.
	_, stderr, result = p.utilsRun([]string{"pg_verifybackup", "--exit-on-error", backupPath})
	p.ok(!result, "--exit-on-error reports 1 error: fails")
	p.like(stderr, `pg_xact.*is present in the manifest but not on disk`,
		"--exit-on-error reports 1 error: missing files reported")
	p.unlike(stderr, `checksum mismatch for file "PG_VERSION"`,
		"--exit-on-error reports 1 error: checksum mismatch not reported")

	// Test valid manifest with nonexistent backup directory.
	p.commandFailsLike([]string{"pg_verifybackup", "--manifest-path", filepath.Join(backupPath, "backup_manifest"),
		filepath.Join(backupPath, "fake")},
		`could not open directory`,
		"nonexistent backup directory")
}
