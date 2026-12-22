package testport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts090Assertions is the number of assertions
// postgres/src/bin/scripts/t/090_reindexdb.pl makes (prove against goopg and
// PG 18.3: Tests=64).
const scripts090Assertions = 64

// TestPort_Scripts090Reindexdb is the faithful M0095-0004n port of
// postgres/src/bin/scripts/t/090_reindexdb.pl, transcribed in order over the
// Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 090: a/n"). It replaces the stub that only ran
// `reindexdb postgres`; the engine work it needed is M0095-0004n1–n5
// (regclass for pg_toast names, catalog indexes in pg_index, new
// relfilenodes and OIDs for REINDEX [SYSTEM|CONCURRENTLY], the refusals).
func TestPort_Scripts090Reindexdb(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "090_reindexdb.pl")
	defer func() {
		t.Logf("tap scripts 090 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts090Assertions, p.seen)
		if !t.Failed() && p.seen != scripts090Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts090Assertions)
		}
	}()

	p.programHelpOK("reindexdb")
	p.programVersionOK("reindexdb")
	p.programOptionsHandlingOK("reindexdb")

	// my $node = PostgreSQL::Test::Cluster->new('main'); $node->init; $node->start;
	node := tapnode.NewGoopg(t, repo, "main")
	node.AppendConf("log_line_prefix = '%m [%p] %q%a '")
	node.AppendConf("log_statement = all")
	node.Start()
	p.node = node
	p.setEnv("PGHOST", node.Host())
	p.setEnv("PGPORT", node.Port())
	p.setEnv("PGUSER", node.User())

	// $ENV{PGOPTIONS} = '--client-min-messages=WARNING';
	p.setEnv("PGOPTIONS", "--client-min-messages=WARNING")

	safePSQL := func(db, sql string) string {
		t.Helper()
		out, err := node.PSQL(db, sql)
		if err != nil {
			t.Fatalf("safe_psql %s: %v", db, err)
		}
		return strings.TrimRight(out, "\n")
	}
	issuesSQLLike := func(cmd []string, expected, name string) {
		t.Helper()
		offset := node.LogSize()
		p.ok(p.runLog(cmd), strings.Join(cmd, " ")+" exit code 0")
		p.like(node.LogFrom(offset), expected, name+": SQL found in server log")
	}
	commandChecksAll := func(cmd []string, stat int, errs []string, name string) {
		t.Helper()
		p.utilsCommandChecksAll(cmd, stat, nil, errs, name)
	}

	// Create a tablespace for testing.
	tbspacePath := filepath.Join(p.basedir, "regress_reindex_tbspace")
	if err := os.Mkdir(tbspacePath, 0o700); err != nil {
		t.Fatalf("cannot create directory %s: %v", tbspacePath, err)
	}
	const tbspaceName = "reindex_tbspace"
	safePSQL("postgres", "CREATE TABLESPACE "+tbspaceName+" LOCATION '"+tbspacePath+"';")

	// Use text as data type to get a toast table.
	safePSQL("postgres", "CREATE TABLE test1 (a text); CREATE INDEX test1x ON test1 (a);")
	// Collect toast table and index names of this relation, for later use.
	toastTable := safePSQL("postgres",
		"SELECT reltoastrelid::regclass FROM pg_class WHERE oid = 'test1'::regclass;")
	toastIndex := safePSQL("postgres",
		"SELECT indexrelid::regclass FROM pg_index WHERE indrelid = '"+toastTable+"'::regclass;")

	// Set of SQL queries to cross-check the state of relfilenodes across
	// REINDEX operations.
	safePSQL("postgres",
		"CREATE TABLE index_relfilenodes (parent regclass, indname text, indoid oid, relfilenode oid);")
	const fetchToastRelfilenodes = `SELECT b.oid::regclass, c.oid::regclass::text, c.oid, c.relfilenode
  FROM pg_class a
    JOIN pg_class b ON (a.oid = b.reltoastrelid)
    JOIN pg_index i on (a.oid = i.indrelid)
    JOIN pg_class c on (i.indexrelid = c.oid)
  WHERE b.oid IN ('pg_constraint'::regclass, 'test1'::regclass)`
	const fetchIndexRelfilenodes = `SELECT i.indrelid, a.oid::regclass::text, a.oid, a.relfilenode
  FROM pg_class a
    JOIN pg_index i ON (i.indexrelid = a.oid)
  WHERE a.relname IN ('pg_constraint_oid_index', 'test1x')`
	saveRelfilenodes := "INSERT INTO index_relfilenodes " + fetchToastRelfilenodes + ";" +
		"INSERT INTO index_relfilenodes " + fetchIndexRelfilenodes + ";"
	// Perl's qq() turns \\d into \d inside the regexp_replace pattern and
	// \\1 / \\2 into \1 / \2 in the replacement.
	const compareRelfilenodes = `SELECT b.parent::regclass,
  regexp_replace(b.indname::text, '(pg_toast.pg_toast_)\d+(_index)', '\1<oid>\2'),
  CASE WHEN a.oid = b.indoid THEN 'OID is unchanged'
    ELSE 'OID has changed' END,
  CASE WHEN a.relfilenode = b.relfilenode THEN 'relfilenode is unchanged'
    ELSE 'relfilenode has changed' END
  FROM index_relfilenodes b
    JOIN pg_class a ON b.indname::text = a.oid::regclass::text
  ORDER BY b.parent::text, b.indname::text`

	// Save the set of relfilenodes and compare them.
	safePSQL("postgres", saveRelfilenodes)
	issuesSQLLike([]string{"reindexdb", "postgres"},
		`statement: REINDEX DATABASE postgres;`, "SQL REINDEX run")
	p.is(safePSQL("postgres", compareRelfilenodes),
		`pg_constraint|pg_constraint_oid_index|OID is unchanged|relfilenode is unchanged
pg_constraint|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode is unchanged
test1|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode has changed
test1|test1x|OID is unchanged|relfilenode has changed`,
		"relfilenode change after REINDEX DATABASE")

	// Re-save and run the second one.
	safePSQL("postgres", "TRUNCATE index_relfilenodes; "+saveRelfilenodes)
	issuesSQLLike([]string{"reindexdb", "--system", "postgres"},
		`statement: REINDEX SYSTEM postgres;`, "reindex system tables")
	p.is(safePSQL("postgres", compareRelfilenodes),
		`pg_constraint|pg_constraint_oid_index|OID is unchanged|relfilenode has changed
pg_constraint|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode has changed
test1|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode is unchanged
test1|test1x|OID is unchanged|relfilenode is unchanged`,
		"relfilenode change after REINDEX SYSTEM")

	issuesSQLLike([]string{"reindexdb", "--table", "test1", "postgres"},
		`statement: REINDEX TABLE public\.test1;`, "reindex specific table")
	issuesSQLLike([]string{"reindexdb", "--table", "test1", "--tablespace", tbspaceName, "postgres"},
		`statement: REINDEX \(TABLESPACE `+tbspaceName+`\) TABLE public\.test1;`,
		"reindex specific table on tablespace")
	issuesSQLLike([]string{"reindexdb", "--index", "test1x", "postgres"},
		`statement: REINDEX INDEX public\.test1x;`, "reindex specific index")
	issuesSQLLike([]string{"reindexdb", "--schema", "pg_catalog", "postgres"},
		`statement: REINDEX SCHEMA pg_catalog;`, "reindex specific schema")
	issuesSQLLike([]string{"reindexdb", "--verbose", "--table", "test1", "postgres"},
		`statement: REINDEX \(VERBOSE\) TABLE public\.test1;`, "reindex with verbose output")
	issuesSQLLike([]string{"reindexdb", "--verbose", "--table", "test1", "--tablespace", tbspaceName, "postgres"},
		`statement: REINDEX \(VERBOSE, TABLESPACE `+tbspaceName+`\) TABLE public\.test1;`,
		"reindex with verbose output and tablespace")

	// Same with --concurrently.
	safePSQL("postgres", "TRUNCATE index_relfilenodes; "+saveRelfilenodes)
	issuesSQLLike([]string{"reindexdb", "--concurrently", "postgres"},
		`statement: REINDEX DATABASE CONCURRENTLY postgres;`, "SQL REINDEX CONCURRENTLY run")
	p.is(safePSQL("postgres", compareRelfilenodes),
		`pg_constraint|pg_constraint_oid_index|OID is unchanged|relfilenode is unchanged
pg_constraint|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode is unchanged
test1|pg_toast.pg_toast_<oid>_index|OID has changed|relfilenode has changed
test1|test1x|OID has changed|relfilenode has changed`,
		"OID change after REINDEX DATABASE CONCURRENTLY")

	issuesSQLLike([]string{"reindexdb", "--concurrently", "--table", "test1", "postgres"},
		`statement: REINDEX TABLE CONCURRENTLY public\.test1;`, "reindex specific table concurrently")
	issuesSQLLike([]string{"reindexdb", "--concurrently", "--index", "test1x", "postgres"},
		`statement: REINDEX INDEX CONCURRENTLY public\.test1x;`, "reindex specific index concurrently")
	issuesSQLLike([]string{"reindexdb", "--concurrently", "--schema", "public", "postgres"},
		`statement: REINDEX SCHEMA CONCURRENTLY public;`, "reindex specific schema concurrently")
	p.commandFails([]string{"reindexdb", "--concurrently", "--system", "postgres"},
		"reindex system tables concurrently")
	issuesSQLLike([]string{"reindexdb", "--concurrently", "--verbose", "--table", "test1", "postgres"},
		`statement: REINDEX \(VERBOSE\) TABLE CONCURRENTLY public\.test1;`,
		"reindex with verbose output concurrently")
	issuesSQLLike([]string{"reindexdb", "--concurrently", "--verbose", "--table", "test1", "--tablespace", tbspaceName, "postgres"},
		`statement: REINDEX \(VERBOSE, TABLESPACE `+tbspaceName+`\) TABLE CONCURRENTLY public\.test1;`,
		"reindex concurrently with verbose output and tablespace")

	// REINDEX TABLESPACE on toast indexes and tables fails.
	commandChecksAll([]string{"reindexdb", "--table", toastTable, "--tablespace", tbspaceName, "postgres"},
		1, []string{`cannot move system relation`}, "reindex toast table with tablespace")
	commandChecksAll([]string{"reindexdb", "--concurrently", "--table", toastTable, "--tablespace", tbspaceName, "postgres"},
		1, []string{`cannot move system relation`}, "reindex toast table concurrently with tablespace")
	commandChecksAll([]string{"reindexdb", "--index", toastIndex, "--tablespace", tbspaceName, "postgres"},
		1, []string{`cannot move system relation`}, "reindex toast index with tablespace")
	commandChecksAll([]string{"reindexdb", "--concurrently", "--index", toastIndex, "--tablespace", tbspaceName, "postgres"},
		1, []string{`cannot move system relation`}, "reindex toast index concurrently with tablespace")

	// connection strings
	p.commandOK([]string{"reindexdb", "--echo", "--table=pg_am", "dbname=template1"},
		"reindexdb table with connection string")
	p.commandOK([]string{"reindexdb", "--echo", "dbname=template1"},
		"reindexdb database with connection string")
	p.commandOK([]string{"reindexdb", "--echo", "--system", "dbname=template1"},
		"reindexdb system with connection string")

	// parallel processing
	safePSQL("postgres", `
	CREATE SCHEMA s1;
	CREATE TABLE s1.t1(id integer);
	CREATE INDEX ON s1.t1(id);
	CREATE INDEX i1 ON s1.t1(id);
	CREATE SCHEMA s2;
	CREATE TABLE s2.t2(id integer);
	CREATE INDEX ON s2.t2(id);
	CREATE INDEX i2 ON s2.t2(id);
	-- empty schema
	CREATE SCHEMA s3;
`)
	p.commandFails([]string{"reindexdb", "--jobs", "2", "--system", "postgres"},
		"parallel reindexdb cannot process system catalogs")
	p.commandOK([]string{"reindexdb", "--jobs", "2", "--index", "s1.i1", "--index", "s2.i2",
		"--index", "s1.t1_id_idx", "--index", "s2.t2_id_idx", "postgres"},
		"parallel reindexdb for indices")
	// Note that the ordering of the commands is not stable, so the second
	// command for s2.t2 is not checked after.
	issuesSQLLike([]string{"reindexdb", "--jobs", "2", "--schema", "s1", "--schema", "s2", "postgres"},
		`statement: REINDEX TABLE s1.t1;`, "parallel reindexdb for schemas does a per-table REINDEX")
	p.commandOK([]string{"reindexdb", "--jobs", "2", "--schema", "s3"},
		"parallel reindexdb with empty schema")
	p.commandOK([]string{"reindexdb", "--jobs", "2", "--concurrently", "--dbname", "postgres"},
		"parallel reindexdb on database, concurrently")

	// combinations of objects
	issuesSQLLike([]string{"reindexdb", "--system", "--table", "test1", "postgres"},
		`statement: REINDEX SYSTEM postgres;`, "specify both --system and --table")
	issuesSQLLike([]string{"reindexdb", "--system", "--index", "test1x", "postgres"},
		`statement: REINDEX INDEX public.test1x;`, "specify both --system and --index")
	issuesSQLLike([]string{"reindexdb", "--system", "--schema", "pg_catalog", "postgres"},
		`statement: REINDEX SCHEMA pg_catalog;`, "specify both --system and --schema")
}
