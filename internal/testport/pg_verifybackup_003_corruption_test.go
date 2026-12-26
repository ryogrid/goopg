package testport

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup003Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/003_corruption.pl makes (prove against
// goopg and PG 18.3 with TAR set: Tests=92). Each of the twelve scenarios
// makes base backup 1 + intact verify 1 + command_fails_like 2 = 4. The nine
// that do not need UNIX permissions then build a tar-format copy: one tar per
// tablespace (none once missing_tablespace removed it) + pg_wal.tar +
// base.tar + command_fails_like 2 = 5, or 4 for missing_tablespace.
// 12*4 + 8*5 + 4 = 92.
const verifybackup003Assertions = 92

// verifybackup003Scenario is one entry of the .pl's @scenario list.
type verifybackup003Scenario struct {
	name                 string
	mutilate             func(p *pgb001, backupPath string)
	cleanup              func(p *pgb001, backupPath string)
	failsLike            string
	needsUnixPermissions bool
}

// TestPort_PgVerifybackup003Corruption is the faithful M0095-0005c port of
// postgres/src/bin/pg_verifybackup/t/003_corruption.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 003: a/n").
//
// It needs a tablespace in the backup: pg_tblspc/<oid> is a symlink to the
// LOCATION directory and BASE_BACKUP ships it as a tar symlink entry plus an
// <oid>.tar archive, which pg_basebackup --tablespace-mapping relocates
// (internal/backup/basebackup.go, M0095-0005c).
func TestPort_PgVerifybackup003Corruption(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 003 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup003Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup003Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup003Assertions)
		}
	}()

	// my $tar = $ENV{TAR}; — the build system always exports it (meson:
	// TAR = find_program('tar'), Makefile.global: TAR = @TAR@).
	tarProg := os.Getenv("TAR")
	if tarProg == "" {
		tarProg = "tar"
	}

	// $primary->init(allows_streaming => 1); $primary->start;
	primary := tapnode.NewGoopg(t, repo, "primary")
	appendStreamingConf(primary)
	primary.Start()
	p.node = primary
	p.setEnv("PGHOST", primary.Host())
	p.setEnv("PGPORT", primary.Port())
	p.setEnv("PGUSER", primary.User())

	// Include a user-defined tablespace in the hopes of detecting problems in
	// that area.
	sourceTsPath := tempdirShort(t)
	primary.SafePSQL("postgres", `CREATE TABLE x1 (a int);
INSERT INTO x1 VALUES (111);
CREATE TABLESPACE ts1 LOCATION '`+sourceTsPath+`';
CREATE TABLE x2 (a int) TABLESPACE ts1;
INSERT INTO x1 VALUES (222);
`)

	scenarios := []verifybackup003Scenario{
		{name: "extra_file", mutilate: vb003MutilateExtraFile,
			failsLike: `extra_file.*present (on disk|in archive "[^"]+") but not in the manifest`},
		{name: "extra_tablespace_file", mutilate: vb003MutilateExtraTablespaceFile,
			failsLike: `extra_ts_file.*present (on disk|in archive "[^"]+") but not in the manifest`},
		{name: "missing_file", mutilate: vb003MutilateMissingFile,
			failsLike: `pg_xact/0000.*present in the manifest but not (on disk|in archive "[^"]+")`},
		{name: "missing_tablespace", mutilate: vb003MutilateMissingTablespace,
			failsLike: `pg_tblspc.*present in the manifest but not (on disk|in archive "[^"]+")`},
		{name: "append_to_file", mutilate: vb003MutilateAppendToFile,
			failsLike: `has size \d+ (on disk|in archive "[^"]+") but size \d+ in the manifest`},
		{name: "truncate_file", mutilate: vb003MutilateTruncateFile,
			failsLike: `has size 0 (on disk|in archive "[^"]+") but size \d+ in the manifest`},
		{name: "replace_file", mutilate: vb003MutilateReplaceFile,
			failsLike: `checksum mismatch for file`},
		{name: "system_identifier", mutilate: vb003MutilateSystemIdentifier,
			failsLike: `manifest system identifier is .*, but control file has`},
		{name: "bad_manifest", mutilate: vb003MutilateBadManifest,
			failsLike: `manifest checksum mismatch`},
		{name: "open_file_fails", mutilate: vb003MutilateOpenFileFails,
			failsLike: `could not open file`, needsUnixPermissions: true},
		{name: "open_directory_fails", mutilate: vb003MutilateOpenDirectoryFails,
			cleanup: vb003CleanupOpenDirectoryFails, failsLike: `could not open directory`, needsUnixPermissions: true},
		{name: "search_directory_fails", mutilate: vb003MutilateSearchDirectoryFails,
			cleanup: vb003CleanupSearchDirectoryFails, failsLike: `could not stat file or directory`, needsUnixPermissions: true},
	}

	for _, sc := range scenarios {
		// Take a backup and check that it verifies OK.
		backupPath := filepath.Join(p.basedir, "backup", sc.name)
		backupTsPath := tempdirShort(t)
		p.commandOK([]string{"pg_basebackup", "--pgdata", backupPath, "--no-sync", "--checkpoint", "fast",
			"--tablespace-mapping", sourceTsPath + "=" + backupTsPath},
			"base backup ok")
		p.commandOK([]string{"pg_verifybackup", backupPath}, "intact backup verified")

		// Mutilate the backup in some way.
		sc.mutilate(p, backupPath)

		// Now check that the backup no longer verifies.
		p.commandFailsLike([]string{"pg_verifybackup", backupPath}, sc.failsLike,
			"corrupt backup fails verification: "+sc.name)

		// Run cleanup hook, if provided.
		if sc.cleanup != nil {
			sc.cleanup(p, backupPath)
		}

		// Turn it into a tar-format backup and see if we can still detect the
		// same problem, unless the scenario needs UNIX permissions or we don't
		// have a TAR program available. Note that this destructively modifies
		// the backup directory.
		if !sc.needsUnixPermissions || tarProg == "" {
			tarBackupPath := filepath.Join(p.basedir, "backup", "tar_"+sc.name)
			if err := os.Mkdir(tarBackupPath, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", tarBackupPath, err)
			}

			// tar and then remove each tablespace. We remove the original
			// files so that they don't also end up in base.tar.
			for _, tsoid := range vb003SlurpDir(t, filepath.Join(backupPath, "pg_tblspc")) {
				tspath := filepath.Join(backupPath, "pg_tblspc", tsoid)
				vb003InDir(t, tspath, func() {
					p.commandOK([]string{tarProg, "-cf", filepath.Join(tarBackupPath, tsoid+".tar"), "."}, "")
				})
				if err := os.RemoveAll(tspath); err != nil {
					t.Fatal(err)
				}
			}

			// tar and remove pg_wal
			vb003InDir(t, filepath.Join(backupPath, "pg_wal"), func() {
				p.commandOK([]string{tarProg, "-cf", filepath.Join(tarBackupPath, "pg_wal.tar"), "."}, "")
			})
			if err := os.RemoveAll(filepath.Join(backupPath, "pg_wal")); err != nil {
				t.Fatal(err)
			}

			// move the backup manifest
			if err := os.Rename(filepath.Join(backupPath, "backup_manifest"),
				filepath.Join(tarBackupPath, "backup_manifest")); err != nil {
				t.Fatalf("could not copy manifest to %s: %v", tarBackupPath, err)
			}

			// Construct base.tar with what's left.
			vb003InDir(t, backupPath, func() {
				p.commandOK([]string{tarProg, "-cf", filepath.Join(tarBackupPath, "base.tar"), "."}, "")
			})

			// Now check that the backup no longer verifies. We must use -n
			// here, because pg_waldump can't yet read WAL from a tarfile.
			p.commandFailsLike([]string{"pg_verifybackup", "--no-parse-wal", tarBackupPath}, sc.failsLike,
				"corrupt backup fails verification: "+sc.name)

			// Use rmtree to reclaim space.
			_ = os.RemoveAll(tarBackupPath)
		}

		// Use rmtree to reclaim space.
		_ = os.RemoveAll(backupPath)
	}
}

// appendStreamingConf is Cluster.pm init's settings plus its allows_streaming
// block, as the sibling pg_verifybackup ports write them.
func appendStreamingConf(n *tapnode.Node) {
	for _, line := range []string{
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
		n.AppendConf(line)
	}
}

// tempdirShort is PostgreSQL::Test::Utils::tempdir_short: a fresh directory
// with a short path, removed at the end of the test.
func tempdirShort(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vb003")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// vb003SlurpDir is slurp_dir without '.' and '..'.
func vb003SlurpDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("opendir(%s): %v", dir, err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// vb003InDir runs fn with the working directory set to dir (the .pl's
// chdir … chdir($cwd) pairs around each tar).
func vb003InDir(t *testing.T, dir string, fn func()) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() {
		if err := os.Chdir(cwd); err != nil {
			t.Fatalf("chdir: %v", err)
		}
	}()
	fn()
}

func vb003CreateExtraFile(p *pgb001, backupPath, relativePath string) {
	pathname := filepath.Join(backupPath, relativePath)
	if err := os.WriteFile(pathname, []byte("This is an extra file.\n"), 0o600); err != nil {
		p.t.Fatalf("open %s: %v", pathname, err)
	}
}

// Add a file into the root directory of the backup.
func vb003MutilateExtraFile(p *pgb001, backupPath string) {
	vb003CreateExtraFile(p, backupPath, "extra_file")
}

// Add a file inside the user-defined tablespace.
func vb003MutilateExtraTablespaceFile(p *pgb001, backupPath string) {
	tsoid := vb003SlurpDir(p.t, filepath.Join(backupPath, "pg_tblspc"))[0]
	catvdir := vb003SlurpDir(p.t, filepath.Join(backupPath, "pg_tblspc", tsoid))[0]
	tsdboid := vb003SlurpDir(p.t, filepath.Join(backupPath, "pg_tblspc", tsoid, catvdir))[0]
	vb003CreateExtraFile(p, backupPath, filepath.Join("pg_tblspc", tsoid, catvdir, tsdboid, "extra_ts_file"))
}

// Remove a file.
func vb003MutilateMissingFile(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "pg_xact", "0000")
	if err := os.Remove(pathname); err != nil {
		p.t.Fatalf("%s: %v", pathname, err)
	}
}

// Remove the symlink to the user-defined tablespace.
func vb003MutilateMissingTablespace(p *pgb001, backupPath string) {
	tsoid := vb003SlurpDir(p.t, filepath.Join(backupPath, "pg_tblspc"))[0]
	pathname := filepath.Join(backupPath, "pg_tblspc", tsoid)
	if err := os.Remove(pathname); err != nil {
		p.t.Fatalf("%s: %v", pathname, err)
	}
}

// Append an additional bytes to a file.
func vb003MutilateAppendToFile(p *pgb001, backupPath string) {
	p.appendToFile(filepath.Join(backupPath, "global", "pg_control"), "x")
}

// Truncate a file to zero length.
func vb003MutilateTruncateFile(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "pg_hba.conf")
	if err := os.Truncate(pathname, 0); err != nil {
		p.t.Fatalf("open %s: %v", pathname, err)
	}
}

// Replace a file's contents without changing the length of the file. This is
// not a particularly efficient way to do this, so we pick a file that's
// expected to be short.
func vb003MutilateReplaceFile(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "PG_VERSION")
	contents := p.slurpFile(pathname)
	if err := os.WriteFile(pathname, []byte(strings.Repeat("q", len(contents))), 0o600); err != nil {
		p.t.Fatalf("open %s: %v", pathname, err)
	}
}

// Copy manifest of other backups to demonstrate the case where the wrong
// manifest is referred
func vb003MutilateSystemIdentifier(p *pgb001, backupPath string) {
	// Set up another new database instance with different system identifier
	// and make backup
	node := tapnode.NewGoopg(p.t, p.repo, "node")
	appendStreamingConf(node)
	node.Start()
	backup2 := node.Backup("backup2")
	if err := os.Rename(filepath.Join(backup2, "backup_manifest"), filepath.Join(backupPath, "backup_manifest")); err != nil {
		p.t.Fatalf("could not copy manifest to %s: %v", backupPath, err)
	}
	// $node->teardown_node(fail_ok => 1);
	node.Stop(tapnode.StopImmediate)
}

// Corrupt the backup manifest.
func vb003MutilateBadManifest(p *pgb001, backupPath string) {
	p.appendToFile(filepath.Join(backupPath, "backup_manifest"), "\n")
}

// Create a file that can't be opened. (This is skipped on Windows.)
func vb003MutilateOpenFileFails(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "PG_VERSION")
	if err := os.Chmod(pathname, 0); err != nil {
		p.t.Fatalf("chmod %s: %v", pathname, err)
	}
}

// Create a directory that can't be opened. (This is skipped on Windows.)
func vb003MutilateOpenDirectoryFails(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "pg_subtrans")
	if err := os.Chmod(pathname, 0); err != nil {
		p.t.Fatalf("chmod %s: %v", pathname, err)
	}
}

// restore permissions on the unreadable directory we created.
func vb003CleanupOpenDirectoryFails(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "pg_subtrans")
	if err := os.Chmod(pathname, 0o700); err != nil {
		p.t.Fatalf("chmod %s: %v", pathname, err)
	}
}

// Create a directory that can't be searched. (This is skipped on Windows.)
func vb003MutilateSearchDirectoryFails(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "base")
	if err := os.Chmod(pathname, 0o400); err != nil {
		p.t.Fatalf("chmod %s: %v", pathname, err)
	}
}

// rmtree can't cope with a mode 400 directory, so change back to 700.
func vb003CleanupSearchDirectoryFails(p *pgb001, backupPath string) {
	pathname := filepath.Join(backupPath, "base")
	if err := os.Chmod(pathname, 0o700); err != nil {
		p.t.Fatalf("chmod %s: %v", pathname, err)
	}
}
