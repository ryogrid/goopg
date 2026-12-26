package executor

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/optimizer"
)

// hashAggFor is the aggregation of query, with its groups hashed.
func hashAggFor(t *testing.T, ctx *Context, query string) *aggregateOp {
	t.Helper()
	ps := optimizer.DefaultPlannerSettings()
	ps.MaxParallelWorkersPerGather = 0
	ps.EnableSort = false
	node := planWithSettings(t, ctx, query, ps)
	for {
		if p, ok := node.(*optimizer.Project); ok {
			node = p.Child
		} else {
			break
		}
	}
	agg, ok := node.(*optimizer.Aggregate)
	if !ok {
		t.Fatalf("%s: %T on top", query, node)
	}
	agg.Strategy = optimizer.AggStrategyHashed
	op, err := Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	return op.(*aggregateOp)
}

func hashAggRows(t *testing.T, agg *aggregateOp, ctx *Context) (rows []string, files int, used, floor int64) {
	t.Helper()
	before := spillFiles(ctx)
	if err := agg.Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		agg.Close()
		if left := spillFiles(ctx) - before; left > 0 {
			t.Errorf("%d files are left", left)
		}
	}()
	for {
		if h := agg.hashed; h == nil {
			t.Fatal("not a hashAgg")
		} else {
			files, used, floor = max(files, len(h.pending)), max(used, h.used), minHashAggGroups*h.groupSize
		}
		slot, err := agg.Next()
		if err == EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		line := ""
		for _, d := range slotRow(slot) {
			line += "|" + d.Format()
			if d.IsNull() {
				line += "NULL"
			}
		}
		rows = append(rows, line)
	}
	slices.Sort(rows)
	return rows, files, used, floor
}

// The groups do not depend on whether they fit in hash_mem, and those in memory stay
// within it.
func TestHashAggregateSpills(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE ha (a int, n numeric, t text, w text)")
	runSQL(t, ctx, `INSERT INTO ha SELECT i % 4000, i % 3000 + CASE WHEN i % 3000 = 2999 THEN 0.5 ELSE 0 END, 't' || i % 5000, repeat('w', i % 50) FROM generate_series(1, 20000) i`)
	runSQL(t, ctx, "INSERT INTO ha VALUES (NULL, NULL, NULL, NULL), (NULL, 'NaN', '', 'x'), (3, 5.00, 't1', 'y')")
	for _, query := range []string{
		"SELECT a, count(*), sum(n), min(t), max(w) FROM ha WHERE n <> 'NaN' GROUP BY a",
		"SELECT n, count(*), max(t) FROM ha GROUP BY n", // most of the keys are integers
		"SELECT t, a, avg(length(w)) FROM ha GROUP BY t, a",
		"SELECT t, string_agg(w, ',' ORDER BY a, n, w), count(DISTINCT a) FROM ha GROUP BY t",
		"SELECT t FROM ha GROUP BY t",
		"SELECT t, stddev_samp(a), var_pop(n), stddev(a::float8) FROM ha GROUP BY t",
	} {
		ctx.WorkMem = 0
		want, files, _, _ := hashAggRows(t, hashAggFor(t, ctx, query), ctx)
		if files != 0 {
			t.Errorf("%s: %d files without a limit", query, files)
		}
		ctx.WorkMem = 64 << 10
		limit := hashsize.HashMemLimit(ctx.WorkMem, ctxHashMemMultiplier(ctx))
		agg := hashAggFor(t, ctx, query)
		for range 2 { // the second time as a rescan
			got, files, used, floor := hashAggRows(t, agg, ctx)
			if files < 4 {
				t.Errorf("%s: %d files", query, files)
			}
			// The groups that are in memory take all their rows, as in PostgreSQL.
			if !strings.Contains(query, "string_agg") && used > max(limit, floor)+4096 {
				t.Errorf("%s: %d bytes for the groups, hash_mem is %d", query, used, limit)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: %d rows, want %d", query, len(got), len(want))
			}
		}
	}
}

func spillFiles(ctx *Context) int {
	dir, err := ctx.spillDir()
	if err != nil {
		return 0
	}
	if dir == "" {
		dir = os.TempDir()
	}
	files, _ := filepath.Glob(filepath.Join(dir, "pgsql_tmp"+strconv.Itoa(os.Getpid())+".*"))
	return len(files)
}

// The plain aggregates and the variances use no field that plainAggState lacks.
func TestPlainAggStateIsComplete(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE pa (k int, i2 int2, i4 int4, i8 int8, n numeric, f4 float4, f8 float8, t text, d date, ts timestamptz, iv interval, b bytea, m money, a int[], r inet)")
	runSQL(t, ctx, `INSERT INTO pa SELECT g % 3, g, g, 9223372036854775000 + g, CASE WHEN g = 5 THEN 'NaN'::numeric WHEN g = 7 THEN 'Infinity' ELSE 1e30 + g END, g, CASE WHEN g = 4 THEN 'NaN' ELSE g::float8 END,
		't' || g, date '2020-01-01' + g, now(), g * interval '1 day', 'x', 5, ARRAY[g], '10.0.0.1' FROM generate_series(1, 30) g`)
	runSQL(t, ctx, "INSERT INTO pa VALUES (1)")
	var calls []string
	for _, c := range []string{"i2", "i4", "i8", "n", "f4", "f8", "t", "d", "ts", "iv", "b", "m", "a", "r"} {
		calls = append(calls, "count("+c+")", "min("+c+")", "max("+c+")")
		if !slices.Contains([]string{"t", "d", "ts", "b", "m", "a", "r"}, c) {
			calls = append(calls, "sum("+c+")", "avg("+c+")", "sum("+c+") FILTER (WHERE k > 1)")
		}
		if slices.Contains([]string{"i2", "i4", "i8", "n", "f4", "f8"}, c) {
			calls = append(calls, "stddev_samp("+c+")", "var_pop("+c+")")
		}
	}
	agg := hashAggFor(t, ctx, "SELECT k, "+strings.Join(calls, ", ")+" FROM pa GROUP BY k")
	if rows, _, _, _ := hashAggRows(t, agg, ctx); len(rows) != 3 {
		t.Errorf("%d groups", len(rows))
	}
	if err := agg.Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer agg.Close()
	for i := range agg.hashed.scratch {
		none := plainAggState{variance: &varianceState{}}
		none.load(&agg.hashed.scratch[i])
		if !reflect.DeepEqual(agg.hashed.scratch[i], aggRuntime{}) {
			t.Errorf("%s: %+v", calls[i], agg.hashed.scratch[i])
		}
	}
}

// What the groups really take in the heap is less than 1.5 times hash_mem. States that
// keep their rows grow after no group is added any more: here to less than 3 times.
func TestHashAggregateMemory(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	runSQL(t, ctx, "CREATE TABLE hm AS SELECT g FROM generate_series(1, 100000) g")
	ctx.WorkMem = 4 << 20
	limit := hashsize.HashMemLimit(ctx.WorkMem, ctxHashMemMultiplier(ctx))
	for _, query := range []string{
		"SELECT g, sum(g::numeric) FROM hm GROUP BY g",
		"SELECT 'key ' || g, count(*), max(g) FROM hm GROUP BY 1",
		"SELECT g, stddev_samp(g), var_pop(g::numeric) FROM hm GROUP BY g",
		"SELECT g % 20000, array_agg(repeat('x', 200)) FROM hm GROUP BY 1",
	} {
		t.Run(query, func(t *testing.T) {
			agg := hashAggFor(t, ctx, query)
			most := limit * 3 / 2
			if strings.Contains(query, "array_agg") {
				most = limit * 3
			}
			before := heap()
			if err := agg.Open(ctx); err != nil {
				t.Fatal(err)
			}
			defer agg.Close()
			if len(agg.hashed.pending) == 0 {
				t.Fatal("everything fits")
			}
			if used := heap() - before; used > most {
				t.Errorf("%d MB for the groups, hash_mem is %d MB", used>>20, limit>>20)
			}
		})
	}
}
