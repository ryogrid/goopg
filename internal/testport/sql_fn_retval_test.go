package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SQLFunctionResultCheck pins M0150-0160: with check_function_bodies
// on, CREATE FUNCTION … LANGUAGE sql checks the final statement's target list
// against the declared result as check_sql_stmt_retval does — assignment
// coercion per column, unknown literals as text, composite and OUT / TABLE
// columns counted — and accepts what PG accepts. Expected messages are
// PostgreSQL 18.3's.
func TestPort_SQLFunctionResultCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "sqlfnretval")
	n.Start()

	n.SafePSQL("postgres", "create table tt(a int, b text)")
	for _, tc := range []struct{ sql, detail string }{
		{`create function b2() returns int language sql as 'select ''x''::text'`, "Actual return type is text."},
		{`create function b5() returns tt language sql as 'select 1, ''x''::text, 3'`, "Final statement returns too many columns."},
		{`create function b6() returns tt language sql as 'select 1'`, "Final statement returns too few columns."},
		{`create function b7() returns tt language sql as 'select ''x''::text, 1'`, "Final statement returns text instead of integer at column 1."},
		{`create function b10() returns setof int language sql as 'select now()'`, "Actual return type is timestamp with time zone."},
		{`create function b16() returns table(a int, b int) language sql as 'select 1, ''q''::text'`, "Final statement returns text instead of integer at column 2."},
		{`create function b18() returns int language sql begin atomic select 'x'::text; end`, "Actual return type is text."},
		{`create function b21() returns int language sql as 'select null'`, "Actual return type is text."},
		{`create function c2(x text) returns int language sql as 'select $1'`, "Actual return type is text."},
		{`create function c9() returns int language sql as 'insert into tt values (1, ''a'') returning b'`, "Actual return type is text."},
	} {
		_, err := n.PSQL("postgres", tc.sql)
		if err == nil || !strings.Contains(err.Error(), "return type mismatch") || !strings.Contains(err.Error(), "DETAIL:  "+tc.detail) {
			t.Errorf("%s: want DETAIL %q, got %v", tc.sql, tc.detail, err)
		}
	}
	n.SafePSQL("postgres", `create function ok1() returns int language sql as 'select 1::int8';
create function ok2() returns text language sql as 'select 1';
create function ok3() returns tt language sql as 'select 1, ''y''';
create function ok4(out a int, out b text) language sql as 'select 1, now()';
create function ok5() returns setof tt language sql as 'select a, b from tt';
create function ok6() returns record language sql as 'select 1, 2';
create function ok7() returns bigint language sql as 'select count(*) from tt';
set check_function_bodies = off;
create function ok8() returns int language sql as 'select ''x''::text'`)
}
