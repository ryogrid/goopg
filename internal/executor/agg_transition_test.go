package executor

import (
	"slices"
	"strings"
	"testing"
)

// The transitions that advanceGroup does itself give what applyAgg gives, errors included:
// for hashed groups in memory and in files, sorted groups, one group and grouping sets.
func TestAggTransitionsAsApplyAgg(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	t.Cleanup(func() { aggTransitionsDisabled = false })
	runSQL(t, ctx, "CREATE TABLE tr (k int, w text, i2 int2, i int, b int8, n numeric, m numeric, f float8, d date, ts timestamptz, iv interval, c char(3), t text, mo money)")
	runSQL(t, ctx, `INSERT INTO tr SELECT g % 37, (ARRAY['Sunday', 'Monday', 'a/b', '{x}', '', NULL])[1 + g % 6], g % 100, CASE WHEN g % 11 > 0 THEN g END,
		CASE WHEN g % 5 = 0 THEN 9223372036854775000 WHEN g % 5 = 1 THEN -9223372036854775000 ELSE g END,
		CASE g % 4 WHEN 0 THEN g / 8.0 WHEN 1 THEN g::numeric(10, 2) WHEN 2 THEN 1e17 + g ELSE g END, CASE WHEN g % 9 > 0 THEN (g % 7)::numeric(5, 2) ELSE (g % 7)::numeric(5, 4) END,
		g / 3.0, date '2020-01-01' + g % 400, timestamptz '2020-01-01 UTC' + g * interval '1 hour', g * interval '1 min', 'x' || g % 3, 't' || g % 50, g::money FROM generate_series(1, 6000) g`)
	runSQL(t, ctx, "INSERT INTO tr (k, n, d, ts, iv) VALUES (1, 'NaN', 'infinity', '-infinity', 'infinity'), (2, 'Infinity', NULL, 'infinity', '1 mon'), (2, '-Infinity', NULL, NULL, NULL), (3, 'Infinity', '-infinity', NULL, NULL)")
	runSQL(t, ctx, "CREATE TABLE tk (k int, name text)")
	runSQL(t, ctx, "INSERT INTO tk SELECT g, (ARRAY['Sunday', 'Monday', 'Tuesday  '])[1 + g % 3] FROM generate_series(0, 36) g")
	runSQL(t, ctx, "ANALYZE")

	const aggs = `count(*), count(i), count(w), sum(i2), sum(i), avg(i), sum(b), avg(b), sum(n), avg(n), sum(m), avg(m), min(m), max(m), sum(f), avg(f), min(f), max(d), min(d), max(ts), min(ts),
		sum(iv), max(iv), min(c), max(t), max(b), min(n), max(n), sum(mo), max(mo), sum(i) FILTER (WHERE m > 2), count(DISTINCT m), sum(DISTINCT m), stddev_samp(i), var_pop(n),
		string_agg(t, ',' ORDER BY i, t), bool_or(i > 5), sum(CASE WHEN w = 'Sunday' THEN n END), sum(CASE WHEN w = 'Monday' THEN i ELSE 0 END), count(CASE WHEN w <> 'a/b' THEN 1 END),
		avg(CASE WHEN i > 100 THEN CASE WHEN m > 3 THEN m ELSE i END ELSE NULL END), min(CASE w WHEN 'Monday' THEN t WHEN '{x}' THEN w END)`
	queries := []string{
		"SELECT k, " + aggs + " FROM tr GROUP BY k",
		"SELECT t, m, " + aggs + " FROM tr GROUP BY t, m",
		"SELECT " + aggs + " FROM tr",
		"SELECT " + aggs + " FROM tr WHERE i < 0",
		"SELECT k, m, " + aggs + " FROM tr GROUP BY ROLLUP (k, m)",
		"SELECT w, m, count(*), sum(b), sum(n), max(t) FROM tr GROUP BY GROUPING SETS ((w, m), (m), ())",
		`SELECT tr.k, count(*), sum(CASE WHEN name = 'Sunday' THEN n END), sum(CASE WHEN name = 'Tuesday  ' THEN n ELSE NULL END), sum(CASE WHEN name = 'Tuesday' THEN 1 ELSE 0 END),
			max(name), min(t) FROM tr JOIN tk ON tr.k = tk.k GROUP BY tr.k`,
		`SELECT name, sum(CASE WHEN w = name THEN i END), count(tr.k) FROM tk LEFT JOIN tr ON tr.k = tk.k + 20 GROUP BY name`,
		"SELECT k, sum(1 / (i - 77)) FROM tr GROUP BY k",
		"SELECT k, sum(CASE WHEN 1 / (i - 77) > 5 THEN 1 END) FROM tr GROUP BY k",
	}
	run := func(q string) (rows []string) {
		out, err := runQueryWithErr(ctx, q)
		if err != nil {
			return []string{err.Error()}
		}
		return renderRows(out)
	}
	for _, workMem := range []int64{0, 64 << 10} {
		ctx.WorkMem = workMem
		for _, q := range queries {
			aggTransitionsDisabled = true
			want := run(q)
			aggTransitionsDisabled = false
			if got := run(q); !slices.Equal(got, want) {
				t.Errorf("work_mem %d, %s\n%d rows, not %d\n%s\n%s", workMem, q, len(got), len(want), strings.Join(got[:min(3, len(got))], "\n"), strings.Join(want[:min(3, len(want))], "\n"))
			}
			if len(want) < 2 && !strings.HasPrefix(q, "SELECT count") && !strings.Contains(q, "77") {
				t.Errorf("%s: %q", q, want)
			}
		}
	}
}
