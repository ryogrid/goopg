package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// verifybackup005Assertions is the number of assertions
// postgres/src/bin/pg_verifybackup/t/005_bad_manifest.pl makes (prove against
// goopg and PG 18.3: Tests=60): thirty bad manifests, each one
// command_fails_like (exit code + stderr like).
const verifybackup005Assertions = 60

// TestPort_PgVerifybackup005BadManifest is the faithful M0095-0005e port of
// postgres/src/bin/pg_verifybackup/t/005_bad_manifest.pl, transcribed in
// order over the Test::More / Utils mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). The .pl starts no node. The manifests are the
// .pl's heredocs verbatim (each ends in a newline, except the chomped
// "last line not newline-terminated" one); test_parse_error and
// test_fatal_error interpolate the test name into the pattern unescaped, as
// the .pl's qr// does. Every assertion is made in .pl order and counted
// ("tap pg_verifybackup 005: a/n").
func TestPort_PgVerifybackup005BadManifest(t *testing.T) {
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
		t.Logf("tap pg_verifybackup 005 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, verifybackup005Assertions, p.seen)
		if !t.Failed() && p.seen != verifybackup005Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, verifybackup005Assertions)
		}
	}()

	// sub test_bad_manifest
	bad := func(testName, regexp, manifestContents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tempdir, "backup_manifest"), []byte(manifestContents), 0o644); err != nil {
			t.Fatalf("open: %v", err)
		}
		p.commandFailsLike([]string{"pg_verifybackup", tempdir}, regexp, testName)
	}
	// sub test_parse_error
	parseError := func(testName, manifestContents string) {
		t.Helper()
		bad(testName, "could not parse backup manifest: "+testName, manifestContents)
	}
	// sub test_fatal_error
	fatalError := func(testName, manifestContents string) {
		t.Helper()
		bad(testName, "error: "+testName, manifestContents)
	}

	bad("input string ended unexpectedly", `could not parse backup manifest: The input string ended unexpectedly`, "{\n")
	parseError("unexpected object end", "{}\n")
	parseError("unexpected array start", "[]\n")
	parseError("expected version indicator", "{\"not-expected\": 1}\n")
	parseError("manifest version not an integer", "{\"PostgreSQL-Backup-Manifest-Version\": \"phooey\"}\n")
	parseError("unexpected manifest version", "{\"PostgreSQL-Backup-Manifest-Version\": 9876599}\n")
	parseError("unexpected scalar", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": true}\n")
	parseError("unrecognized top-level field", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Oops\": 1}\n")
	parseError("unexpected object start", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": {}}\n")
	parseError("missing path name", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [{}]}\n")
	parseError("both path name and encoded path name", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Encoded-Path\": \"1234\"}\n]}\n")
	parseError("unexpected file field", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Oops\": 1}\n]}\n")
	parseError("missing size", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\"}\n]}\n")
	parseError("file size is not an integer", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Size\": \"Oops\"}\n]}\n")
	parseError("could not decode file name", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Encoded-Path\": \"123\", \"Size\": 0}\n]}\n")
	fatalError("duplicate path name in backup manifest", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Size\": 0},\n    {\"Path\": \"x\", \"Size\": 0}\n]}\n")
	parseError("checksum without algorithm", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Size\": 100, \"Checksum\": \"Oops\"}\n]}\n")
	fatalError("unrecognized checksum algorithm", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Size\": 100, \"Checksum-Algorithm\": \"Oops\", \"Checksum\": \"00\"}\n]}\n")
	fatalError("invalid checksum for file", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [\n    {\"Path\": \"x\", \"Size\": 100, \"Checksum-Algorithm\": \"CRC32C\", \"Checksum\": \"0\"}\n]}\n")
	parseError("missing start LSN", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": 1}\n]}\n")
	parseError("missing end LSN", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": 1, \"Start-LSN\": \"0/0\"}\n]}\n")
	parseError("unexpected WAL range field", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Oops\": 1}\n]}\n")
	parseError("missing timeline", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {}\n]}\n")
	parseError("unexpected object end", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": 1, \"Start-LSN\": \"0/0\", \"End-LSN\": \"0/0\"}\n]}\n")
	parseError("timeline is not an integer", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": true, \"Start-LSN\": \"0/0\", \"End-LSN\": \"0/0\"}\n]}\n")
	parseError("could not parse start LSN", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": 1, \"Start-LSN\": \"oops\", \"End-LSN\": \"0/0\"}\n]}\n")
	parseError("could not parse end LSN", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"WAL-Ranges\": [\n    {\"Timeline\": 1, \"Start-LSN\": \"0/0\", \"End-LSN\": \"oops\"}\n]}\n")
	parseError("expected at least 2 lines", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [], \"Manifest-Checksum\": null}\n")
	// my $manifest_without_newline = <<EOM ... EOM; chomp(...)
	parseError("last line not newline-terminated",
		"{\"PostgreSQL-Backup-Manifest-Version\": 1,\n \"Files\": [],\n \"Manifest-Checksum\": null}")
	fatalError("invalid manifest checksum", "{\"PostgreSQL-Backup-Manifest-Version\": 1, \"Files\": [],\n \"Manifest-Checksum\": \"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz01234567890-\"}\n")
}
