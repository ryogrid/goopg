package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Character strings that look like a uuid, a pg_lsn, an array or a row, two of each kind
// that would be the same value of that type. ty has real values of such types.
var textShapeTables = []string{
	"CREATE TABLE sh (id int, c char(45), t text, v varchar(60))",
	"INSERT INTO sh SELECT i, x, x, x FROM (VALUES (1, 'abcdefab-1234-1234-1234-123456789abc'), (2, 'ABCDEFAB-1234-1234-1234-123456789ABC'), (3, 'abcdefab123412341234123456789abc'), (4, '0/0A'), (5, '0/A'), (6, '10/0'), (7, '9/0'), (8, '{01}'), (9, '{1}'), (10, '[1:1]={01}'), (11, '[1:1]={1}'), (12, '(01,2)'), (13, '(1,2)')) s(i, x)",
	"CREATE TABLE ty (id int, u uuid, l pg_lsn, a int[], n inet)",
	"INSERT INTO ty VALUES (1, 'abcdefab-1234-1234-1234-123456789abc', '0/A', '{1}', '10.0.0.1'), (2, 'bbbbbbbb-1234-1234-1234-123456789abc', '10/0', '{10}', '9.0.0.1'), (3, '00000000-0000-0000-0000-000000000001', '9/0', '{9}', '10.0.0.0/8')",
	"CREATE DOMAIN dmr AS int4multirange",
	"CREATE DOMAIN darr AS int[]",
	"CREATE TABLE one (id int, m int4multirange, d dmr, a int[], da darr, j jsonb, t text)",
	`INSERT INTO one VALUES (1, '{[1,3)}', '{[1,3)}', '{1,2}', '{1,2}', '{"a":1}', '{1,2}'), (2, '{}', '{}', '{}', '{}', '{}', '{}')`,
}

// textShapeQueries are run with each column of sh for $. One that is no SELECT is a
// condition, and the result is the ids that it finds. The results are those of PostgreSQL
// 18.3, and the same for the three columns.
var textShapeQueries = [][2]string{
	{"$ = 'ABCDEFAB-1234-1234-1234-123456789ABC'", "2"},
	{"$ = 'ABCDEFAB-1234-1234-1234-123456789ABC' OR id + id < 0", "2"},
	{"$ = '0/A' OR id + id < 0", "5"},
	{"$ = '{1}' OR id + id < 0", "9"},
	{"$ = '[1:1]={1}' OR id + id < 0", "11"},
	{"$ < '9/0' OR id + id < 0", "4 5 6 12 13"},
	{"lower($) = '0/a'", "5"},
	{"($ = '{1}') IS TRUE", "9"},
	{"$ IN ('0/A', '{1}', 'x') OR id + id < 0", "5 9"},
	{"'{1}' IN ($, 'x')", "9"},
	{"$ = ANY (ARRAY['0/A', '(1,2)'])", "5 13"},
	{"$ < ANY (ARRAY['{1}'])", "1 2 3 4 5 6 7 8 10 11 12 13"},
	{"$ < ANY (ARRAY['10/0', '(1,2)'])", "4 5 12 13"},
	{"$ >= ALL (ARRAY['[1:1]={1}', '0/A'])", "1 3 8 9 11"},
	{"$ <> ALL (ARRAY['0/A', '{1}'])", "1 2 3 4 6 7 8 10 11 12 13"},
	{"CASE $ WHEN '0/A' THEN true WHEN '{1}' THEN true ELSE false END", "5 9"},
	{"nullif($, '0/A') IS NULL", "5"},
	{"nullif($, 'ABCDEFAB-1234-1234-1234-123456789ABC') IS NULL", "2"},
	{"$ IS NOT DISTINCT FROM '[1:1]={1}'", "11"},
	{"($, id) < ('10/0', 0)", "4 5 12 13"},
	{"($, 1) IN (('0/A', 1), ('{1}', 1))", "5 9"},
	{"greatest($, '9/0') = '9/0'", "4 5 6 7 12 13"},
	{"$ BETWEEN '0/A' AND '9/0' OR id + id < 0", "5 6 7"},
	{"$ < (SELECT x.$ FROM sh x WHERE id = 2)", "4 5 6 7 12 13"},
	{"($, 1) < (SELECT x.$, 1 FROM sh x WHERE id = 2)", "4 5 6 7 12 13"},
	{"$ IN (SELECT x.$ FROM sh x WHERE id IN (2, 5))", "2 5"},
	{"$ < ANY (SELECT x.$ FROM sh x WHERE id = 5)", "4 12 13"},
	{"SELECT id FROM sh ORDER BY $, id", "12;13;4;5;6;7;2;10;11;1;3;8;9"},
	{"SELECT count(DISTINCT $) FROM sh", "13"},
	{"SELECT count(*) FROM (SELECT DISTINCT $ FROM sh) s", "13"},
	{"SELECT count(*) FROM (SELECT $ FROM sh GROUP BY $) s", "13"},
	{"SELECT rtrim(min($)), rtrim(max($)) FROM sh WHERE id > 3", "(01,2)|{1}"},
	{"SELECT rtrim(max($)) FROM sh WHERE id IN (6, 7)", "9/0"},
	{"SELECT id, rank() OVER (ORDER BY $) FROM sh ORDER BY id", "1|10;2|7;3|11;4|3;5|4;6|5;7|6;8|12;9|13;10|8;11|9;12|1;13|2"},
	{"SELECT a.id, b.id FROM sh a JOIN sh b ON a.$ = b.$ AND b.id IN (2, 3, 5, 9, 11, 13) ORDER BY 1, 2", "2|2;3|3;5|5;9|9;11|11;13|13"},
	{"SELECT a.id, count(*) FROM sh a JOIN sh b ON a.$ < b.$ GROUP BY a.id ORDER BY 1", "1|3;2|6;3|2;4|10;5|9;6|8;7|7;8|1;10|5;11|4;12|12;13|11"},
}

// textShapeTypedQueries are for ty: here the operator of the type decides, also for an
// untyped literal.
var textShapeTypedQueries = [][2]string{
	{"u = 'ABCDEFAB-1234-1234-1234-123456789ABC'", "1"},
	{"u = 'abcdefab123412341234123456789abc' OR id + id < 0", "1"},
	{"u IN ('{ABCDEFAB-1234-1234-1234-123456789ABC}', 'ABCDEFAB-1234-1234-1234-123456789ABC')", "1"},
	{"u = ANY (ARRAY['ABCDEFAB-1234-1234-1234-123456789ABC']::uuid[])", "1"},
	{"nullif(u, 'ABCDEFAB-1234-1234-1234-123456789ABC') IS NULL", "1"},
	{"CASE u WHEN 'ABCDEFAB-1234-1234-1234-123456789ABC' THEN true ELSE false END", "1"},
	{"'ABCDEFAB-1234-1234-1234-123456789ABC' >= u", "1 3"},
	{"l = '0/0A'", "1"},
	{"l = '0/0A' OR id + id < 0", "1"},
	{"l < 'A/0' OR id + id < 0", "1 3"},
	{"l IN ('00/A', '10/00')", "1 2"},
	{"l > ANY (ARRAY['9/0']::pg_lsn[])", "2"},
	{"l IS NOT DISTINCT FROM '0/0A'", "1"},
	{"nullif(l, '0/0A') IS NULL", "1"},
	{"SELECT id FROM ty ORDER BY l", "1;3;2"},
	{"SELECT min(l), max(l), greatest(max(l), '9/0') FROM ty", "0/A|10/0|10/0"},
	{"SELECT a.id, b.id FROM ty a JOIN ty b ON a.l < b.l ORDER BY 1, 2", "1|2;1|3;3|2"},
	{"a = '{01}'", "1"},
	{"a = '[1:1]={1}' OR id + id < 0", "1"},
	{"a < '{10}' OR id + id < 0", "1 3"},
	{"a IN ('{01}', '{9}')", "1 3"},
	{"SELECT id FROM ty ORDER BY a", "1;3;2"},
	{"SELECT max(a) FROM ty", "{10}"},
	{"(a, 1) IN (SELECT ARRAY[1], 1)", "1"},
	{"n = '10.0.0.1/32'", "1"},
	{"n < '10.0.0.0/9' OR id + id < 0", "2 3"},
	{"SELECT id FROM ty ORDER BY n", "2;3;1"},
	{"SELECT u::text = 'ABCDEFAB-1234-1234-1234-123456789ABC', l::text < '9/0', a::text = '{01}' FROM ty WHERE id = 1", "f|t|f"},
	{"SELECT id FROM ty ORDER BY l::text", "1;2;3"},
	{"SELECT '0/0A' = '0/A', '{01}' = '{1}', pg_lsn '0/0A' = '0/A', '{01}'::int[] = '{1}'", "f|f|t|t"},
}

// oneItemQueries have a list with one item, whose value looks like an array: only its
// declared type tells whether it is one.
var oneItemQueries = [][2]string{
	{"SELECT '{[1,3)}'::int4multirange = ANY (ARRAY['{[1,3)}'::int4multirange]), '{[1,3)}'::int4multirange IN ('{[1,3)}'), '{}'::int4multirange <> ALL (ARRAY['{}'::int4multirange])", "t|t|f"},
	{"SELECT id, m = ANY (ARRAY[m]), m IN (m), d = ANY (ARRAY[d]), d IN (d), m = ANY (ARRAY[d]), m <> ALL (ARRAY[m]) FROM one ORDER BY id", "1|t|t|t|t|t|f;2|t|t|t|t|t|f"},
	{"SELECT id, j = ANY (ARRAY[j]), j IN (j), t = ANY (ARRAY[t]), t IN (t), '1' = ANY (ARRAY[t]) FROM one ORDER BY id", "1|t|t|t|t|f;2|t|t|t|t|f"},
	{"SELECT id, 1 = ANY (ARRAY[a]), 3 = ANY (ARRAY[a]), 1 <> ALL (ARRAY[a]), 1 = ANY (a), a IN (a) FROM one ORDER BY id", "1|t|f|f|t|t;2|f|f|t|f|t"},
	{"SELECT id, 1 = ANY (da), da IN (da), a IN (da) FROM one ORDER BY id", "1|t|t|t;2|f|t|t"},
	{"SELECT id FROM one WHERE m = ANY (ARRAY['{[1,3)}'::int4multirange])", "1"},
	{"SELECT a.id, b.id FROM one a JOIN one b ON a.m = ANY (ARRAY[b.m]) ORDER BY 1, 2", "1|1;2|2"},
}

// The declared types decide how two values compare, not what they look like: with both
// evaluators, every kind of join, the filter of the nested loop, and kernels.
func TestTextShapesCompareByType(t *testing.T) {
	ctx := jitProgramFixture(t)
	for _, q := range textShapeTables {
		runSQL(t, ctx, q)
	}
	type query struct{ sql, want string }
	var queries []query
	add := func(from, col string, list [][2]string) {
		for _, q := range list {
			if !strings.HasPrefix(q[0], "SELECT") {
				q[0] = "SELECT string_agg(id::text, ' ' ORDER BY id) FROM " + from + " WHERE " + q[0]
			}
			queries = append(queries, query{strings.ReplaceAll(q[0], "$", col), q[1]})
		}
	}
	for _, col := range []string{"c", "t", "v"} {
		add("sh", col, textShapeQueries)
	}
	add("ty", "", textShapeTypedQueries)
	add("", "", oneItemQueries)
	on, off := forceJit(t, ctx)
	joins, scans := useJoinKernels(t, 0), &scanKernels{Provider: testJitProvider}
	defer func() { nlFilterDisabled = false }()
	for _, mode := range []struct {
		name                string
		hash, merge, filter bool
		slab, jit           bool
	}{
		{name: "interpreted, hash join", hash: true},
		{name: "interpreted, merge join", merge: true},
		{name: "interpreted, nested loop"},
		{name: "compiled, hash join", hash: true, slab: true},
		{name: "compiled, merge join", merge: true, slab: true},
		{name: "compiled, nested loop", slab: true},
		{name: "compiled, nested loop with a filter", slab: true, filter: true},
		{name: "kernels of scans", slab: true, jit: true, hash: true},
		{name: "kernels of joins", slab: true, jit: true},
	} {
		ps := optimizer.DefaultPlannerSettings()
		ps.MaxParallelWorkersPerGather = 0
		ps.EnableHashJoin, ps.EnableMergeJoin, ps.EnableNestLoop = mode.hash, mode.merge, !mode.hash && !mode.merge
		nlFilterDisabled = !mode.filter
		off()
		if mode.jit {
			on()
			if mode.hash {
				jit.ReplaceProvider(scans)
			} else {
				jit.ReplaceProvider(joins)
			}
		}
		for _, q := range queries {
			stmts, err := parser.Parse(q.sql)
			if err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
			plan, err := optimizer.PlanWithSettings(stmts[0], ctx.Catalog, ps)
			if err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
			advanceStmtCounter(ctx)
			var op Operator
			if mode.slab {
				op, err = BuildFastIterator(plan)
			} else {
				op, err = Build(plan)
			}
			if err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
			scoped := &stmtCTEScopeOp{Operator: op, plan: plan}
			rows, err := Run(scoped, ctx)
			if err != nil {
				t.Errorf("%s: %s: %v", mode.name, q.sql, err)
			} else if got := strings.Join(renderRows(rows), ";"); got != q.want {
				t.Errorf("%s: %s\ngot  %s\nwant %s", mode.name, q.sql, got, q.want)
			}
		}
	}
	if n, m := scans.compiled.Load(), joins.compiled.Load(); n == 0 || m == 0 {
		t.Errorf("%d kernels for scans, %d for joins", n, m)
	}
}
