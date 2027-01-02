package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BaseTypeGrant: GRANT / REVOKE USAGE ON a user base type or shell
// type rewrites its pg_type row as the same kind of type with the new typacl.
// The ACL re-sync took the composite-type path for base and shell types (they
// share goopg's composite registry), so 002_pg_dump's GRANT USAGE ON TYPE
// dump_test.int42 made it typtype 'c' with record_in, and pg_dump
// --binary-upgrade then died on it. M0110-0001q; output is PG 18.3's.
func TestPort_BaseTypeGrant(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "basetypegrant")
	n.Start()

	n.SafePSQL("postgres", `create schema dump_test;
CREATE TYPE dump_test.int42;
CREATE FUNCTION dump_test.int42_in(cstring) RETURNS dump_test.int42 AS 'int4in' LANGUAGE internal STRICT IMMUTABLE;
CREATE FUNCTION dump_test.int42_out(dump_test.int42) RETURNS cstring AS 'int4out' LANGUAGE internal STRICT IMMUTABLE;
CREATE TYPE dump_test.int42 (internallength = 4, input = dump_test.int42_in, output = dump_test.int42_out, alignment = int4, default = 42, passedbyvalue);
create role regress_dump_test_role;
GRANT USAGE ON TYPE dump_test.int42 TO regress_dump_test_role;
create type dump_test.sh1;
grant usage on type dump_test.sh1 to regress_dump_test_role`)
	const q = "select typname, typtype, typrelid, typlen, typbyval, typalign, typdefault, typinput, typacl from pg_type where typname in ('int42', 'sh1') order by 1"
	want := "int42|b|0|4|t|i|42|dump_test.int42_in|{=U/postgres,postgres=U/postgres,regress_dump_test_role=U/postgres}\n" +
		"sh1|p|0|4|t|i||shell_in|{=U/postgres,postgres=U/postgres,regress_dump_test_role=U/postgres}"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("after GRANT:\ngot  %q\nwant %q", got, want)
	}
	n.SafePSQL("postgres", "revoke usage on type dump_test.int42 from regress_dump_test_role")
	n.Restart()
	want = strings.Replace(want, "{=U/postgres,postgres=U/postgres,regress_dump_test_role=U/postgres}\nsh1", "{=U/postgres,postgres=U/postgres}\nsh1", 1)
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("after REVOKE and a restart:\ngot  %q\nwant %q", got, want)
	}
	if got := n.SafePSQL("postgres", "select '7'::dump_test.int42"); got != "7" {
		t.Errorf("int42 input after the grant: %q", got)
	}
}
