package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup001Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/001_basic.pl makes (prove against goopg
// and PG 18.3: Tests=17): program_help_ok 4 + program_version_ok 3 +
// program_options_handling_ok 2 = 9; four command_fails_like (exit code +
// stderr like) = 17.
const verifybackup001Assertions = 17

// TestPort_PgVerifybackup001Basic is the faithful M0095-0005a port of
// postgres/src/bin/pg_verifybackup/t/001_basic.pl, transcribed in order over
// the Test::More / Utils mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go) with no node: the .pl uses
// PostgreSQL::Test::Utils only. Every assertion is made in .pl order and
// counted ("tap pg_verifybackup 001: a/n").
func TestPort_PgVerifybackup001Basic(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// my $tempdir = PostgreSQL::Test::Utils::tempdir;
	tempdir := t.TempDir()
	p := &pgb001{t: t, repo: repo, basedir: tempdir, env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() {
		t.Logf("tap pg_verifybackup 001 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup001Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup001Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup001Assertions)
		}
	}()

	p.programHelpOK("pg_verifybackup")
	p.programVersionOK("pg_verifybackup")
	p.programOptionsHandlingOK("pg_verifybackup")

	p.commandFailsLike([]string{"pg_verifybackup"},
		`no backup directory specified`,
		"target directory must be specified")
	p.commandFailsLike([]string{"pg_verifybackup", tempdir},
		`could not open file.*/backup_manifest"`,
		"pg_verifybackup requires a manifest")
	p.commandFailsLike([]string{"pg_verifybackup", tempdir, tempdir},
		`too many command-line arguments`,
		"multiple target directories not allowed")

	// create fake manifest file
	if err := os.WriteFile(filepath.Join(tempdir, "backup_manifest"), nil, 0o644); err != nil {
		t.Fatalf("open: %v", err)
	}

	// but then try to use an alternate, nonexisting manifest
	p.commandFailsLike([]string{"pg_verifybackup", "--manifest-path", filepath.Join(tempdir, "not_the_manifest"), tempdir},
		`could not open file.*/not_the_manifest"`,
		"pg_verifybackup respects -m flag")
}
