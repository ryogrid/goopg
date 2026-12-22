package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup009Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/009_extract.pl makes (prove against
// goopg and PG 18.3: Tests=10): two per compression configuration (backup ok
// + verify command_ok, or skip(…, 2)), five configurations.
const verifybackup009Assertions = 10

// TestPort_PgVerifybackup009Extract is the faithful M0095-0005i port of
// postgres/src/bin/pg_verifybackup/t/009_extract.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 009: a/n"). A configuration whose method the
// PG 18.3 build lacks (check_pg_config on pg_config.h, as the .pl does) is
// skipped with its two tests counted, as Test::More counts a skip; the
// oracle build has zlib but neither lz4 nor zstd.
func TestPort_PgVerifybackup009Extract(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 009 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup009Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup009Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup009Assertions)
		}
	}()
	// skip(why, n): Test::More counts each skipped test as an ok.
	skip := func(why string, n int) {
		for i := 0; i < n; i++ {
			p.ok(true, "# skip "+why)
		}
	}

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

	type testConfiguration struct {
		compressionMethod   string
		backupFlags         []string
		enabled             bool
		possiblyUnsupported string
	}
	testConfigurations := []testConfiguration{
		{compressionMethod: "none", enabled: true},
		{compressionMethod: "gzip", backupFlags: []string{"--compress", "server-gzip:5"},
			enabled: p.checkPgConfig("#define HAVE_LIBZ 1") > 0},
		{compressionMethod: "lz4", backupFlags: []string{"--compress", "server-lz4:5"},
			enabled: p.checkPgConfig("#define USE_LZ4 1") > 0},
		{compressionMethod: "zstd", backupFlags: []string{"--compress", "server-zstd:5"},
			enabled: p.checkPgConfig("#define USE_ZSTD 1") > 0},
		{compressionMethod: "parallel zstd", backupFlags: []string{"--compress", "server-zstd:workers=3"},
			enabled:             p.checkPgConfig("#define USE_ZSTD 1") > 0,
			possiblyUnsupported: `could not set compression worker count to 3: Unsupported parameter`},
	}

	for _, tc := range testConfigurations {
		backupPath := filepath.Join(p.basedir, "backup", "extract_backup")
		method := tc.compressionMethod

		// SKIP: { ... }
		func() {
			if !tc.enabled {
				skip(method+" compression not supported by this build", 2)
				return
			}

			// A backup with a valid compression method should work.
			args := append([]string{"pg_basebackup", "--pgdata", backupPath, "--wal-method", "fetch",
				"--no-sync", "--checkpoint", "fast", "--format", "plain"}, tc.backupFlags...)
			backupStdout, backupStderr, backupResult := p.utilsRun(args)
			if backupStdout != "" {
				t.Logf("# standard output was:\n%s", backupStdout)
			}
			if backupStderr != "" {
				t.Logf("# standard error was:\n%s", backupStderr)
			}
			if !backupResult && tc.possiblyUnsupported != "" &&
				regexp.MustCompile(tc.possiblyUnsupported).MatchString(backupStderr) {
				skip("compression with "+method+" not supported by this build", 2)
				return
			}
			p.ok(backupResult, "backup done, compression "+method)

			// Make sure that it verifies OK.
			p.commandOK([]string{"pg_verifybackup", "--exit-on-error", backupPath},
				fmt.Sprintf("backup verified, compression method %q", method))
		}()

		// Remove backup immediately to save disk space.
		_ = os.RemoveAll(backupPath)
	}
}
