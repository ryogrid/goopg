package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RangeSubtypeRestart: a range type over a type of a user is read back with its
// subtype, also when the subtype has a higher OID than the range's array type.
func TestPort_RangeSubtypeRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `
		CREATE SCHEMA d;
		CREATE DOMAIN d.dom AS timestamp;
		CREATE TYPE color AS ENUM ('c', 'b', 'a');
		CREATE TYPE r1 AS RANGE (subtype = d.dom);
		CREATE TYPE r2 AS RANGE (subtype = color);
		CREATE TYPE r3 AS RANGE (subtype = r2);
		CREATE TYPE r4 AS RANGE (subtype = timestamp(3) with time zone);
		CREATE TYPE c AS (a r2, b timestamp(3) with time zone, d dec(4,2), e "char");
		CREATE TABLE t (a r1, b r2);
		INSERT INTO t VALUES ('[2000-01-01,)', '[c,b]')`)
	const state = `
		SELECT rngtypid::regtype, rngsubtype::regtype, typalign FROM pg_range JOIN pg_type t ON t.oid = rngtypid WHERE t.oid >= 16384 ORDER BY 1;
		SELECT string_agg(format_type(atttypid, atttypmod), ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = (SELECT typrelid FROM pg_type WHERE typname = 'c');
		SELECT b @> 'b'::color, b @> 'a'::color, pg_typeof(lower(a)), pg_typeof(upper(b)) FROM t`
	const want = `r1|d.dom|d
r2|color|i
r3|r2|i
r4|timestamp with time zone|d
r2,timestamp(3) with time zone,numeric(4,2),"char"
t|f|d.dom|color`
	for _, when := range []string{"created", "after a restart", "after two restarts"} {
		if got := n.SafePSQL("postgres", state); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
		n.Restart()
	}
}
