package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BtreeVectorBitKeys pins M0150-0144: an oidvector / int2vector
// literal is stored and read back as its text (it used to fail with "expected
// bytes for oidvector" and to read back the raw array body), and a btree on
// bit, varbit, oidvector and int2vector is built and searched with PG's order
// (bitcmp; btoidvectorcmp, length first; array_ops for int2vector). Expected
// values are PostgreSQL 18.3's.
func TestPort_BtreeVectorBitKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "btreevectorbit")
	n.Start()

	n.SafePSQL("postgres", `create table bb(b bit(4), vb varbit, o oidvector, i int2vector);
insert into bb values (B'1010', B'101', '1 2 3', '3 -1'), (B'0001', B'1', '4 5', '3'),
  (B'1111', B'11111', '1 2', '-5 7 8'), (B'0000', B'', '', ''), (null, null, null, null);
create index bb_b on bb(b); create index bb_vb on bb(vb); create index bb_o on bb(o); create index bb_i on bb(i)`)
	const off = "set enable_seqscan = off; set enable_bitmapscan = off; "
	check := func() {
		t.Helper()
		for _, tc := range []struct{ sql, want string }{
			{"select o, i, o[1], i[0] from bb where b = '1010'", "1 2 3|3 -1|2|3"},
			{"select string_agg(b::text, ',' order by b) from bb", "0000,0001,1010,1111"},
			{"select string_agg(coalesce(vb::text, 'N'), ',' order by vb) from bb", ",1,101,11111,N"},
			{"select string_agg(coalesce(o::text, 'N'), ',' order by o) from bb", ",1 2,4 5,1 2 3,N"},
			{"select string_agg(coalesce(i::text, 'N'), ',' order by i desc) from bb", "N,3 -1,3,-5 7 8,"},
			{off + "select count(*) from bb where o = '1 2' and b = '1111' and vb >= '11' and i = '-5 7 8'", "1"},
			{off + "select string_agg(o::text, ',' order by o::text) from bb where o > '1'", "1 2,1 2 3,4 5"},
			{off + "select string_agg(vb::text, ',' order by vb) from bb where vb > B'1'", "101,11111"},
			{off + "select string_agg(i::text, ',') from bb where i > '3'", "3 -1"},
		} {
			got := n.SafePSQL("postgres", tc.sql)
			if i := strings.LastIndex(got, "\n"); i >= 0 {
				got = got[i+1:]
			}
			if got != tc.want {
				t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
			}
		}
		for _, c := range []struct{ where, index string }{
			{"b = '1010'", "bb_b"}, {"vb >= B'11'", "bb_vb"}, {"o = '1 2'", "bb_o"}, {"i = '-5 7 8'", "bb_i"},
		} {
			plan := n.SafePSQL("postgres", off+"explain (costs off) select * from bb where "+c.where)
			if !strings.Contains(plan, "using "+c.index+" on bb") {
				t.Errorf("%s: not an index scan of %s:\n%s", c.where, c.index, plan)
			}
		}
	}
	check()
	n.Restart()
	check()
}
