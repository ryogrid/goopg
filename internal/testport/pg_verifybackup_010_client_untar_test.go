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

// verifybackup010Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/010_client_untar.pl makes (prove
// against goopg and PG 18.3: Tests=21): three per compression configuration
// (backup ok, expected-files is, verify command_ok, or skip(…, 3)), seven
// configurations.
const verifybackup010Assertions = 21

// TestPort_PgVerifybackup010ClientUntar is the faithful M0095-0005j port of
// postgres/src/bin/pg_verifybackup/t/010_client_untar.pl, transcribed in
// order over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 010: a/n"). A configuration whose method the
// PG 18.3 build lacks (check_pg_config on pg_config.h, as the .pl does) is
// skipped with its three tests counted, as Test::More counts a skip; the
// oracle build has zlib but neither lz4 nor zstd.
func TestPort_PgVerifybackup010ClientUntar(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 010 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup010Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup010Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup010Assertions)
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

	// Create file with some random data and an arbitrary size, useful to
	// check the solidity of the compression and decompression logic. The
	// size of the file is chosen to be around 640kB.
	junkData := strings.TrimSuffix(primary.SafePSQL("postgres", `
		SELECT string_agg(encode(sha256(i::bytea), 'hex'), '')
		FROM generate_series(1, 10240) s(i);`), "\n")
	junkFile := filepath.Join(primary.DataDir(), "junk")
	if err := os.WriteFile(junkFile, []byte(junkData), 0o600); err != nil {
		t.Fatalf("Could not create junk file: %v", err)
	}

	backupPath := filepath.Join(p.basedir, "backup", "client-backup")
	extractPath := filepath.Join(p.basedir, "backup", "extracted-backup")

	type testConfiguration struct {
		compressionMethod   string
		backupFlags         []string
		backupArchive       string
		enabled             bool
		possiblyUnsupported string
	}
	haveLibz := p.checkPgConfig("#define HAVE_LIBZ 1") > 0
	useLZ4 := p.checkPgConfig("#define USE_LZ4 1") > 0
	useZstd := p.checkPgConfig("#define USE_ZSTD 1") > 0
	testConfigurations := []testConfiguration{
		{compressionMethod: "none", backupArchive: "base.tar", enabled: true},
		{compressionMethod: "gzip", backupFlags: []string{"--compress", "client-gzip:5"}, backupArchive: "base.tar.gz", enabled: haveLibz},
		{compressionMethod: "lz4", backupFlags: []string{"--compress", "client-lz4:5"}, backupArchive: "base.tar.lz4", enabled: useLZ4},
		{compressionMethod: "lz4", backupFlags: []string{"--compress", "client-lz4:1"}, backupArchive: "base.tar.lz4", enabled: useLZ4},
		{compressionMethod: "zstd", backupFlags: []string{"--compress", "client-zstd:5"}, backupArchive: "base.tar.zst", enabled: useZstd},
		{compressionMethod: "zstd", backupFlags: []string{"--compress", "client-zstd:level=1,long"}, backupArchive: "base.tar.zst", enabled: useZstd},
		{compressionMethod: "parallel zstd", backupFlags: []string{"--compress", "client-zstd:workers=3"}, backupArchive: "base.tar.zst", enabled: useZstd,
			possiblyUnsupported: `could not set compression worker count to 3: Unsupported parameter`},
	}

	for _, tc := range testConfigurations {
		method := tc.compressionMethod

		// SKIP: { ... } — no configuration sets decompress_program, so the
		// .pl's second skip never fires.
		func() {
			if !tc.enabled {
				skip(method+" compression not supported by this build", 3)
				return
			}

			// Take a client-side backup.
			args := append([]string{"pg_basebackup", "--no-sync", "--pgdata", backupPath, "--wal-method", "fetch",
				"--checkpoint", "fast", "--format", "tar"}, tc.backupFlags...)
			backupStdout, backupStderr, backupResult := p.utilsRun(args)
			if backupStdout != "" {
				t.Logf("# standard output was:\n%s", backupStdout)
			}
			if backupStderr != "" {
				t.Logf("# standard error was:\n%s", backupStderr)
			}
			if !backupResult && tc.possiblyUnsupported != "" &&
				regexp.MustCompile(tc.possiblyUnsupported).MatchString(backupStderr) {
				skip("compression with "+method+" not supported by this build", 3)
				return
			}
			p.ok(backupResult, "client side backup, compression "+method)

			// Verify that the we got the files we expected.
			var got []string
			if entries, err := os.ReadDir(backupPath); err == nil {
				for _, e := range entries {
					got = append(got, e.Name())
				}
			}
			sort.Strings(got)
			want := []string{"backup_manifest", tc.backupArchive}
			sort.Strings(want)
			p.is(strings.Join(got, ","), strings.Join(want, ","),
				"found expected backup files, compression "+method)

			// Verify tar backup.
			p.commandOK([]string{"pg_verifybackup", "--no-parse-wal", "--exit-on-error", backupPath},
				"verify backup, compression "+method)

			// Cleanup.
			_ = os.RemoveAll(extractPath)
			_ = os.RemoveAll(backupPath)
		}()
	}
}
