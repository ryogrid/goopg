package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ArrayOperators: the operators of arrays are found by the exact types,
// where array[1, 2] is an integer[], and the errors are PostgreSQL's.
func TestPort_ArrayOperators(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `create table a1(i int, a2 int2[], a int[], a8 int8[], an numeric[], af float8[], t text[], v varchar[]); insert into a1 values (1,'{1,2}','{1,2}','{1,2}','{1,2}','{1,2}','{a,b}','{a,b}'),(2,'{3}','{3}','{3}','{3}','{3}','{c}','{c}'),(3,null,null,null,null,null,null,null),(4,'{}','{}','{}','{}','{}','{}','{}');;
create table a2 (i int, b bigint, a int[], a8 int8[], t text[]); insert into a2 values (1, 9999999999, '{1,2}', '{1,9999999999}', '{a,b}'), (2, 2, '{3}', '{3}', '{c}')`
	queries := []string{
		`select pg_typeof(array[1,2]), pg_typeof(array[1,3000000000]), pg_typeof(array[1,2.5]), pg_typeof(array[1,null]), pg_typeof(array['a','b']), pg_typeof(array[1::int2,2]), pg_typeof(array[[1,2],[3,4]]), pg_typeof(array[1,2::int8])`,
		`select pg_typeof(array[1,-2]), pg_typeof(array[-2147483648]), pg_typeof(array[2147483648]), pg_typeof(array[1.0]), pg_typeof(array[1,2.5::float8])`,
		`select i from a1 where a = array[1,2]`,
		`select i from a1 where array[1,2] = a`,
		`select i from a1 where a <> array[1,2] order by i`,
		`select i from a1 where a < array[1,3] order by i`,
		`select i from a1 where a > array[1,1] order by i`,
		`select i from a1 where a <= array[1,2] order by i`,
		`select i from a1 where a >= array[1,2] order by i`,
		`select i from a1 where a @> array[1]`,
		`select i from a1 where array[1] <@ a`,
		`select i from a1 where a <@ array[1,2,3] order by i`,
		`select i from a1 where a && array[2,9]`,
		`select i, a || array[9] from a1 order by i`,
		`select i, array[9] || a from a1 order by i`,
		`select i, a || 9 from a1 order by i`,
		`select i, 9 || a from a1 order by i`,
		`select i from a1 where a = array[]::int[]`,
		`select i from a1 where a = array[1,null]`,
		`select i from a1 where a is distinct from array[1,2] order by i`,
		`select i from a1 where a in (array[1,2], array[3]) order by i`,
		`select i from a1 where a = any(array[array[1,2]])`,
		`select i from a1 where i = any(array[1,2]) order by i`,
		`select i from a1 where 1 = any(a)`,
		`select i from a1 where 1::int8 = any(a)`,
		`select i from a1 where 1.0 = any(a)`,
		`select i from a1 where i::int8 = any(array[1,2]) order by i`,
		`select i from a1 where i = any(array[1,3000000000]) order by i`,
		`select i from a1 where i = any(array[1,2.5]) order by i`,
		`select i from a1 where i::int2 = any(array[1,2]) order by i`,
		`select i from a1 where a2 = array[1,2]`,
		`select i from a1 where a8 = array[1,2]`,
		`select i from a1 where an = array[1,2]`,
		`select i from a1 where af = array[1,2]`,
		`select i from a1 where a = array[1,3000000000]`,
		`select i from a1 where a = array[1.0,2.0]`,
		`select i from a1 where a8 = array[1,2]::int8[]`,
		`select i from a1 where a8 = array[1,3000000000]`,
		`select i from a1 where an = array[1.0,2]`,
		`select i from a1 where a2 @> array[1]`,
		`select i from a1 where a8 && array[1]`,
		`select i, a8 || array[9] from a1 order by i`,
		`select i, a2 || array[9] from a1 order by i`,
		`select i, an || array[9] from a1 order by i`,
		`select i, a8 || 9 from a1 order by i`,
		`select i, a2 || 9 from a1 order by i`,
		`select i from a1 where t = array['a','b']`,
		`select i from a1 where v = array['a','b']`,
		`select i from a1 where t = array['a','b']::varchar[]`,
		`select i from a1 where t @> array['a']`,
		`select i from a1 where a = t`,
		`select i from a1 where a = 1`,
		`select i from a1 where a = array['1','2']`,
		`select i from a1 where a = '{1,2}'`,
		`select i from a1 where a = array[i, 2]`,
		`select i from a1 where a = array[i::int8, 2]`,
		`select array[1,2] = array[1,2], array[1,2] < array[1,3], array[1,2] || array[3], array[1,2] || 3, array[1,2] = '{1,2}', array[1,2] = array[1,2]::int8[]`,
		`prepare q1 as select i from a2 where a = $1; execute q1('{1,2}'); execute q1(array[1,2]); execute q1(array[3]::int[]); execute q1(5)`,
		`prepare q2 as select i from a2 where a8 = $1; execute q2('{1,9999999999}'); execute q2(array[1,9999999999]); execute q2(array[3])`,
		`prepare q3 as select i from a2 where t = $1; execute q3(array['a','b'])`,
		`prepare q4 as select i from a2 where b = $1; execute q4(9999999999); execute q4(2)`,
		`prepare q5 as select i from a2 where a @> $1; execute q5(array[1]); execute q5('{2}')`,
		`prepare q6 as select i from a2 where i = any($1); execute q6(array[1,2]); execute q6('{1}')`,
		`prepare q7(int[]) as select i from a2 where a = $1; execute q7(array[1,2]); execute q7(null)`,
		`select i from a1 where a8 in (array[1,2], '{3}')`,
		`select i from a1 where a8 is distinct from array[1]`,
		`select i from a1 where v @> array['a']`,
		`select count(*) from a1 group by a having a @> array[1::int8]`,
		`select count(*) from a1 group by a having a = any(array[array[1,2]])`,
		`select count(*) from a1 group by a having a in (array[1.5], array[2])`,
		`select count(*) from a1 group by a having a is distinct from array[1::int8]`,
		`select array(select 1::int8) @> array[1]`,
		`select array_agg(i) @> array[1] from a1`,
		`update a2 set a = array[7, 8] where a = array[3]; select a from a2 where a = array[7, 8]; delete from a2 where a = array[7, 8]; select count(*) from a2`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		n := kind.new(t, repo, "n")
		n.Start()
		n.SafePSQL("postgres", setup)
		for _, q := range queries {
			out, stderr, _ := n.PSQLExit("postgres", q)
			for _, line := range strings.Split(stderr, "\n") {
				if _, msg, ok := strings.Cut(line, "ERROR:"); ok {
					out += "\nERROR:" + msg
				}
			}
			results[kind.name] = append(results[kind.name], out)
		}
	}
	pg, g := results["pg18"], results["goopg"]
	for i, q := range queries {
		if pg[i] != g[i] {
			t.Errorf("%s\nPostgreSQL:\n%s\ngoopg:\n%s", q, pg[i], g[i])
		}
	}
}
