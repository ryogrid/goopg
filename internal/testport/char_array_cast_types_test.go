package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CharArrayCastTypes: an array cast keeps PG's type: the bare CHAR
// keyword is character[] (bpchar), the quoted "char" is "char"[] (OID 1002),
// char(n)[] parses and pads its elements, and pg_typeof prints other array
// casts as format_type_be does. M0150-0066 found char[] typed "char"[],
// bpchar[] typed text and char(2)[] a syntax error; while fixing it a quoted
// "char"[] cast printed character[]. The expected values are PG 18.3's.
func TestPort_CharArrayCastTypes(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "chararr")
	n.Start()

	for _, c := range []struct{ q, want string }{
		{"SELECT pg_typeof('{a,b}'::char[])", "character[]"},
		{"SELECT pg_typeof(cast('{a}' as char[]))", "character[]"},
		{"SELECT pg_typeof('{a}'::bpchar[])", "character[]"},
		{"SELECT '{ab,c}'::char(2)[]", `{ab,"c "}`},
		{"SELECT pg_typeof('{ab,c}'::char(2)[])", "character[]"},
		{`SELECT pg_typeof('{a}'::"char"[])`, `"char"[]`},
		{`SELECT pg_typeof(x) FROM (SELECT '{a}'::"char"[] AS x) s`, `"char"[]`},
		{`SELECT pg_typeof(ARRAY['a'::"char"])`, `"char"[]`},
		{"SELECT '{ab,c}'::character varying(1)[]", "{a,c}"},
		{"SELECT pg_typeof('{1}'::int4[]), pg_typeof('{1}'::numeric(5,2)[]), pg_typeof('{2020-01-01}'::timestamptz[]), pg_typeof('{1}'::bit(3)[])", "integer[]|numeric[]|timestamp with time zone[]|bit[]"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
