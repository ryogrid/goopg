package executor

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
)

// batchQuery is aggQuery or groupQuery for rows that no kernel of a scan can aggregate.
func (g jitQuals) batchQuery() string {
	sql := g.aggQuery()
	if g.Intn(2) == 0 {
		sql = g.groupQuery()
	}
	from, more := g.pick(
		"(SELECT * FROM jq OFFSET 0) jq",
		"(SELECT * FROM jq ORDER BY n, i4 OFFSET 0) jq",
		"(SELECT * FROM jq WHERE i4 < 9 UNION ALL SELECT * FROM jq WHERE n > 2) jq",
		"jq LEFT JOIN jw ON w1 = i4", // not an inner join on =, whose rows come in any order
		"jq LEFT JOIN jw ON w1 = i2 AND w2 > i4",
		"jw LEFT JOIN jq ON w1 < i4 AND b",
		"jq JOIN jw ON w1 < i2 AND w2 < 9",
		"jq",
	), ""
	if from == "jq" {
		more = "f IS DISTINCT FROM 3.5 AND "
	}
	return strings.Replace(sql, "FROM jq WHERE ", "FROM "+from+" WHERE "+more, 1)
}

// TestJitAggBatchesAgreeWithGo is TestJitAggAgreesWithGo for the kernel that gets its rows
// from Go.
func TestJitAggBatchesAgreeWithGo(t *testing.T) {
	const all = " FROM (SELECT * FROM jq OFFSET 0) q"
	jitAggAgrees(t, jit.KernelAggBatch, jitQuals.batchQuery, 420, 150000, 2000, 8, []string{
		"SELECT sum(a), avg(b), count(*) FROM (SELECT * FROM jb OFFSET 0) s WHERE a > 0",
		"SELECT a % 7, sum(a), avg(b), count(*) FROM (SELECT * FROM jb OFFSET 0) s GROUP BY 1",
		"SELECT sum(i8), avg(i8), min(n), max(n), sum(n), avg(n)" + all, // beyond int64, NaN
		"SELECT min(d), max(d), min(ts), max(ts), min(tz), max(tz), min(o)" + all,
		"SELECT v, count(x), count(ia), count(f), count(i4 + i2), count(c) FILTER (WHERE c = 'MAIL')" + all + " WHERE i4 < 100 GROUP BY v",
		"SELECT n, min(n), max(n), sum(n), avg(n), count(n)" + all + " GROUP BY n",
		"SELECT x, c, count(*), count(x)" + all + " GROUP BY x, c",
		"SELECT count(n), sum(n), sum(n) FILTER (WHERE n IS NOT NULL)" + all, // the same column, tested and read
		"SELECT count(*), max(p), sum(i8), sum(n2 * p), min(d) FROM jp JOIN jq ON p = i4",
		"SELECT w1, p, q, count(*), sum(w2) FROM jw JOIN jp ON p = w1 GROUP BY w1, p",
		"SELECT sum(i4 * 2)" + all, // an error
		"SELECT b, sum(i4 * 2)" + all + " GROUP BY b",
	})
}

// TestJitAggBatchErrors has errors at rows of the same block: that of the first row counts,
// be it one of the child, of a grouping expression, or of an aggregate.
func TestJitAggBatchErrors(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jb AS SELECT x AS a FROM generate_series(1, 2000) x")
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	for _, tc := range []struct{ sql, want string }{
		{"SELECT sum(a * 2000000), sum(q) FROM (SELECT a, 100 / (a - %d) AS q FROM jb OFFSET 0) s", ""},
		{"SELECT a %% 9, sum(a * 2000000), sum(q) FROM (SELECT a, 100 / (a - %d) AS q FROM jb OFFSET 0) s GROUP BY 1", ""},
		{"SELECT 100 / (a - %d), sum(a * 2000000) FROM (SELECT a FROM jb OFFSET 0) s GROUP BY 1", ""},
		{"SELECT min(a), sum(a * 2000000), stddev(100 / (a - %d)) FROM (SELECT a FROM jb OFFSET 0) s", "no kernel"},
	} {
		for at, want := range map[int]string{1060: "division by zero", 1074: "out of range", 1090: "out of range"} { // the product overflows at 1074
			if at == 1074 && !strings.Contains(tc.sql, "min(a)") {
				want = "division by zero"
			}
			sql := fmt.Sprintf(tc.sql, at)
			off()
			goes, _ := runJitAgg(t, ctx, sql)
			on()
			k.reset()
			got, _ := runJitAgg(t, ctx, sql)
			off()
			if !slices.Equal(got, goes) || !strings.Contains(got[0], want) || (k.taken.Load() < 1000) != (tc.want != "") {
				t.Errorf("%s: %q, without JIT %q, want %q; %d rows for the kernel", sql, got, goes, want, k.taken.Load())
			}
		}
	}
}

// TestJitAggBatchRescan is TestJitAggRescan for batches.
func TestJitAggBatchRescan(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jb AS SELECT x AS a, nullif(x, 5) / 4.0 AS b, 'v' || x % 10 AS c FROM generate_series(1, 40) x")
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	for _, sql := range []string{
		"SELECT a, (SELECT sum(i8) FROM (SELECT * FROM jq WHERE i4 < o.a OFFSET 0) q WHERE i8 < 1000) FROM jb o",
		"SELECT a, (SELECT sum(i8 + o.a) FROM (SELECT * FROM jq OFFSET 0) q WHERE i8 < 1000) FROM jb o",
		"SELECT a, (SELECT count(*) FILTER (WHERE n > o.b) FROM (SELECT * FROM jq OFFSET 0) q) FROM jb o",
		"SELECT a, (SELECT count(*) FILTER (WHERE v = o.c) FROM (SELECT * FROM jq OFFSET 0) q) FROM jb o",
		"SELECT a, (SELECT sum(i4 + 2147483600) FROM (SELECT * FROM jq OFFSET 0) q WHERE i4 = o.a) FROM jb o", // an error
		"SELECT a, (SELECT string_agg(s, ' ') FROM (SELECT v || sum(i8 + o.a) AS s FROM (SELECT * FROM jq OFFSET 0) q WHERE i4 < o.a AND i8 < 1000 GROUP BY v) q) FROM jb o",
	} {
		off()
		want, ok := runJitAgg(t, ctx, sql)
		on()
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		off()
		if !ok || !slices.Equal(got, want) || k.compiled.Load() != 1 || k.taken.Load() == 0 || k.calls.Load() < 10 {
			t.Errorf("%s: %d kernels, %d calls, %d rows; with JIT\n%s\nwithout\n%s", sql, k.compiled.Load(), k.calls.Load(), k.taken.Load(), got, want)
		}
	}
}

// TestJitAggBatchGivenUp counts what the kernel gets: of values or groups with which it is
// no use only a part.
func TestJitAggBatchGivenUp(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, `CREATE TABLE jt AS SELECT x AS i, x % 2 AS two, CASE WHEN x % 3 = 0 THEN 1e30 ELSE x END AS third, CASE WHEN x % 5 = 0 THEN 1e30 ELSE x END AS fifth,
		CASE WHEN x <= 60000 THEN x % 40000 ELSE 1 END AS many, repeat('x', 3000) AS long FROM generate_series(1, 100000) x`)
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	for _, tc := range []struct {
		aggs, by string
		min, max int64 // rows for the kernel
	}{
		{"sum(i), min(i)", "", 100000, 100000},
		{"sum(third), max(third)", "", 1000, 10000},
		{"sum(fifth), max(fifth)", "", 80000, 80000},
		{"sum(i)", "two", 100000, 100000},
		{"sum(i)", "i", 10000, 1 << 14},
		{"sum(i)", "i / 2", 90000 / 2, jit.MaxGroups * 2},
		{"sum(i)", "many", 0, jit.MaxGroups},
		{"count(*) FILTER (WHERE long LIKE '%xy')", "two", 0, 0},
		{"count(*) FILTER (WHERE long = 'x')", "two", 100000, 100000}, // more than fits into a block
	} {
		sql := "SELECT " + tc.aggs + " FROM (SELECT * FROM jt OFFSET 0) q"
		if tc.by != "" {
			sql = "SELECT " + tc.by + ", " + tc.aggs + " FROM (SELECT * FROM jt OFFSET 0) q GROUP BY 1"
		}
		off()
		want, _ := runJitAgg(t, ctx, sql)
		on()
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		off()
		if strings.Contains(sql, "long = ") && k.calls.Load() < 100000*3000/(2*jitBatchStrings) {
			t.Errorf("%s: %d blocks", sql, k.calls.Load())
		}
		if n := k.taken.Load(); !slices.Equal(got, want) || n < tc.min || n > tc.max {
			t.Errorf("%s: equal rows %v, %d rows for the kernel, want %d to %d", sql, slices.Equal(got, want), n, tc.min, tc.max)
		}
	}
}

// TestJitAggBatchSpilled has more groups than there is memory for, so that rows come from
// files, too.
func TestJitAggBatchSpilled(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jt AS SELECT x AS i, x * 7919 % 3000 AS k, round(x / 4.0, 2) AS n, 'k' || x % 2000 AS s FROM generate_series(1, 60000) x")
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	defer func(old int64) { ctx.WorkMem = old }(int64(ctx.WorkMem))
	for _, sql := range []string{
		"SELECT k, count(*), sum(i), avg(n), min(n), max(i) FROM (SELECT * FROM jt OFFSET 0) q GROUP BY k",
		"SELECT s, count(*), sum(i) FROM (SELECT * FROM jt OFFSET 0) q GROUP BY s",
		"SELECT i / 1.5, count(*) FROM (SELECT * FROM jt OFFSET 0) q GROUP BY i / 1.5", // more groups than the kernel has room for, but not at a time
	} {
		for _, kb := range []int64{64, 100} {
			ctx.WorkMem = kb << 10
			run := func() (rows []string, line string) {
				k.reset()
				rows, _ = runJitAgg(t, ctx, sql)
				taken := k.taken.Load()
				for _, l := range runExplainRows(t, ctx, "EXPLAIN (ANALYZE, TIMING OFF, SUMMARY OFF, BUFFERS OFF) "+sql) {
					if strings.Contains(l, "Batches:") {
						line = l
					}
				}
				k.taken.Store(taken)
				return rows, line
			}
			off()
			want, line := run()
			on()
			got, line2 := run()
			off()
			if !slices.Equal(got, want) || line2 != line || strings.Contains(line, "Batches: 1 ") || k.taken.Load() != 60000 {
				t.Errorf("%s: equal rows %v, %q, want %q; %d rows for the kernel", sql, slices.Equal(got, want), line2, line, k.taken.Load())
			}
		}
	}
}

// TestJitAggBatchLate has the kernel come when some rows are aggregated already.
func TestJitAggBatchLate(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jw AS SELECT x % 15 AS w1, x AS w2 FROM generate_series(1, 30) x")
	// Of equal numbers the last one is the minimum, with its scale.
	runSQL(t, ctx, "CREATE TABLE jt AS SELECT x AS i, round(1::numeric, x * 7 % 5) AS n, CASE WHEN x % 7 = 0 THEN 1e30 ELSE x END AS big FROM generate_series(1, 3000) x")
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	defer func(old context.Context) { ctx.Ctx = old }(ctx.Ctx)
	defer func(p jit.Provider) { testJitProvider = p }(testJitProvider)
	defer func(old int64) { jitAggRows = old }(jitAggRows)
	testJitProvider = k // for kernelAfter
	g := jitQuals{rand.New(rand.NewSource(17))}
	late := 0
	for i := range 300 {
		sql := g.batchQuery()
		switch i % 3 {
		case 0:
			sql = fmt.Sprintf("SELECT i %% %d, min(n), max(n), sum(n), sum(big) FROM (SELECT * FROM jt OFFSET 0) q GROUP BY 1", 1+g.Intn(50))
		case 1:
			sql = fmt.Sprintf("SELECT min(n), max(n), sum(big) FROM (SELECT * FROM jt OFFSET 0) q WHERE i < %d", 2000+g.Intn(1000))
		}
		off()
		ctx.Ctx = nil
		want, ok := runJitAgg(t, ctx, sql)
		if !ok {
			continue
		}
		on()
		jitAggRows = int64(g.Intn(300))
		next, end := kernelAfter(t, 1+g.Intn(1500))
		ctx.Ctx = hooked{context.Background(), next}
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		if k.taken.Load() > 0 {
			late++
		}
		end()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: with JIT\n%s\nwithout\n%s", sql, got, want)
		}
	}
	off()
	if t.Logf("%d kernels came in time", late); late < 100 {
		t.Error("too few")
	}
}

// What the kernels for batches take, and what they do not.
func TestJitAggBatchPrograms(t *testing.T) {
	ctx := jitProgramFixture(t)
	k, on, off := useAggKernels(t, ctx)
	k.kind = jit.KernelAggBatch
	defer off()
	on()
	for sql, kernels := range map[string]int64{
		"SELECT count(*), sum(i4) FROM jq":                                                      0, // the scan does it
		"SELECT count(*), sum(i4) FROM jq WHERE f > 1":                                          1,
		"SELECT v, sum(i4) FROM jq WHERE f > 1 GROUP BY v":                                      1,
		"SELECT f, sum(i4) FROM jq GROUP BY f":                                                  1, // Go has the keys
		"SELECT v FROM jq WHERE f > 1 GROUP BY v":                                               0, // no aggregate
		"SELECT sum(f) FROM jq WHERE f > 1":                                                     0,
		"SELECT sum(i4), max(x) FROM jq WHERE f > 1":                                            0,
		"SELECT count(DISTINCT i4) FROM jq WHERE f > 1":                                         0,
		"SELECT v, sum(i4) FROM jq WHERE f > 1 GROUP BY ROLLUP (v)":                             0,
		"SELECT sum(q) FROM (SELECT i4 / 2 AS q FROM jq OFFSET 0) s":                            1,
		"SELECT v, sum(i4) FROM (SELECT * FROM jq ORDER BY v OFFSET 0) s GROUP BY v ORDER BY v": 0, // sorted
	} {
		k.reset()
		if _, ok := runJitAgg(t, ctx, sql); !ok || k.compiled.Load() != kernels {
			t.Errorf("%s: %d kernels, want %d", sql, k.compiled.Load(), kernels)
		}
	}
}

// TestJitBatchPut has values of all kinds for columns of all kinds. A block takes one only if
// a scan would have the same value for such a column, and gives it back as it was.
func TestJitBatchPut(t *testing.T) {
	ctx := jitProgramFixture(t)
	vals := append(groupKeyValues(), NewBytesDatum([]byte("x")))
	for sub := range 4 {
		vals = append(vals, Datum{Kind: KindTime, TimeSub: TimeSubtype(sub), Int: 86400000000}, Datum{Kind: KindTime, TimeSub: TimeSubtype(sub), Int: 5, Scale: 3})
	}
	took := map[string]int{}
	for _, name := range []string{"int4", "int8", "oid", "bool", "numeric", "date", "timestamp", "timestamptz", "text", "bpchar"} {
		cols := []catalog.Column{{Name: "a", Type: catalog.Type{Name: name}}}
		b := newJitBuilder(ctx, cols, ctx.resolveColTypes(cols))
		p := &joinProgram{exact: true}
		b.join = p
		b.joinColumn(0, jitColumnKind(&cols[0].Type, &b.info[0]))
		block := &jit.RowBlock{Columns: make([]jit.BlockColumn, 1)}
		a := &aggBatch{p: p, block: block, slot: MaterializedSlot{row: make(Row, 1)}}
		for _, v := range vals {
			block.Clear()
			taken := p.put(block, &MaterializedSlot{row: Row{v}})
			if !taken {
				continue
			}
			took[name]++
			got := a.row(0).Get(0)
			if got.Kind != v.Kind || got.Scale != v.Scale || got.TimeSub != v.TimeSub || got.Format() != v.Format() {
				t.Errorf("%s: %+v is %+v", name, v, got)
			}
			if want := map[string]DatumKind{"int4": KindInt, "int8": KindInt, "oid": KindInt, "bool": KindBool, "numeric": KindNumeric, "text": KindString, "bpchar": KindString}[name]; !v.IsNull() && want != 0 && v.Kind != want {
				t.Errorf("%s: took %+v", name, v)
			}
		}
	}
	t.Log(took)
}
