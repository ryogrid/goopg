package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// initdb001Assertions is the number of assertions
// postgres/src/bin/initdb/t/001_initdb.pl makes on Linux without ICU
// ($ENV{with_icu} ne 'yes'): program_help_ok 4 + program_version_ok 3 +
// program_options_handling_ok 2 = 9; the four command_fails of .pl 25-37 =
// 13; successful creation + check PGDATA permissions = 15; command_like 3 =
// 18; sync only, --no-sync-data-files, existing data directory, sync method
// syncfs = 22; group-access command_ok + check = 24; the no-ICU
// command_fails = 25; the eleven command_ok/command_fails of .pl 203-308 =
// 36; the three postgresql.conf ok()s = 39; no-checksums command_ok = 40;
// command_like 3 = 43; pg_checksums command_fails = 44. (The Windows/cygwin
// SKIP blocks never skip on Linux; a skip would count as ok anyway.)
const initdb001Assertions = 44

// initdb001AssertionsICU is the with_icu=yes count: the ICU branch (.pl
// 116-190) makes command_fails_like 2 + command_ok 1 + command_like 3 +
// four command_fails_like 8 = 14 assertions instead of the no-ICU branch's
// one: 44 - 1 + 14 = 57.
const initdb001AssertionsICU = 57

// TestPort_Initdb001 is the faithful port of
// postgres/src/bin/initdb/t/001_initdb.pl: `initdb` (and `postgres`) on
// PATH are goopg's personalities (symlinks to a fresh build), followed by
// postgres/local_install/bin for pg_controldata, pg_checksums and
// pg_config, and every PostgreSQL::Test::Utils helper the .pl calls is
// mirrored in tap_utils_harness_test.go with its exact assertions and test
// names. Every assertion is counted ("tap initdb 001: a/n").
func TestPort_Initdb001(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "goopg"), "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, name := range []string{"postgres", "initdb"} {
		if err := os.Symlink(filepath.Join(bin, "goopg"), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", bin+string(os.PathListSeparator)+tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("LD_LIBRARY_PATH", filepath.Join(repo, "postgres", "local_install", "lib"))
	p.setEnv("LC_ALL", "C")
	p.setEnv("LANG", "C")
	p.setEnv("LC_MESSAGES", "C")
	p.setEnv("PGAPPNAME", "001_initdb.pl")

	// $windows_os and $Config::Config{osname} eq 'cygwin' (Utils.pm).
	windowsOS := runtime.GOOS == "windows"
	cygwin := false
	// .pl 114: $ENV{with_icu} eq 'yes'. The build system sets with_icu from
	// the configuration of the build under test, and the build under test is
	// goopg, which has no ICU locale provider ("ICU is not supported in this
	// build", as a --without-icu PostgreSQL) -- so this is "no" for goopg,
	// whatever the PG 18.3 client toolchain was built with. Overridable with
	// with_icu=yes to run the ICU branch once goopg gains ICU (M0150-0105).
	withICU := os.Getenv("with_icu") == "yes"
	want := initdb001Assertions
	if withICU {
		want = initdb001AssertionsICU
	}
	defer func() {
		t.Logf("tap initdb 001 %s: %d/%d assertions passed (%d reached)", t.Name(), p.passed, want, p.seen)
		if !t.Failed() && p.seen != want {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, want)
		}
	}()
	// skip(why, n): Test::More counts each skipped test as an ok.
	skip := func(why string, n int) {
		for i := 0; i < n; i++ {
			p.ok(true, "# skip "+why)
		}
	}
	mkdir := func(dir string) {
		// Perl mkdir: mode 0777 & ~umask; a failure is ignored by the .pl.
		if err := os.Mkdir(dir, 0o777); err != nil {
			t.Logf("mkdir %s: %v", dir, err)
		}
	}

	// .pl 16-19
	tempdir, err := os.MkdirTemp(p.basedir, "tmp_test_")
	if err != nil {
		t.Fatal(err)
	}
	xlogdir := tempdir + "/pgxlog"
	datadir := tempdir + "/data"
	supportsSyncfs := p.checkPgConfig("#define HAVE_SYNCFS 1")

	// .pl 21-23
	p.programHelpOK("initdb")
	p.programVersionOK("initdb")
	p.programOptionsHandlingOK("initdb")

	// .pl 25
	p.commandFails([]string{"initdb", "--sync-only", tempdir + "/nonexistent"},
		"sync missing data directory")

	// .pl 28-30
	mkdir(xlogdir)
	mkdir(xlogdir + "/lost+found")
	p.commandFails([]string{"initdb", "--waldir", xlogdir, datadir},
		"existing nonempty xlog directory")
	// .pl 32-33
	if err := os.Remove(xlogdir + "/lost+found"); err != nil {
		t.Logf("rmdir: %v", err)
	}
	p.commandFails(
		[]string{"initdb", "--waldir", "pgxlog", datadir},
		"relative xlog directory not allowed")

	// .pl 37
	p.commandFails([]string{"initdb", "--username", "pg_test", datadir},
		`role names cannot begin with "pg_"`)

	// .pl 40
	mkdir(datadir)

	// .pl 44-70: local (%ENV) = %ENV; delete $ENV{TZ};
	func() {
		if tz, had := os.LookupEnv("TZ"); had {
			os.Unsetenv("TZ")
			defer os.Setenv("TZ", tz)
		}
		ownTZ, hadOwnTZ := p.env["TZ"]
		p.unsetEnv("TZ")
		if hadOwnTZ {
			defer p.setEnv("TZ", ownTZ)
		}

		// .pl 51
		p.commandOK(
			[]string{
				"initdb", "--no-sync",
				"--text-search-config", "german",
				"--set", "default_text_search_config=german",
				"--waldir", xlogdir,
				datadir,
			},
			"successful creation")

		// .pl 62-69
		if windowsOS {
			skip("unix-style permissions not supported on Windows", 1)
			return
		}
		p.ok(p.checkModeRecursive(datadir, 0o700, 0o600),
			"check PGDATA permissions")
	}()

	// .pl 73
	p.commandLike(
		[]string{"pg_controldata", datadir},
		`Data page checksum version:.*1`,
		"checksums are enabled in control file")

	// .pl 78-81
	p.commandOK([]string{"initdb", "--sync-only", datadir}, "sync only")
	p.commandOK([]string{"initdb", "--sync-only", "--no-sync-data-files", datadir},
		"--no-sync-data-files")
	p.commandFails([]string{"initdb", datadir}, "existing data directory")

	// .pl 83-94
	if supportsSyncfs != 0 {
		p.commandOK(
			[]string{"initdb", "--sync-only", datadir, "--sync-method", "syncfs"},
			"sync method syncfs")
	} else {
		p.commandFails(
			[]string{"initdb", "--sync-only", datadir, "--sync-method", "syncfs"},
			"sync method syncfs")
	}

	// .pl 97-110
	func() {
		if windowsOS || cygwin {
			skip("unix-style permissions not supported on Windows", 2)
			return
		}

		// .pl 103
		datadirGroup := tempdir + "/data_group"

		// .pl 105
		p.commandOK([]string{"initdb", "--allow-group-access", datadirGroup},
			"successful creation with group access")

		// .pl 108
		p.ok(p.checkModeRecursive(datadirGroup, 0o750, 0o640),
			"check PGDATA permissions")
	}()

	// .pl 114
	if withICU {
		// .pl 116
		p.commandFailsLike(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				tempdir + "/data2",
			},
			`initdb: error: locale must be specified if provider is icu`,
			"locale provider ICU requires --icu-locale")

		// .pl 125
		p.commandOK(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				"--icu-locale", "en",
				tempdir + "/data3",
			},
			"option --icu-locale")

		// .pl 134
		p.commandLike(
			[]string{
				"initdb", "--no-sync",
				"--auth", "trust",
				"--locale-provider", "icu",
				"--locale", "und",
				"--lc-collate", "C",
				"--lc-ctype", "C",
				"--lc-messages", "C",
				"--lc-numeric", "C",
				"--lc-monetary", "C",
				"--lc-time", "C",
				tempdir + "/data4",
			},
			`(?ms)^\s+default collation:\s+und\n`,
			"options --locale-provider=icu --locale=und --lc-*=C")

		// .pl 151
		p.commandFailsLike(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				"--icu-locale", "@colNumeric=lower",
				tempdir + "/dataX",
			},
			`could not open collator for locale`,
			"fails for invalid ICU locale")

		// .pl 161
		p.commandFailsLike(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				"--encoding", "SQL_ASCII",
				"--icu-locale", "en",
				tempdir + "/dataX",
			},
			`error: encoding mismatch`,
			"fails for encoding not supported by ICU")

		// .pl 172
		p.commandFailsLike(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				"--icu-locale", "nonsense-nowhere",
				tempdir + "/dataX",
			},
			`error: locale "nonsense-nowhere" has unknown language "nonsense"`,
			"fails for nonsense language")

		// .pl 182
		p.commandFailsLike(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				"--icu-locale", "@colNumeric=lower",
				tempdir + "/dataX",
			},
			`could not open collator for locale "und-u-kn-lower": U_ILLEGAL_ARGUMENT_ERROR`,
			"fails for invalid collation argument")
	} else {
		// .pl 194
		p.commandFails(
			[]string{
				"initdb", "--no-sync",
				"--locale-provider", "icu",
				tempdir + "/data2",
			},
			"locale provider ICU fails since no ICU support")
	}

	// .pl 203
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			tempdir + "/data6",
		},
		"locale provider builtin fails without --locale")

	// .pl 211
	p.commandOK(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--locale", "C",
			tempdir + "/data7",
		},
		"locale provider builtin with --locale")

	// .pl 220
	p.commandOK(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--encoding", "UTF-8",
			"--lc-collate", "C",
			"--lc-ctype", "C",
			"--builtin-locale", "C.UTF-8",
			tempdir + "/data8",
		},
		"locale provider builtin with --encoding=UTF-8 --builtin-locale=C.UTF-8")

	// .pl 232
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--encoding", "SQL_ASCII",
			"--lc-collate", "C",
			"--lc-ctype", "C",
			"--builtin-locale", "C.UTF-8",
			tempdir + "/data9",
		},
		"locale provider builtin with --builtin-locale=C.UTF-8 fails for SQL_ASCII")

	// .pl 245
	p.commandOK(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--lc-ctype", "C",
			"--locale", "C",
			tempdir + "/data10",
		},
		"locale provider builtin with --lc-ctype")

	// .pl 255
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--icu-locale", "en",
			tempdir + "/dataX",
		},
		"fails for locale provider builtin with ICU locale")

	// .pl 264
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "builtin",
			"--icu-rules", `""`,
			tempdir + "/dataX",
		},
		"fails for locale provider builtin with ICU rules")

	// .pl 273
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "xyz",
			tempdir + "/dataX",
		},
		"fails for invalid locale provider")

	// .pl 281
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--locale-provider", "libc",
			"--icu-locale", "en",
			tempdir + "/dataX",
		},
		"fails for invalid option combination")

	// .pl 290
	p.commandFails(
		[]string{
			"initdb", "--no-sync",
			"--set", "foo=bar",
			tempdir + "/dataX",
		},
		"fails for invalid --set option")

	// .pl 300
	p.commandOK(
		[]string{
			"initdb", "--no-sync",
			"--set", "work_mem=128",
			"--set", "Work_Mem=256",
			"--set", "WORK_MEM=512",
			tempdir + "/dataY",
		},
		"multiple --set options with different case")

	// .pl 310-313
	conf := p.slurpFile(tempdir + "/dataY/postgresql.conf")
	p.ok(!perlMatch(perlRE(t, `(?m)^WORK_MEM = `), conf), "WORK_MEM should not be configured")
	p.ok(!perlMatch(perlRE(t, `(?m)^Work_Mem = `), conf), "Work_Mem should not be configured")
	p.ok(perlMatch(perlRE(t, `(?m)^work_mem = 512`), conf), "work_mem should be in config")

	// .pl 316
	datadirNochecksums := tempdir + "/data_no_checksums"

	// .pl 318
	p.commandOK([]string{"initdb", "--no-data-checksums", datadirNochecksums},
		"successful creation without data checksums")

	// .pl 322
	p.commandLike(
		[]string{"pg_controldata", datadirNochecksums},
		`Data page checksum version:.*0`,
		"checksums are disabled in control file")

	// .pl 330
	p.commandFails(
		[]string{"pg_checksums", "--pgdata", datadirNochecksums},
		"pg_checksums fails with data checksum disabled")

	// .pl 334: done_testing();
}
