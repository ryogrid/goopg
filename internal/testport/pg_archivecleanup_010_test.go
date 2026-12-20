package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// archivecleanup010Assertions is the number of assertions
// postgres/src/bin/pg_archivecleanup/t/010_pg_archivecleanup.pl makes (prove:
// Tests=51): program_help_ok 4 + program_version_ok 3 +
// program_options_handling_ok 2 = 9; five command_fails_like = 19; the dry
// run (ok, two like/unlike, two -f) = 24; three run_check over the six
// with_gz files (1 + 6 each) = 45; run_check over the five
// clean_backup_history files (1 + 5) = 51.
const archivecleanup010Assertions = 51

// TestPort_PgArchivecleanup010 is the faithful M0095-0006 port of
// postgres/src/bin/pg_archivecleanup/t/010_pg_archivecleanup.pl, transcribed
// in order over the Test::More / Utils mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go) with no node: the .pl uses
// PostgreSQL::Test::Utils only and drives PG 18.3's pg_archivecleanup. Every
// assertion is made in .pl order and counted ("tap pg_archivecleanup 010:
// a/n").
func TestPort_PgArchivecleanup010(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	tempdir := t.TempDir()
	p := &pgb001{t: t, repo: repo, basedir: tempdir, env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_archivecleanup 010 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, archivecleanup010Assertions, p.seen)
		if !t.Failed() && p.seen != archivecleanup010Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, archivecleanup010Assertions)
		}
	}()

	p.programHelpOK("pg_archivecleanup")
	p.programVersionOK("pg_archivecleanup")
	p.programOptionsHandlingOK("pg_archivecleanup")

	// WAL file patterns created before running each sub-scenario. "present"
	// tracks if the file with "name" still exists or not after running
	// pg_archivecleanup.
	type walfile struct {
		name    string
		present bool
	}
	walfilesVerbose := []walfile{
		{"00000001000000370000000D", false},
		{"00000001000000370000000E", true},
	}
	walfilesWithGz := []walfile{
		{"00000001000000370000000C.gz", false},
		{"00000001000000370000000D", false},
		{"00000001000000370000000D.backup", true},
		{"00000001000000370000000E", true},
		{"00000001000000370000000F.partial", true},
		{"unrelated_file", true},
	}
	walfilesForCleanBackupHistory := []walfile{
		{"00000001000000370000000D", false},
		{"00000001000000370000000D.00000028.backup", false},
		{"00000001000000370000000E", true},
		{"00000001000000370000000F.partial", true},
		{"unrelated_file", true},
	}
	createFiles := func(files []walfile) {
		t.Helper()
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(tempdir, f.name), []byte("CONTENT"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeFiles := func(files []walfile) {
		for _, f := range files {
			_ = os.Remove(filepath.Join(tempdir, f.name))
		}
	}
	isFile := func(path string) bool {
		st, err := os.Stat(path)
		return err == nil && st.Mode().IsRegular()
	}

	p.commandFailsLike([]string{"pg_archivecleanup"},
		`must specify archive location`,
		"fails if archive location is not specified")
	p.commandFailsLike([]string{"pg_archivecleanup", tempdir},
		`must specify oldest kept WAL file`,
		"fails if oldest kept WAL file name is not specified")
	p.commandFailsLike([]string{"pg_archivecleanup", "notexist", "foo"},
		`archive location .* does not exist`,
		"fails if archive location does not exist")
	p.commandFailsLike([]string{"pg_archivecleanup", tempdir, "foo", "bar"},
		`too many command-line arguments`,
		"fails with too many command-line arguments")
	p.commandFailsLike([]string{"pg_archivecleanup", tempdir, "foo"},
		`invalid file name argument`,
		"fails with invalid restart file name")

	// Test a dry run, no files are physically removed, but logs are
	// generated to show what would be removed.
	{
		createFiles(walfilesVerbose)
		oldestkeptwalfile := "00000001000000370000000E"
		_, stderr, result := p.utilsRun([]string{"pg_archivecleanup", "--debug", "--dry-run", tempdir, oldestkeptwalfile})
		p.ok(result, "pg_archivecleanup dry run: exit code 0")
		for _, w := range walfilesVerbose {
			name := "pg_archivecleanup dry run for " + w.name + ": matches"
			if w.present {
				p.unlike(stderr, w.name+`.*would be removed`, name)
			} else {
				p.like(stderr, w.name+`.*would be removed`, name)
			}
		}
		for _, w := range walfilesVerbose {
			p.ok(isFile(filepath.Join(tempdir, w.name)), w.name+" not removed")
		}
		removeFiles(walfilesVerbose)
	}

	// sub run_check
	runCheck := func(testdata []walfile, oldestkeptwalfile, testName string, options ...string) {
		t.Helper()
		createFiles(testdata)
		args := append(append([]string{"pg_archivecleanup"}, options...), tempdir, oldestkeptwalfile)
		p.commandOK(args, testName+": runs")
		for _, w := range testdata {
			if w.present {
				p.ok(isFile(filepath.Join(tempdir, w.name)), testName+":"+w.name+" was not cleaned up")
			} else {
				p.ok(!isFile(filepath.Join(tempdir, w.name)), testName+":"+w.name+" was cleaned up")
			}
		}
		removeFiles(testdata)
	}

	runCheck(walfilesWithGz, "00000001000000370000000E",
		"pg_archivecleanup", "-x.gz")
	runCheck(walfilesWithGz, "00000001000000370000000E.partial",
		"pg_archivecleanup with .partial file", "-x.gz")
	runCheck(walfilesWithGz, "00000001000000370000000E.00000020.backup",
		"pg_archivecleanup with .backup file", "-x.gz")
	runCheck(walfilesForCleanBackupHistory, "00000001000000370000000E",
		"pg_archivecleanup with --clean-backup-history", "-b")
}
