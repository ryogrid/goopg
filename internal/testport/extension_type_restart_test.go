package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ExtensionTypeRestart: a type of an extension and its uses are read back from
// the heap, follow ALTER EXTENSION ... SET SCHEMA, and survive a dump, which names the
// type with its schema.
func TestPort_ExtensionTypeRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `
		CREATE EXTENSION hstore WITH SCHEMA public;
		CREATE DOMAIN dom AS public.hstore;
		CREATE TABLE t (a int, b public.hstore, c hstore[], d dom);
		INSERT INTO t VALUES (1, 'b=>2, a=>NULL', '{"a=>1"}', 'c=>3'), (2, NULL, NULL, NULL);
		CREATE FUNCTION f(v public.hstore) RETURNS public.hstore LANGUAGE sql AS 'SELECT v';`)

	check := func(db, when, schema string) {
		t.Helper()
		const state = `SET search_path = pg_catalog;
			SELECT * FROM public.t ORDER BY a;
			SELECT string_agg(format_type(atttypid, atttypmod), ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'public.t'::regclass AND attnum > 0;
			SELECT 'public.f'::regproc::regprocedure, public.f('z=>1'), pg_typeof(public.f(''));
			SELECT format_type(typbasetype, -1) FROM pg_type WHERE typname = 'dom';
			SELECT pg_describe_object(classid, objid, 0) FROM pg_depend
			  WHERE refclassid = 'pg_extension'::regclass AND classid = 'pg_type'::regclass ORDER BY 1`
		want := strings.ReplaceAll(`1|"a"=>NULL, "b"=>"2"|{"\"a\"=>\"1\""}|"c"=>"3"
2|||
integer,S.hstore,S.hstore[],public.dom
public.f(S.hstore)|"z"=>"1"|S.hstore
S.hstore
type S.ghstore
type S.ghstore[]
type S.hstore
type S.hstore[]`, "S.", schema+".")
		if got := n.SafePSQL(db, state); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}
	check("postgres", "created", "public")
	n.Restart()
	check("postgres", "after a restart", "public")
	n.SafePSQL("postgres", "CREATE SCHEMA x; ALTER EXTENSION hstore SET SCHEMA x")
	check("postgres", "after SET SCHEMA", "x")
	n.Restart()
	check("postgres", "after SET SCHEMA and a restart", "x")

	file := filepath.Join(t.TempDir(), "t.bin")
	n.SafePSQL("postgres", "CREATE TABLE bin AS SELECT a, b, d FROM t WHERE false; COPY t (a, b, d) TO '"+file+"' WITH (FORMAT binary); COPY bin FROM '"+file+"' WITH (FORMAT binary)")
	if got := n.SafePSQL("postgres", "SELECT a, b, d FROM t EXCEPT ALL SELECT * FROM bin; SELECT count(*) FROM bin; DROP TABLE bin"); got != "2" {
		t.Errorf("COPY in binary format: %s", got)
	}

	cmd := n.PSQLCommandsCmd(n.ConnStr())
	script := filepath.Join(t.TempDir(), "dump.sql")
	dump := exec.Command(strings.TrimSuffix(cmd.Path, "psql")+"pg_dump", "-d", n.ConnStr(), "-f", script)
	dump.Env = cmd.Env
	if out, err := dump.CombinedOutput(); err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	n.SafePSQL("postgres", "CREATE DATABASE restored")
	n.SafePSQL("restored", `\i `+script)
	check("restored", "restored", "x")
}
