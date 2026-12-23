package testport

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup008Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/008_untar.pl makes (prove against goopg
// and PG 18.3: Tests=18): three per compression configuration (server-side
// backup ok, expected files, verify ok, or skip(…, 3)), six configurations.
const verifybackup008Assertions = 18

// TestPort_PgVerifybackup008Untar is the faithful M0095-0005h port of
// postgres/src/bin/pg_verifybackup/t/008_untar.pl, transcribed in order over
// the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 008: a/n").
//
// It exercises BASE_BACKUP (TARGET 'server', TARGET_DETAIL …): the server
// writes base.tar and <tsoid>.tar (gzip: .tar.gz) and backup_manifest into
// the directory and streams no archive payload (internal/backup,
// M0095-0005h). A configuration whose method the PG 18.3 build lacks
// (check_pg_config on pg_config.h, as the .pl does) is skipped with its three
// tests counted; the oracle build has zlib but neither lz4 nor zstd.
func TestPort_PgVerifybackup008Untar(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 008 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup008Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup008Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup008Assertions)
		}
	}()
	// skip(why, n): Test::More counts each skipped test as an ok.
	skip := func(why string, n int) {
		for range n {
			p.ok(true, "# skip "+why)
		}
	}

	// $primary->init(allows_streaming => 1); $primary->start;
	primary := tapnode.NewGoopg(t, repo, "primary")
	appendStreamingConf(primary)
	primary.Start()
	p.node = primary
	p.setEnv("PGHOST", primary.Host())
	p.setEnv("PGPORT", primary.Port())
	p.setEnv("PGUSER", primary.User())

	// Create file with some random data and an arbitrary size, useful to
	// check the solidity of the compression and decompression logic. The
	// size of the file is chosen to be around 640kB.
	junkData := primary.SafePSQL("postgres", `
		SELECT string_agg(encode(sha256(i::bytea), 'hex'), '')
		FROM generate_series(1, 10240) s(i);`)
	junkFile := filepath.Join(primary.DataDir(), "junk")
	if err := os.WriteFile(junkFile, []byte(junkData), 0o600); err != nil {
		t.Fatalf("Could not create junk file: %v", err)
	}

	// Create a tablespace directory.
	sourceTsPath := tempdirShort(t)

	// Create a tablespace with table in it.
	primary.SafePSQL("postgres", `
		CREATE TABLESPACE regress_ts1 LOCATION '`+sourceTsPath+`';
		SELECT oid FROM pg_tablespace WHERE spcname = 'regress_ts1';
		CREATE TABLE regress_tbl1(i int) TABLESPACE regress_ts1;
		INSERT INTO regress_tbl1 VALUES(generate_series(1,5));`)
	tsoid := strings.TrimSpace(primary.SafePSQL("postgres", `
		SELECT oid FROM pg_tablespace WHERE spcname = 'regress_ts1'`))

	// $primary->backup_dir exists from the node's init (Cluster.pm
	// mkdir's it); the server target creates only the last component
	// (bbsink_server_new: MakePGDirectory).
	if err := os.MkdirAll(filepath.Join(p.basedir, "backup"), 0o700); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(p.basedir, "backup", "server-backup")
	extractPath := filepath.Join(p.basedir, "backup", "extracted-backup")

	type testConfiguration struct {
		compressionMethod string
		backupFlags       []string
		backupArchive     []string
		enabled           bool
	}
	testConfigurations := []testConfiguration{
		{compressionMethod: "none", backupArchive: []string{"base.tar", tsoid + ".tar"}, enabled: true},
		{compressionMethod: "gzip", backupFlags: []string{"--compress", "server-gzip"},
			backupArchive: []string{"base.tar.gz", tsoid + ".tar.gz"},
			enabled:       p.checkPgConfig("#define HAVE_LIBZ 1") > 0},
		{compressionMethod: "lz4", backupFlags: []string{"--compress", "server-lz4"},
			backupArchive: []string{"base.tar.lz4", tsoid + ".tar.lz4"},
			enabled:       p.checkPgConfig("#define USE_LZ4 1") > 0},
		{compressionMethod: "lz4", backupFlags: []string{"--compress", "server-lz4:5"},
			backupArchive: []string{"base.tar.lz4", tsoid + ".tar.lz4"},
			enabled:       p.checkPgConfig("#define USE_LZ4 1") > 0},
		{compressionMethod: "zstd", backupFlags: []string{"--compress", "server-zstd"},
			backupArchive: []string{"base.tar.zst", tsoid + ".tar.zst"},
			enabled:       p.checkPgConfig("#define USE_ZSTD 1") > 0},
		{compressionMethod: "zstd", backupFlags: []string{"--compress", "server-zstd:level=1,long"},
			backupArchive: []string{"base.tar.zst", tsoid + ".tar.zst"},
			enabled:       p.checkPgConfig("#define USE_ZSTD 1") > 0},
	}

	for _, tc := range testConfigurations {
		method := tc.compressionMethod

		// SKIP: { ... }
		func() {
			if !tc.enabled {
				skip(method+" compression not supported by this build", 3)
				return
			}

			// Take a server-side backup.
			p.commandOK(append([]string{"pg_basebackup", "--no-sync",
				"--checkpoint", "fast",
				"--target", "server:" + backupPath,
				"--wal-method", "fetch"}, tc.backupFlags...),
				"server side backup, compression "+method)

			// Verify that the we got the files we expected.
			var got []string
			if ents, err := os.ReadDir(backupPath); err == nil {
				for _, e := range ents {
					got = append(got, e.Name())
				}
			}
			sort.Strings(got)
			want := append([]string{"backup_manifest"}, tc.backupArchive...)
			sort.Strings(want)
			p.is(strings.Join(got, ","), strings.Join(want, ","),
				"found expected backup files, compression "+method)

			// Verify tar backup.
			p.commandOK([]string{"pg_verifybackup", "--no-parse-wal",
				"--exit-on-error", backupPath},
				"verify backup, compression "+method)

			// Cleanup.
			_ = os.RemoveAll(backupPath)
			_ = os.RemoveAll(extractPath)
		}()
	}
}
