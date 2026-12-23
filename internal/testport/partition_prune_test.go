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
// with pruning and without.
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
	recorded, err := os.ReadFile("testdata/partition_prune.txt")
	if err != nil {
		t.Fatal(err)
	}
	n.SafePSQL("postgres", string(setup))

	const mark = "-- next"
	var sql strings.Builder
	sql.WriteString("SET timezone = 'America/New_York'; SET enable_indexscan = off; SET enable_bitmapscan = off; SET max_parallel_workers_per_gather = 0;\n")
	cases := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
	const rows = "SELECT count(*), md5(string_agg(r, ',' ORDER BY r COLLATE \"C\")) FROM "
	for i, c := range cases {
		f := strings.Split(c, "\t")
		table, where := f[0], " WHERE "+f[1]
		of := "(SELECT t::text AS r FROM " + table + " t" + where + ") s;\n"
		sql.WriteString("EXPLAIN (COSTS OFF) SELECT * FROM " + table + where + ";\n\\echo " + mark + "\n" + rows + of)
		change := "UPDATE " + table + " t SET b = b"
		if i%2 == 0 {
			change = "DELETE FROM " + table + " t"
		}
		for _, setting := range []string{"on", "off"} {
			sql.WriteString("SET enable_partition_pruning = " + setting + ";\n")
			if setting == "off" {
				sql.WriteString(rows + of)
			}
			sql.WriteString("BEGIN; WITH s AS (" + change + where + " RETURNING t::text AS r) " + rows + "s; ROLLBACK;\n")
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
		for at, got := range strings.Fields(out[2*i+1]) {
			if got != f[3] {
				t.Errorf("%s WHERE %s: rows %s of %s, PostgreSQL has %s", f[0], f[1], got,
					[]string{"SELECT", "a change", "SELECT without pruning", "a change without pruning"}[at], f[3])
			}
		}
	}
}

// TestPort_PartitionPruningPlans compares the plans of partition_prune_plans.sql
// with those that psql -At printed for PostgreSQL 18.3.
func TestPort_PartitionPruningPlans(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "plans", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	sql, err := os.ReadFile("testdata/partition_prune_plans.sql")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/partition_prune_plans.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.SafePSQL("postgres", string(sql)); got != strings.TrimSpace(string(want)) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
