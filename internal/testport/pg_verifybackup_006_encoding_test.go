package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup006Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/006_encoding.pl makes (prove against
// goopg and PG 18.3: Tests=5): the backup command_ok 1, cmp_ok 1, and
// command_like (exit code, no stderr, stdout like) 3.
const verifybackup006Assertions = 5

// TestPort_PgVerifybackup006Encoding is the faithful M0095-0005f port of
// postgres/src/bin/pg_verifybackup/t/006_encoding.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 006: a/n").
func TestPort_PgVerifybackup006Encoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 006 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup006Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup006Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup006Assertions)
		}
	}()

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
	backupPath := filepath.Join(p.basedir, "backup", "test_encoding")
	p.commandOK([]string{"pg_basebackup", "--pgdata", backupPath, "--no-sync",
		"--checkpoint", "fast", "--manifest-force-encode"},
		"backup ok with forced hex encoding")

	manifest := p.slurpFile(filepath.Join(backupPath, "backup_manifest"))
	count := len(regexp.MustCompile(`(?im)Encoded-Path`).FindAllStringIndex(manifest, -1))
	// cmp_ok($count_of_encoded_path_in_manifest, '>', 100, ...)
	p.assert(count > 100, "many paths are encoded in the manifest", fmt.Sprintf("%d > 100", count))

	p.commandLike([]string{"pg_verifybackup", "--skip-checksums", backupPath},
		`backup successfully verified`,
		"backup with forced encoding verified")
}
