package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ShellTypeSchema: the shell CREATE FUNCTION makes for an undefined
// result type goes to the schema the name is qualified with
// (TypeShellMake with QualifiedNameGetCreationNamespace), a qualified
// argument type finds it, CREATE TYPE completes it there with its array,
// and a composite type can use it — 002_pg_dump's int42 setup. The rows
// keep their schema across a restart. M0150-0137 (the second schema with a
// type of the same name is M0150-0167). Output is PG 18.3's.
func TestPort_ShellTypeSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "shelltypeschema")
	n.Start()

	n.SafePSQL("postgres", `CREATE SCHEMA dump_test;
CREATE FUNCTION dump_test.int42_in(cstring) RETURNS dump_test.int42 AS 'int4in' LANGUAGE internal STRICT IMMUTABLE;
CREATE FUNCTION dump_test.int42_out(dump_test.int42) RETURNS cstring AS 'int4out' LANGUAGE internal STRICT IMMUTABLE;
CREATE TYPE dump_test.int42 (internallength = 4, input = dump_test.int42_in, output = dump_test.int42_out, alignment = int4, default = '42', passedbyvalue);
CREATE TYPE dump_test.composite AS (f1 int, f2 dump_test.int42);
CREATE TYPE public.shell2`)
	checks := []struct{ sql, want string }{
		{"select typname || ' ' || typnamespace::regnamespace || ' ' || typisdefined from pg_type where typname in ('int42', '_int42', 'shell2') order by 1",
			"_int42 dump_test true\nint42 dump_test true\nshell2 public false"},
		{"select '7'::dump_test.int42", "7"},
		{"select ('(1,5)'::dump_test.composite).f2", "5"},
		{"select pg_get_function_arguments('dump_test.int42_out'::regproc)", "dump_test.int42"},
	}
	run := func(when string) {
		for _, tc := range checks {
			if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
				t.Errorf("%s: %s:\ngot  %q\nwant %q", when, tc.sql, got, tc.want)
			}
		}
	}
	run("before restart")
	n.Restart()
	run("after restart")
}
