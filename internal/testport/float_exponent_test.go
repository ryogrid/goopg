package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// A float8 whose text has an exponent, and every float8 of an aggregate or
// window function, is compared, sorted and hashed as a number. They were strings:
// 3e-05 <= 1 was false, max(avg(x)) was 9 and not 2e+20, and -sum(x) failed. The
// expected values are PostgreSQL 18.3's.
func TestFloatResultsCompareAsNumbers(t *testing.T) {
	c := newCluster(t, "floatexp")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	conn := openDB(t, c)
	if _, err := conn.Exec(`CREATE TABLE f (g int, x float8, y float4);
INSERT INTO f VALUES (1,10,10),(1,10,10),(2,9,9),(2,9,9),(3,3e-5,3e-5),(3,3e-5,3e-5),(4,2e20,2e20),(4,2e20,2e20),(5,-7,-7),(5,-7,-7),(6,100,100),(6,104,104)`); err != nil {
		t.Fatal(err)
	}
	const v = "(VALUES (3e-05::float8), (0.5), (2e-07), (1e20)) v(r)"
	const byG = " FROM (SELECT g FROM f GROUP BY g ORDER BY "
	const list = "SELECT string_agg(g::text, ',')"
	for _, q := range []struct{ sql, want string }{
		{"SELECT concat_ws(',', (1::numeric/1)*3e-05::float8 <= 1, 1*3e-05::float8 < 1, 1 > 3e-05::float8*1::float8, 3e-05::float8*1 = 0.00003, 3e-05::float8*1 BETWEEN 0 AND 1, 3e-05::float4*1::float4 <= 1)", "t,t,t,t,t,t"},
		{"SELECT (-(1*3e-05::float8))::text", "-3e-05"},
		{"SELECT concat_ws(',', max(1*r), min(1*r)) FROM " + v, "1e+20,2e-07"},
		{"SELECT string_agg(r::text, ',') FROM (SELECT 1*r r FROM " + v + " ORDER BY 1) s", "2e-07,3e-05,0.5,1e+20"},
		{"SELECT count(*) FROM (SELECT 1*r FROM " + v + " UNION SELECT 0.00003::float8) s", "4"},
		{"SELECT count(*) FROM " + v + " JOIN (VALUES (0.00003::float8)) w(r) ON 1*v.r = w.r", "1"},
		{list + byG + "sum(x)) s", "5,3,2,1,6,4"},
		{list + byG + "avg(x) DESC) s", "4,6,1,2,3,5"},
		{list + byG + "sum(y)) s", "5,3,2,1,6,4"},
		{list + byG + "avg(y)) s", "5,3,2,1,6,4"},
		{"SELECT string_agg(g::text, ',' ORDER BY g) FROM (SELECT g FROM f GROUP BY g HAVING sum(x) < 5) s", "3,5"},
		{"SELECT concat_ws(',', max(a), min(a)) FROM (SELECT avg(x) a FROM f GROUP BY g) s", "2e+20,-7"},
		{"SELECT string_agg(g || ':' || r, ',' ORDER BY g) FROM (SELECT g, rank() OVER (ORDER BY sum(x)) r FROM f GROUP BY g) s", "1:4,2:3,3:2,4:6,5:1,6:5"},
		{"SELECT string_agg((-a)::text, ',' ORDER BY g) FROM (SELECT g, sum(x) a FROM f GROUP BY g) s", "-20,-18,-6e-05,-4e+20,14,-204"},
		{"SELECT string_agg(DISTINCT g::text, ',') FROM (SELECT g, sum(x) OVER (PARTITION BY g) a FROM f) s WHERE a > 100", "4,6"},
		// The text of a float has its exponent; the text of a number is a string.
		{"SELECT string_agg(x::text || ' ' || abs(-x)::text || ' ' || x::numeric::text, ',' ORDER BY x) FROM f WHERE g IN (3, 4) AND x = (SELECT max(x) FROM f)", "2e+20 2e+20 200000000000000000000,2e+20 2e+20 200000000000000000000"},
		{"SELECT md5(1.5::numeric::text) || md5(sum(x)::text) FROM f WHERE g = 3", "6008647277c4454cecd97d33c069f0ca8f045615dfdd6ec27dcc6905909dd473"},
		{"SELECT concat_ws(',', quote_literal(sum(x)), quote_literal(1.5), quote_literal(true)) FROM f WHERE g = 3", "'6e-05','1.5','true'"},
		{"SELECT concat_ws(',', covar_pop(x, g) > 5, percentile_cont(0.5) WITHIN GROUP (ORDER BY x) > 5, percentile_cont(0.5) WITHIN GROUP (ORDER BY x) < 100) FROM f", "t,t,t"},
		{"SELECT concat_ws(',', 1*3e-05::float8 IN (0.00003, 7), sum(x) IN (0.00006, 7), avg(y) < 1) FROM f WHERE g = 3", "t,t,t"},
		{"SELECT concat_ws(',', stddev(x) > 9, var_pop(x) > 9, stddev_pop(y) > 9, regr_sxx(x, x) > 9, regr_slope(x, x*2) < 9, corr(x, x*2) < 9) FROM f WHERE g <> 6", "t,t,t,t,t,t"},
		{"SELECT string_agg(concat_ws(':', p * 1e-5::float8 < 1, c < 9, c * 1e-5::float8 < 1), ',') FROM (SELECT percent_rank() OVER (ORDER BY x) p, cume_dist() OVER (ORDER BY x) c FROM f WHERE g < 2) s", "t:t:t,t:t:t"},
		{"SELECT count(*) FROM generate_series(1, 2000) WHERE random() * 1e-5::float8 < 1 AND random(1e-7::numeric, 1e-6::numeric) < 1 AND random_normal(0, 1e-7) < 1", "2000"},
	} {
		var got string
		if err := conn.QueryRow(q.sql).Scan(&got); err != nil {
			t.Errorf("%s: %v", q.sql, err)
		} else if got != q.want {
			t.Errorf("%s = %s, want %s", q.sql, strings.TrimSpace(got), q.want)
		}
	}
}
