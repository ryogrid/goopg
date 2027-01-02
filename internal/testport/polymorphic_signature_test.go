package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PolymorphicSignatureChecked pins M0150-0162: CREATE FUNCTION and
// CREATE PROCEDURE refuse a polymorphic result or OUT parameter that no
// polymorphic input determines, and an internal result without an internal
// input (pg_proc.c ProcedureCreate: check_valid_polymorphic_signature,
// check_valid_internal_signature). Expected messages are PostgreSQL 18.3's.
func TestPort_PolymorphicSignatureChecked(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "polysignature")
	n.Start()

	for _, tc := range []struct{ sql, want string }{
		{"create function f1(anycompatible) returns anycompatiblemultirange as $$ select $1 $$ language sql",
			"DETAIL:  A result of type anycompatiblemultirange requires at least one input of type anycompatiblerange or anycompatiblemultirange."},
		{"create function f3(int) returns anyelement as $$ select 1 $$ language sql",
			"DETAIL:  A result of type anyelement requires at least one input of type anyelement, anyarray, anynonarray, anyenum, anyrange, or anymultirange."},
		{"create function f4(int) returns anycompatible as $$ select 1 $$ language sql",
			"DETAIL:  A result of type anycompatible requires at least one input of type anycompatible, anycompatiblearray, anycompatiblenonarray, anycompatiblerange, or anycompatiblemultirange."},
		{"create function f5(anyelement) returns anyrange as $$ select 1 $$ language sql",
			"DETAIL:  A result of type anyrange requires at least one input of type anyrange or anymultirange."},
		{"create function f8(int, out a anyelement) as $$ select 1 $$ language sql", "cannot determine result data type"},
		{"create function f16(x int) returns table(y anyelement) as $$ select 1 $$ language sql", "cannot determine result data type"},
		{"create procedure p13(out a anyelement) language sql as $$ select 1 $$", "cannot determine result data type"},
		{"create function f10(int) returns internal as 'int4in' language internal", `unsafe use of pseudo-type "internal"`},
	} {
		if _, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.sql, tc.want, err)
		}
	}
	n.SafePSQL("postgres", `create function ok6(anyrange) returns anymultirange as $$ select null::int4multirange $$ language sql;
create function ok7(anyelement) returns anyarray as $$ select array[$1] $$ language sql;
create function ok9(anyelement, out a anyelement, out b int) as $$ select $1, 1 $$ language sql;
create function ok11(anycompatiblearray) returns anycompatible as $$ select $1[1] $$ language sql;
create function ok14(variadic anyarray) returns anyelement as $$ select $1[1] $$ language sql`)
	if got := n.SafePSQL("postgres", "select count(*) from pg_proc where proname ~ '^(f|p)[0-9]+$'"); got != "0" {
		t.Errorf("refused routines were kept: %s", got)
	}
}
