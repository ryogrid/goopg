package testport

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const loadedModules = "SELECT string_agg(module_name, ',' ORDER BY module_name) FROM pg_get_loaded_modules()"

// TestPort_PreloadLibraries: the three preload settings load a library before
// the session's first statement; the messages are PostgreSQL's.
func TestPort_PreloadLibraries(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.AppendConf("shared_preload_libraries = 'postgres_fdw'")
	n.Start()
	if got := n.SafePSQL("postgres", loadedModules); got != "postgres_fdw" {
		t.Errorf("shared_preload_libraries: %q", got)
	}
	n.SafePSQL("postgres", "CREATE ROLE r LOGIN; ALTER ROLE postgres SET session_preload_libraries = pg_prewarm, '$libdir/plpgsql'")
	if got := n.SafePSQL("postgres", loadedModules); got != "pg_prewarm,plpgsql,postgres_fdw" {
		t.Errorf("session_preload_libraries: %q", got)
	}
	for value, want := range map[string]string{
		"x":    `FATAL:  could not access file "$libdir/plugins/x": No such file or directory`,
		"/a/x": `FATAL:  access to library "/a/x" is not allowed`,
	} {
		_, stderr, exit := n.PSQLConnstr(n.ConnStr()+" options='-c local_preload_libraries="+value+"'", "SELECT 1", true)
		if exit == 0 || !strings.Contains(stderr, want) {
			t.Errorf("local_preload_libraries=%s: %d %s", value, exit, stderr)
		}
	}
}

// TestPort_ExtensionRestart: extensions, their members and their schema are
// read back from the heap, in each database, and pg_dump writes the extension
// instead of its members.
func TestPort_ExtensionRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `
		CREATE ROLE ext_owner SUPERUSER;
		SET ROLE ext_owner;
		CREATE SCHEMA ext;
		CREATE EXTENSION pg_prewarm SCHEMA ext VERSION '1.1';
		CREATE TABLE member (a int);
		CREATE TABLE left_again (a int);
		ALTER EXTENSION pg_prewarm ADD TABLE member;
		ALTER EXTENSION pg_prewarm ADD TABLE left_again;
		ALTER EXTENSION pg_prewarm DROP TABLE left_again;
		CREATE OPERATOR ext.<+> (LEFTARG = int, RIGHTARG = int, FUNCTION = int4lt);
		ALTER EXTENSION pg_prewarm ADD OPERATOR ext.<+> (int, int);
		CREATE TEXT SEARCH CONFIGURATION ext.conf (COPY = pg_catalog.english);
		ALTER EXTENSION pg_prewarm ADD TEXT SEARCH CONFIGURATION ext.conf;`)
	n.SafePSQL("postgres", "CREATE DATABASE other")
	n.SafePSQL("other", "CREATE EXTENSION pg_prewarm")

	const state = `
		SELECT extname, extowner::regrole, extnamespace::regnamespace, extrelocatable, extversion,
		       obj_description(oid, 'pg_extension') FROM pg_extension ORDER BY 1;
		SELECT pg_describe_object(classid, objid, 0) FROM pg_depend
		  WHERE refclassid = 'pg_extension'::regclass AND deptype = 'e' AND objid >= 16384 ORDER BY 1`
	want := map[string]string{
		"postgres": `pg_prewarm|ext_owner|ext|t|1.1|prewarm relation data
plpgsql|postgres|pg_catalog|f|1.0|PL/pgSQL procedural language
function ext.pg_prewarm(regclass,text,text,bigint,bigint)
operator ext.<+>(integer,integer)
table member
text search configuration ext.conf
type member
type member[]`,
		"other": `pg_prewarm|postgres|public|t|1.2|prewarm relation data
plpgsql|postgres|pg_catalog|f|1.0|PL/pgSQL procedural language
function autoprewarm_dump_now()
function autoprewarm_start_worker()
function pg_prewarm(regclass,text,text,bigint,bigint)`,
	}
	check := func(when string) {
		t.Helper()
		for db, w := range want {
			if got := n.SafePSQL(db, state); got != w {
				t.Errorf("%s, %s:\n%s\nwant\n%s", when, db, got, w)
			}
		}
	}
	check("before restart")
	n.Restart()
	check("after restart")

	if _, err := n.PSQL("postgres", "DROP TABLE member"); err == nil || !strings.Contains(err.Error(), "because extension pg_prewarm requires it") {
		t.Errorf("DROP TABLE of a member: %v", err)
	}
	n.SafePSQL("postgres", "DROP TABLE left_again; ALTER TABLE member SET SCHEMA ext; ALTER EXTENSION pg_prewarm UPDATE; ALTER EXTENSION pg_prewarm DROP OPERATOR ext.<+> (int, int); ALTER EXTENSION pg_prewarm SET SCHEMA public")
	n.SafePSQL("other", "DROP EXTENSION pg_prewarm")

	cmd := n.PSQLCommandsCmd(n.ConnStr())
	dump := exec.Command(strings.TrimSuffix(cmd.Path, "psql")+"pg_dump", "-d", n.ConnStr())
	dump.Env = cmd.Env
	out, err := dump.CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	for text, present := range map[string]bool{
		"CREATE EXTENSION IF NOT EXISTS pg_prewarm WITH SCHEMA public;": true,
		"COMMENT ON EXTENSION pg_prewarm IS 'prewarm relation data';":   true,
		"CREATE FUNCTION": false,
		"CREATE TABLE":    false,
		"CREATE TEXT":     false,
	} {
		if strings.Contains(string(out), text) != present {
			t.Errorf("pg_dump: %q present: %v\n%s", text, !present, out)
		}
	}

	n.Restart()
	want["postgres"] = strings.NewReplacer("|ext|", "|public|", "operator ext.<+>(integer,integer)\n", "", " ext.conf", " conf", "|1.1|", "|1.2|",
		"function ext.pg", "function autoprewarm_dump_now()\nfunction autoprewarm_start_worker()\nfunction pg").Replace(want["postgres"])
	want["other"] = "plpgsql|postgres|pg_catalog|f|1.0|PL/pgSQL procedural language"
	check("after the second restart")
}
