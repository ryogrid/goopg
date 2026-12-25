package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestJoinReadSetsMatchFullDecode: neither the probe of a nested loop decodes the
// columns that nothing reads, nor does a projection below another compute them, and
// the rows are those of the full decode. In the third run such a column has a value
// that panics if it is read. EXPLAIN ANALYZE runs the probe as the query does.
func TestJoinReadSetsMatchFullDecode(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE jo (a numeric, id numeric PRIMARY KEY, b text, c numeric, d int, e text)")
	runSQL(t, ctx, "INSERT INTO jo SELECT x * 3, x, repeat('b', x % 30), x * 0.5, x % 11, 'e' || x FROM generate_series(1, 2000) x")
	runSQL(t, ctx, "CREATE TABLE jl (p numeric, q numeric, oid numeric, r text, qty numeric, u int, w text)")
	runSQL(t, ctx, "INSERT INTO jl SELECT x, x + 1, x % 2500, 'r' || x, x % 50, x % 13, repeat('w', x % 20) FROM generate_series(1, 6000) x")
	runSQL(t, ctx, "ANALYZE jo")
	runSQL(t, ctx, "ANALYZE jl")
	hash := optimizer.DefaultPlannerSettings()
	hash.MaxParallelWorkersPerGather = 0
	hash.EnableNestLoop, hash.EnableMergeJoin = false, false
	nest := hash
	nest.EnableNestLoop, nest.EnableHashJoin, nest.EnableBitmapScan = true, false, false
	merge := hash
	merge.EnableMergeJoin, merge.EnableHashJoin = true, false
	queries := []string{
		"SELECT jo.id, jo.c, jl.qty FROM jo JOIN jl ON jo.id = jl.oid",
		"SELECT jl.qty, jo.e FROM jl LEFT JOIN jo ON jo.id = jl.oid",
		"SELECT jl.w, jo.d + 1 FROM jl JOIN jo ON jo.id = jl.oid AND jo.c > jl.p * 0.1",
		"SELECT jl.w FROM jl WHERE EXISTS (SELECT FROM jo WHERE jo.id = jl.oid AND jo.d > jl.u)",
		"SELECT jl.w FROM jl WHERE NOT EXISTS (SELECT FROM jo WHERE jo.id = jl.oid AND jo.d > jl.u)",
		"SELECT jl.qty, x.e, y.b FROM jl JOIN jo x ON x.id = jl.oid JOIN jo y ON y.id = x.d",
		"SELECT jl.qty, (SELECT max(d) FROM jo WHERE jo.id < jl.u) FROM jl JOIN jo ON jo.id = jl.oid WHERE jl.p < 60",
		"SELECT jl.qty, jo FROM jl JOIN jo ON jo.id = jl.oid",
		"SELECT jl.ctid, jo.tableoid::regclass, jo.d FROM jl JOIN jo ON jo.id = jl.oid",
	}
	applied, hook := 0, indexReadSetApplied
	indexReadSetApplied = func() { applied++ }
	t.Cleanup(func() { indexReadSetApplied = hook })
	t.Cleanup(func() { scanSkipDisabled, indexReadSetsDisabled, aggScanReadSetDisabled, seqScanDeformPoison = false, false, false, false })
	run := func(q string, ps optimizer.PlannerSettings) string {
		return strings.Join(drainIteratorRows(t, ctx, planWithSettings(t, ctx, q, ps)), "\n")
	}
	for name, ps := range map[string]optimizer.PlannerSettings{"hash": hash, "nest": nest, "merge": merge} {
		for i, q := range queries {
			got := run(q, ps)
			scanSkipDisabled, indexReadSetsDisabled, aggScanReadSetDisabled = true, true, true
			want := run(q, ps)
			scanSkipDisabled, indexReadSetsDisabled, aggScanReadSetDisabled = false, false, false
			seqScanDeformPoison = true
			poisoned := run(q, ps)
			seqScanDeformPoison = false
			if got != want || poisoned != want || want == "" {
				t.Errorf("%s %s: rows differ from those of the full decode", name, q)
			}
			if name != "nest" || i > 2 {
				continue
			}
			for _, q := range []string{q, "EXPLAIN ANALYZE " + q} {
				applied = 0
				run(q, ps)
				if applied == 0 {
					t.Errorf("%s: the probe decodes every column", q)
				}
			}
		}
	}
}
