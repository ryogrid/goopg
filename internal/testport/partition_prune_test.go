package testport

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

var scanOf = regexp.MustCompile(`Scan (?:using \S+ )?on (\S+)`)

func scanned(plan string) string {
	var out []string
	for _, m := range scanOf.FindAllStringSubmatch(plan, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// TestPort_PartitionPruning runs random conditions over the tables of
// partition_prune.sql. partition_prune.txt has a line for each: the table, the
// condition, and from PostgreSQL 18.3 the partitions that are scanned and the
// number and the hash of the rows. SELECT, UPDATE and DELETE must find these rows
// with pruning and without. The conditions in partition_prune_run.txt have
// parameters, whose types and values follow (plan_cache_mode was
// force_generic_plan), and InitPlans; the partitions are those in the plan, not
// removed from it.
func TestPort_PartitionPruning(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "prune", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	setup, err := os.ReadFile("testdata/partition_prune.sql")
	if err != nil {
		t.Fatal(err)
	}
	n.SafePSQL("postgres", string(setup))
	for _, file := range []string{"partition_prune.txt", "partition_prune_run.txt"} {
		recorded, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		checkPruning(t, n, strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n"))
	}
}

func checkPruning(t *testing.T, n *tapnode.Node, cases []string) {
	const mark = "-- next"
	var sql strings.Builder
	sql.WriteString("SET timezone = 'America/New_York'; SET enable_indexscan = off; SET enable_bitmapscan = off; SET max_parallel_workers_per_gather = 0; SET plan_cache_mode = force_generic_plan;\n")
	const rows = "SELECT count(*), md5(string_agg(r, ',' ORDER BY r COLLATE \"C\")) FROM "
	for i, c := range cases {
		f := strings.Split(c, "\t")
		run := func(explain, statement string) string { return explain + statement + ";\n" }
		if len(f) > 4 {
			types, values := "", ""
			if f[4] != "" {
				types, values = "("+f[4]+")", "("+f[5]+")"
			}
			run = func(explain, statement string) string {
				return "PREPARE c" + types + " AS " + statement + ";\n" + explain + "EXECUTE c" + values + ";\nDEALLOCATE c;\n"
			}
		}
		table, where := f[0], " WHERE "+f[1]
		of := "(SELECT t::text AS r FROM " + table + " t" + where + ") s"
		sql.WriteString(run("EXPLAIN (COSTS OFF) ", "SELECT * FROM "+table+where) + "\\echo " + mark + "\n" + run("", rows+of))
		change := "UPDATE " + table + " t SET b = b"
		if i%2 == 0 {
			change = "DELETE FROM " + table + " t"
		}
		for _, setting := range []string{"on", "off"} {
			sql.WriteString("SET enable_partition_pruning = " + setting + ";\n")
			if setting == "off" {
				sql.WriteString(run("", rows+of))
			}
			sql.WriteString("BEGIN;\n" + run("", "WITH s AS ("+change+where+" RETURNING t::text AS r) "+rows+"s") + "ROLLBACK;\n")
		}
		sql.WriteString("RESET enable_partition_pruning;\n\\echo " + mark + "\n")
	}
	out := strings.Split(n.SafePSQL("postgres", sql.String()), mark)
	if len(out) != 2*len(cases)+1 {
		t.Fatalf("%d results of %d conditions", len(out)/2, len(cases))
	}
	for i, c := range cases {
		f := strings.Split(c, "\t")
		if got := scanned(out[2*i]); got != f[2] {
			t.Errorf("%s WHERE %s: scans %s, PostgreSQL %s", f[0], f[1], got, f[2])
		}
		results := strings.Fields(out[2*i+1])
		if len(results) != 4 {
			t.Errorf("%s WHERE %s: %d results", f[0], f[1], len(results))
		}
		for at, got := range results {
			if got != f[3] {
				t.Errorf("%s WHERE %s: rows %s of %s, PostgreSQL has %s", f[0], f[1], got,
					[]string{"SELECT", "a change", "SELECT without pruning", "a change without pruning"}[at%4], f[3])
			}
		}
	}
}

// TestPort_PartitionPruningPlans compares the plans of partition_prune_plans.sql
// with those that psql -At printed for PostgreSQL 18.3.
func TestPort_PartitionPruningPlans(t *testing.T) {
	comparePlans(t, "partition_prune_plans")
}

// TestPort_PartitionConstraintExclusionPlans does the same for tables, members of
// inheritance trees and partitions that their constraints or contradictions in
// the condition exclude.
func TestPort_PartitionConstraintExclusionPlans(t *testing.T) {
	comparePlans(t, "constraint_exclusion_plans")
}

// TestPort_ParameterArrayIndex: `col = ANY ($1)` uses an index as in PostgreSQL,
// and finds the same rows.
func TestPort_ParameterArrayIndex(t *testing.T) {
	comparePlans(t, "param_array_index")
}

func comparePlans(t *testing.T, name string) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "plans", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	sql, err := os.ReadFile("testdata/" + name + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.SafePSQL("postgres", string(sql)); got != strings.TrimSpace(string(want)) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestPort_OuterJoinKeys: a.x and a.y are not equal in
// a LEFT JOIN b ON a.x = b.k AND a.y = b.k, so neither condition is redundant.
func TestPort_OuterJoinKeys(t *testing.T) {
	comparePlans(t, "outer_join_keys")
}

// TestPort_SubpartitionOrder: an Append of partitions in the order of the keys, where
// a partition that is partitioned itself is a Merge Append below it. Three levels are
// compared by their rows only: the plan here lacks the Append of the second level.
func TestPort_SubpartitionOrder(t *testing.T) {
	comparePlans(t, "subpartition_order")
}

// TestPort_UnusedAggregates: remove_unused_subquery_outputs before the grouping is
// planned, so that no column is read for an aggregate that nobody reads.
func TestPort_UnusedAggregates(t *testing.T) {
	comparePlans(t, "unused_aggregates")
}

// TestPort_IndexExpressionStats: ANALYZE collects statistics of the expressions that
// are keys of an index, and the estimates use them (examine_variable). They are there
// after a restart.
func TestPort_IndexExpressionStats(t *testing.T) {
	comparePlans(t, "index_expression_stats")

	n := tapnode.NewGoopg(t, repoRoot(t), "exprstats", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	n.SafePSQL("postgres", `CREATE TABLE r (a int, t varchar(10));
		INSERT INTO r SELECT i % 7, 'T' || i FROM generate_series(1, 700) i;
		CREATE INDEX r_i ON r (a, (a % 5), lower(t)); ANALYZE r`)
	const stats = `SELECT * FROM pg_stats WHERE tablename = 'r_i' ORDER BY attname;
		EXPLAIN SELECT a % 5 FROM r GROUP BY a % 5`
	before := n.SafePSQL("postgres", stats)
	if strings.Count(before, "|r_i|") != 2 || !strings.Contains(before, "rows=5 ") {
		t.Errorf("statistics of r_i and a plan with 5 groups expected:\n%s", before)
	}
	n.Restart()
	if after := n.SafePSQL("postgres", stats); after != before {
		t.Errorf("after a restart:\n%s\nbefore:\n%s", after, before)
	}
}

// TestPort_ExpressionIndex: conditions on the expressions of an index use it, with the
// plans and the rows of PostgreSQL, also after every kind of change of the table.
func TestPort_ExpressionIndex(t *testing.T) {
	comparePlans(t, "expression_index")
	comparePlans(t, "expression_index_bitmap")
	comparePlans(t, "expression_index_join")
	comparePlans(t, "expression_index_order")
	comparePlans(t, "minmax_correlated")
}

// TestPort_GroupedSubqueryConstant: a constant that WHERE has for a column reaches
// the grouped subquery of IN, EXISTS and NOT EXISTS, which is not made unique again,
// and a key of ORDER BY that repeats an earlier one is dropped.
func TestPort_GroupedSubqueryConstant(t *testing.T) {
	comparePlans(t, "grouped_subquery_constant")
}

// TestPort_IndexOnlyStar: a table beside `*` or `t.*`, or below a view of which not all
// columns are read, can be read from its index only.
func TestPort_IndexOnlyStar(t *testing.T) {
	comparePlans(t, "index_only_star")
}

// TestPort_PartitionConstraintExclusion runs random conditions over the tables of
// constraint_exclusion.sql, which have random CHECK constraints. A line of
// constraint_exclusion.txt has the setting of constraint_exclusion, the table, the
// condition, and from PostgreSQL 18.3 the tables scanned and the number of rows.
// Without exclusion the number must be the same.
func TestPort_PartitionConstraintExclusion(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "exclusion", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	setup, err := os.ReadFile("testdata/constraint_exclusion.sql")
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := os.ReadFile("testdata/constraint_exclusion.txt")
	if err != nil {
		t.Fatal(err)
	}
	const mark = "-- next"
	cases := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	sql := strings.Builder{}
	sql.WriteString("SET timezone = 'UTC';\n" + string(setup))
	for _, c := range cases {
		f := strings.Split(c, "\t")
		query := "SELECT count(*) FROM " + f[1] + " WHERE " + f[2] + ";\n"
		sql.WriteString("SET constraint_exclusion = " + f[0] + ";\nEXPLAIN (COSTS OFF) " + query +
			"\\echo " + mark + "\n" + query + "SET constraint_exclusion = off;\n" + query + "\\echo " + mark + "\n")
	}
	out := strings.Split(n.SafePSQL("postgres", sql.String()), mark)
	if len(out) != 2*len(cases)+1 {
		t.Fatalf("%d results of %d conditions", len(out)/2, len(cases))
	}
	for i, c := range cases {
		f := strings.Split(c, "\t")
		if got := scanned(out[2*i]); got != f[3] {
			t.Errorf("%s: scans %q", c, got)
		}
		if got := strings.Fields(out[2*i+1]); len(got) != 2 || got[0] != f[4] || got[1] != f[4] {
			t.Errorf("%s: %v rows", c, got)
		}
	}
}

// TestPort_PartitionPruned: a table with one partition is pruned like others.
func TestPort_PartitionPruned(t *testing.T) { runCompareScript(t, "partition_pruned") }

// TestPort_SubqueryQuals: conditions on the columns of a grouped subquery move into
// its WHERE or HAVING, also those of ON and those with columns of outer queries.
func TestPort_SubqueryQuals(t *testing.T) {
	comparePlans(t, "subquery_quals")
}

// TestPort_FunctionSettings: a statement in a function is planned with the settings
// that hold there.
func TestPort_FunctionSettings(t *testing.T) {
	comparePlans(t, "function_settings")
}

// TestPort_LateralPlans: LATERAL items take part in the join search.
func TestPort_LateralPlans(t *testing.T) {
	comparePlans(t, "lateral_plans")
}

// TestPort_HashCosts: what the costs of hash joins and hashed aggregates depend on,
// such as widths, the number of buckets and the memory.
func TestPort_HashCosts(t *testing.T) {
	comparePlans(t, "hash_costs")
}

// TestPort_InheritedStatsImport: pg_restore_attribute_stats keeps the statistics of
// an inheritance tree beside those of the parent's own rows. They are there after a
// restart.
func TestPort_InheritedStatsImport(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "inhstats", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	restore := func(inherited, distinct string) string {
		return `SELECT pg_restore_attribute_stats('schemaname', 'public', 'relname', 'p', 'attname', 'a',
			'inherited', ` + inherited + `, 'null_frac', 0::real, 'avg_width', 4, 'n_distinct', ` + distinct + `::real);`
	}
	n.SafePSQL("postgres", "CREATE TABLE p (a int); CREATE TABLE c () INHERITS (p); INSERT INTO c SELECT generate_series(1, 5000);"+
		restore("true", "7")+restore("false", "3"))
	const query = `SELECT inherited, n_distinct FROM pg_stats WHERE tablename = 'p' ORDER BY 1;
		EXPLAIN SELECT a FROM p GROUP BY a`
	check := func(when string) {
		t.Helper()
		got := n.SafePSQL("postgres", query)
		if !strings.HasPrefix(got, "f|3\nt|7\n") || !strings.Contains(strings.SplitN(got, "\n", 4)[2], "rows=7 ") {
			t.Errorf("%s:\n%s", when, got)
		}
	}
	check("imported")
	n.Restart()
	check("after a restart")
}
