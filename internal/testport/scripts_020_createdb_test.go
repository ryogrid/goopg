package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts020Assertions is the number of assertions
// postgres/src/bin/scripts/t/020_createdb.pl makes with $ENV{with_icu} ne
// 'yes' (prove against goopg and PG 18.3: Tests=52): program_help_ok 4 +
// program_version_ok 3 + program_options_handling_ok 2 = 9; two
// issues_sql_like = 13; the no-ICU command_fails = 14; the nine
// tbuiltin1..9 command_ok/command_fails = 23; already-exists and invalid
// provider = 25; foobar3 issues_sql_like = 27; the shared-dependency like =
// 28; four command_checks_all (status + stdout + stderr) = 40; four
// strategy issues_sql_like = 48; foobar8 issues_sql_like = 50; the two
// ok()s = 52.
const scripts020Assertions = 52

// TestPort_Scripts020Createdb is the faithful M0095-0004m port of
// postgres/src/bin/scripts/t/020_createdb.pl, transcribed in order over the
// Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 020: a/n").
//
// with_icu: the build under test is goopg, which has no ICU provider ("ICU
// is not supported in this build", as a --without-icu PostgreSQL), so the
// .pl's else branch runs; with_icu=yes in the environment selects the ICU
// branch, which goopg cannot pass yet (M0150-0105).
func TestPort_Scripts020Createdb(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	if os.Getenv("with_icu") == "yes" {
		t.Skip("with_icu=yes: goopg has no ICU locale provider (M0150-0105)")
	}

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "020_createdb.pl")
	defer func() {
		t.Logf("tap scripts 020 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts020Assertions, p.seen)
		if !t.Failed() && p.seen != scripts020Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts020Assertions)
		}
	}()

	p.programHelpOK("createdb")
	p.programVersionOK("createdb")
	p.programOptionsHandlingOK("createdb")

	// my $node = PostgreSQL::Test::Cluster->new('main'); $node->init; $node->start;
	node := tapnode.NewGoopg(t, repo, "main")
	// Cluster.pm init appends these to postgresql.conf; tapnode's goopg node
	// does not, and every issues_sql_like below reads the log_statement
	// lines. (restart_after_crash and log_replication_commands, also
	// appended there, are not GUCs goopg has yet — M0150-0098.)
	node.AppendConf("log_line_prefix = '%m [%p] %q%a '")
	node.AppendConf("log_statement = all")
	node.Start()
	p.node = node
	// Cluster.pm's command_* and issues_sql_like run under _get_env(): the
	// Utils-scrubbed environment plus the node's PGHOST / PGPORT. The role
	// is the node's superuser (Cluster.pm's is the OS user initdb names).
	p.setEnv("PGHOST", node.Host())
	p.setEnv("PGPORT", node.Port())
	p.setEnv("PGUSER", node.User())

	// issues_sql_like: run_log the command, ok(exit 0), then like() over the
	// server log written since the command started.
	issuesSQLLike := func(cmd []string, expected, name string) {
		t.Helper()
		offset := node.LogSize()
		p.ok(p.runLog(cmd), strings.Join(cmd, " ")+" exit code 0")
		p.like(node.LogFrom(offset), expected, name+": SQL found in server log")
	}
	// $node->psql(db, sql, on_error_die => 1) in list context: ($ret, $stdout, $stderr).
	psqlDie := func(db, sql string) (int, string) {
		t.Helper()
		out, err := node.PSQL(db, sql)
		if err != nil {
			t.Fatalf("psql %s: %v", db, err)
		}
		return 0, out
	}

	issuesSQLLike([]string{"createdb", "foobar1"},
		`statement: CREATE DATABASE foobar1`,
		"SQL CREATE DATABASE run")
	issuesSQLLike([]string{"createdb", "--locale", "C", "--encoding", "LATIN1", "--template", "template0", "foobar2"},
		`statement: CREATE DATABASE foobar2 ENCODING 'LATIN1'`,
		"create database with encoding")

	// $ENV{with_icu} ne 'yes'.
	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "icu", "foobar4"},
		"create database with ICU fails since no ICU support")

	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "tbuiltin1"},
		`create database with provider "builtin" fails without --locale`)
	p.commandOK([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--locale", "C", "tbuiltin2"},
		`create database with provider "builtin" and locale "C"`)
	p.commandOK([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--locale", "C", "--lc-collate", "C", "tbuiltin3"},
		`create database with provider "builtin" and LC_COLLATE=C`)
	p.commandOK([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--locale", "C", "--lc-ctype", "C", "tbuiltin4"},
		`create database with provider "builtin" and LC_CTYPE=C`)
	p.commandOK([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--lc-collate", "C", "--lc-ctype", "C",
		"--encoding", "UTF-8", "--builtin-locale", "C.UTF8", "tbuiltin5"},
		"create database with --builtin-locale C.UTF-8 and -E UTF-8")
	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--lc-collate", "C", "--lc-ctype", "C",
		"--encoding", "LATIN1", "--builtin-locale", "C.UTF-8", "tbuiltin6"},
		"create database with --builtin-locale C.UTF-8 and -E LATIN1")
	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--locale", "C", "--icu-locale", "en", "tbuiltin7"},
		`create database with provider "builtin" and ICU_LOCALE="en"`)
	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "builtin", "--locale", "C", "--icu-rules", `""`, "tbuiltin8"},
		`create database with provider "builtin" and ICU_RULES=""`)
	p.commandFails([]string{"createdb", "--template", "template1", "--locale-provider", "builtin", "--locale", "C", "tbuiltin9"},
		`create database with provider "builtin" not matching template`)

	p.commandFails([]string{"createdb", "foobar1"}, "fails if database already exists")
	p.commandFails([]string{"createdb", "--template", "template0", "--locale-provider", "xyz", "foobarX"},
		"fails for invalid locale provider")

	// Check use of templates with shared dependencies copied from the template.
	_, _ = psqlDie("foobar2", `CREATE ROLE role_foobar;
CREATE TABLE tab_foobar (id int);
ALTER TABLE tab_foobar owner to role_foobar;
CREATE POLICY pol_foobar ON tab_foobar FOR ALL TO role_foobar;`)
	issuesSQLLike([]string{"createdb", "--locale", "C", "--template", "foobar2", "foobar3"},
		`statement: CREATE DATABASE foobar3 TEMPLATE foobar2 LOCALE 'C'`,
		"create database with template")
	_, stdout := psqlDie("foobar3", `SELECT pg_describe_object(classid, objid, objsubid) AS obj,
       pg_describe_object(refclassid, refobjid, 0) AS refobj
   FROM pg_shdepend s JOIN pg_database d ON (d.oid = s.dbid)
   WHERE d.datname = 'foobar3' ORDER BY obj;`)
	p.like(stdout, `^policy pol_foobar on table tab_foobar\|role role_foobar
table tab_foobar\|role role_foobar$`,
		"shared dependencies copied over to target database")

	// Check quote handling with incorrect option values.
	p.utilsCommandChecksAll([]string{"createdb", "--encoding", "foo'; SELECT '1", "foobar2"}, 1,
		[]string{`^$`},
		[]string{`(?s)^createdb: error: "foo'; SELECT '1" is not a valid encoding name`},
		"createdb with incorrect --encoding")
	p.utilsCommandChecksAll([]string{"createdb", "--lc-collate", "foo'; SELECT '1", "foobar2"}, 1,
		[]string{`^$`},
		[]string{`(?s)^createdb: error: database creation failed: ERROR:  invalid LC_COLLATE locale name|^createdb: error: database creation failed: ERROR:  new collation \(foo'; SELECT '1\) is incompatible with the collation of the template database`},
		"createdb with incorrect --lc-collate")
	p.utilsCommandChecksAll([]string{"createdb", "--lc-ctype", "foo'; SELECT '1", "foobar2"}, 1,
		[]string{`^$`},
		[]string{`(?s)^createdb: error: database creation failed: ERROR:  invalid LC_CTYPE locale name|^createdb: error: database creation failed: ERROR:  new LC_CTYPE \(foo'; SELECT '1\) is incompatible with the LC_CTYPE of the template database`},
		"createdb with incorrect --lc-ctype")
	p.utilsCommandChecksAll([]string{"createdb", "--strategy", "foo", "foobar2"}, 1,
		[]string{`^$`},
		[]string{`(?s)^createdb: error: database creation failed: ERROR:  invalid create database strategy "foo"`},
		"createdb with incorrect --strategy")

	// Check database creation strategy
	issuesSQLLike([]string{"createdb", "--template", "foobar2", "--strategy", "wal_log", "foobar6"},
		`statement: CREATE DATABASE foobar6 STRATEGY wal_log TEMPLATE foobar2`,
		"create database with WAL_LOG strategy")
	issuesSQLLike([]string{"createdb", "--template", "foobar2", "--strategy", "WAL_LOG", "foobar6s"},
		`statement: CREATE DATABASE foobar6s STRATEGY "WAL_LOG" TEMPLATE foobar2`,
		"create database with WAL_LOG strategy")
	issuesSQLLike([]string{"createdb", "--template", "foobar2", "--strategy", "file_copy", "foobar7"},
		`statement: CREATE DATABASE foobar7 STRATEGY file_copy TEMPLATE foobar2`,
		"create database with FILE_COPY strategy")
	issuesSQLLike([]string{"createdb", "--template", "foobar2", "--strategy", "FILE_COPY", "foobar7s"},
		`statement: CREATE DATABASE foobar7s STRATEGY "FILE_COPY" TEMPLATE foobar2`,
		"create database with FILE_COPY strategy")

	// Create database owned by role_foobar.
	issuesSQLLike([]string{"createdb", "--template", "foobar2", "--owner", "role_foobar", "foobar8"},
		`statement: CREATE DATABASE foobar8 OWNER role_foobar TEMPLATE foobar2`,
		"create database with owner role_foobar")
	ret, _ := psqlDie("foobar2", "DROP OWNED BY role_foobar;")
	p.ok(ret == 0, "DROP OWNED BY role_foobar")
	ret, _ = psqlDie("foobar2", "DROP DATABASE foobar8;")
	p.ok(ret == 0, "DROP DATABASE foobar8")
}
