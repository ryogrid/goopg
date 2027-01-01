package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FormatTypeTypmods: format_type names a type as format_type.c does:
// bpchar and "bit" with typmod -1 print their own names, NULL prints the SQL
// spelling, a column of pg_catalog.bpchar is bpchar, and InvalidOid is "-"
// (FORMAT_TYPE_ALLOW_INVALID) while an unknown OID is "???". M0150-0067 found
// format_type(bpchar, -1) printing character; OID 0 printed ???. Expected
// values are PG 18.3's (checked on the reference).
func TestPort_FormatTypeTypmods(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "fmttype")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE bc (a pg_catalog.bpchar, b bpchar(3), c char)")
	for _, c := range []struct{ q, want string }{
		{"SELECT format_type('bpchar'::regtype, -1), format_type('bpchar'::regtype, NULL), format_type('bpchar'::regtype, 5), format_type('bpchar'::regtype, 0)", "bpchar|character|character(1)|character"},
		{"SELECT format_type('bit'::regtype, -1), format_type('bit'::regtype, NULL), format_type('bit'::regtype, 3)", `"bit"|bit|bit(3)`},
		{"SELECT format_type(1014, -1), format_type(1014, NULL), format_type(1014, 5)", "bpchar[]|character[]|character(1)[]"},
		{"SELECT format_type('numeric'::regtype, 655366), format_type('timestamptz'::regtype, 3)", "numeric(10,2)|timestamp(3) with time zone"},
		{"SELECT format_type(0, NULL), format_type(0, 5), format_type(999999, NULL), coalesce(format_type(NULL, 1), 'null')", "-|-|???|null"},
		{"SELECT string_agg(format_type(atttypid, atttypmod), ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'bc'::regclass AND attnum > 0", "bpchar,character(3),character(1)"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
