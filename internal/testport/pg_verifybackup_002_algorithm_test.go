package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup002Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/002_algorithm.pl makes (prove against
// goopg and PG 18.3: Tests=38): for each of plain and tar, "bogus" makes one
// command_fails and each of the six real algorithms makes three (backup
// command_ok, manifest ok / cmp_ok, verify command_ok): 2 * (1 + 6*3) = 38.
const verifybackup002Assertions = 38

// TestPort_PgVerifybackup002Algorithm is the faithful M0095-0005b port of
// postgres/src/bin/pg_verifybackup/t/002_algorithm.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 002: a/n").
func TestPort_PgVerifybackup002Algorithm(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 002 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup002Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup002Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup002Assertions)
		}
	}()

	// my $primary = PostgreSQL::Test::Cluster->new('primary');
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

	testChecksums := func(format, algorithm string) {
		t.Helper()
		backupPath := filepath.Join(backupDir, format, algorithm)
		backup := []string{"pg_basebackup", "--pgdata", backupPath,
			"--manifest-checksums", algorithm, "--no-sync", "--checkpoint", "fast"}
		verify := []string{"pg_verifybackup", "--exit-on-error", backupPath}
		if format == "tar" {
			// Add switch to get a tar-format backup
			backup = append(backup, "--format", "tar")
			// Add switch to skip WAL verification, which is not yet
			// supported for tar-format backups
			verify = append(verify, "--no-parse-wal")
		}

		// A backup with a bogus algorithm should fail.
		if algorithm == "bogus" {
			p.commandFails(backup, fmt.Sprintf("%s format backup fails with algorithm %q", format, algorithm))
			return
		}

		// A backup with a valid algorithm should work.
		p.commandOK(backup, fmt.Sprintf("%s format backup ok with algorithm %q", format, algorithm))

		// We expect each real checksum algorithm to be mentioned on every
		// line of the backup manifest file except the first and last; for
		// simplicity, we just check that it shows up lots of times. When the
		// checksum algorithm is none, we just check that the manifest exists.
		manifestPath := filepath.Join(backupPath, "backup_manifest")
		if algorithm == "none" {
			st, err := os.Stat(manifestPath)
			p.ok(err == nil && st.Mode().IsRegular(), format+" format backup manifest exists")
		} else {
			manifest := p.slurpFile(manifestPath)
			count := len(regexp.MustCompile(`(?im)`+regexp.QuoteMeta(algorithm)).FindAllStringIndex(manifest, -1))
			// cmp_ok($count, '>', 100, ...)
			p.assert(count > 100, algorithm+" is mentioned many times in the manifest",
				fmt.Sprintf("%d > 100", count))
		}

		// Make sure that it verifies OK.
		p.commandOK(verify, fmt.Sprintf("verify %s format backup with algorithm %q", format, algorithm))

		// Remove backup immediately to save disk space.
		_ = os.RemoveAll(backupPath)
	}

	// Do the check
	for _, format := range []string{"plain", "tar"} {
		for _, algorithm := range []string{"bogus", "none", "crc32c", "sha224", "sha256", "sha384", "sha512"} {
			testChecksums(format, algorithm)
		}
	}
}
