package executor

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// The conditions that are evaluated on the page give what the qual gives on the row,
// for each type, for NULL, long, compressed and out-of-range values, and for columns
// that were added after the row was stored.
func TestPageQualAgreesWithTheRow(t *testing.T) {
	ctx := deformW8Fixture(t)
	runSQL(t, ctx, `CREATE TABLE pq (n numeric, i2 int2, v varchar(20), i8 int8, d date, c char(12), i4 int4, ts timestamp,
		tz timestamptz, x text, n2 numeric(12,2), d2 date, c2 char(5), b bool, f float8, ts2 timestamp)`)
	runSQL(t, ctx, `INSERT INTO pq SELECT nullif(x % 23, 5), nullif(x % 7, 3), nullif('v' || x % 9, 'v4'), x % 31 - 15,
		nullif(DATE '2020-01-01' + x % 40, DATE '2020-01-09'), nullif((ARRAY['MAIL','SHIP','AIR','RE G','x/y'])[1 + x % 5], 'AIR'), x % 40 - 20,
		TIMESTAMP '2020-01-01' + x % 40 * interval '1 day' + x % 2 * interval '1 hour', TIMESTAMPTZ '2020-01-01' + x % 50 * interval '1 day',
		CASE x % 4 WHEN 0 THEN repeat('long ', 600) WHEN 1 THEN 'a  ' WHEN 2 THEN '' ELSE 'MAIL' END,
		(x % 600) / 100.0, DATE '2020-01-01' + x % 13, (ARRAY['MAIL','a',''])[1 + x % 3], x % 2 = 0, x % 5,
		TIMESTAMP '2020-01-01' + x % 20 * interval '1 day' FROM generate_series(1, 700) x`)
	runSQL(t, ctx, `INSERT INTO pq (n, i4, d, ts, x, c) VALUES ('NaN', 1, 'infinity', '-infinity', 'q', ''), ('Infinity', 2, '-infinity', 'infinity', '', ' '),
		(12345678901234567890123456789, 3, '4000-01-01', '4000-01-01', NULL, NULL), (NULL, NULL, NULL, NULL, NULL, NULL)`)
	runSQL(t, ctx, "ALTER TABLE pq ADD COLUMN late int DEFAULT 4")
	runSQL(t, ctx, "ALTER TABLE pq ADD COLUMN late2 text")
	runSQL(t, ctx, "INSERT INTO pq (n, late, late2) SELECT x % 9, x % 6, 'l' || x % 3 FROM generate_series(1, 60) x")
	runSQL(t, ctx, "ANALYZE pq")

	rnd := rand.New(rand.NewSource(3))
	pick := func(s ...string) string { return s[rnd.Intn(len(s))] }
	op := func() string { return pick("=", "<>", "<", "<=", ">", ">=") }
	num := func() string { return pick("n", "n2", "i2", "i4", "i8", "3", "4.5", "'2'", "2.50", "late", "-7") }
	day := func() string {
		return pick("d", "d2", "DATE '2020-01-08'", "ts", "ts2", "TIMESTAMP '2020-01-09 01:00'", "DATE 'infinity'", "'2020-01-05'")
	}
	str := func() string {
		return pick("c", "c2", "v", "x", "'MAIL'", "'a'", "'a  '", "''", "'x/y'", "late2", "'MAIL '::text", "'v3'::varchar", "'RE G'::char(7)")
	}
	cond := func() string {
		switch rnd.Intn(8) {
		case 0:
			return "tz " + op() + " TIMESTAMPTZ '2020-01-20'"
		case 1, 2:
			return pick("n", "n2", "i2", "i4", "i8", "late") + op() + num()
		case 3:
			return pick("d", "ts", "d2", "ts2") + op() + day()
		case 4:
			return pick("c", "c2", "v", "x", "late2") + op() + str()
		case 5:
			return pick("c", "c2", "v", "x", "late2") + pick(" IN ", " NOT IN ") + pick("('MAIL', 'a')", "('MAIL ', '', 'v3')", "('x', NULL)", "('MAIL')", "('v1', 'v2', 'v3', 'l1')")
		case 6:
			return pick("i2", "i4", "i8", "late", "n", "d") + pick(" IS NULL", " IS NOT NULL")
		}
		return pick("i2", "i4", "i8", "late") + pick(" IN ", " NOT IN ") + pick("(1, 2, 3)", "(4, NULL)", "('5', 6)", "(-1, 4)")
	}
	compiled, whole, rows := 0, 0, 0
	for range 400 {
		conds := make([]string, 1+rnd.Intn(4))
		for i := range conds {
			conds[i] = cond()
		}
		if rnd.Intn(4) == 0 { // not for the page
			conds[rnd.Intn(len(conds))] = pick("i4 % 3 = 1", "(i4 = 1 OR n = 2)", "b", "f > 2", "length(x) < 9", "x LIKE 'a%'")
		}
		q := "SELECT * FROM pq WHERE " + strings.Join(conds, " AND ")
		run := func(late bool) []string {
			scanPrefilterForceLate.Store(late)
			defer scanPrefilterForceLate.Store(false)
			return sortedRowValues(t, ctx, q)
		}
		want, got := run(true), run(false)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: %d rows on the page, %d on the row", q, len(got), len(want))
		}
		rows += len(got)
		plan, err := testPlanDeform(t, ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, scan := range seqScans(mustBuildDeform(t, plan)) {
			if err := scan.Open(ctx); err != nil {
				t.Fatal(err)
			}
			if scan.pageQual != nil {
				compiled++
				if scan.pageQual.whole {
					whole++
				}
			}
			if err := scan.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s := fmt.Sprint(compiled, " ", whole, " ", rows); compiled < 200 || whole < 150 || rows == 0 {
		t.Errorf("compiled, whole, rows: %s", s)
	}
}
