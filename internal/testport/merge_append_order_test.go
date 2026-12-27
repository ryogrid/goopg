package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPort_MergeAppendOrder compares the rows of Merge Appends with those of PostgreSQL in
// their order, also where the sort keys are equal: which input comes first then follows from
// binaryheap.c.
func TestPort_MergeAppendOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	pg, goopg := startUpstreamPG(t, bin, "oracle"), startUpstreamGoopg(t, repo)
	run := func(port, sql string) string {
		t.Helper()
		out, err := exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", "postgres", "-c", sql).CombinedOutput()
		if err != nil {
			t.Fatalf("%s\n%v\n%s", sql, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	setup := "create table m (h int, k int, s text, d numeric, id int) partition by list (h);"
	for p := range 9 {
		if p == 7 { // two levels
			setup += "create table m7 partition of m for values in (7, 17) partition by list (h); create table m7a partition of m7 for values in (7); create table m7b partition of m7 for values in (17);"
			continue
		}
		setup += fmt.Sprintf("create table m%d partition of m for values in (%d);", p, p)
	}
	setup += `insert into m select case when i % 10 = 9 then 17 else i % 10 end, case when i * 7 % 11 = 0 then null else i * 7 % 13 end, 's' || i * 5 % 6, i * 3 % 5, i
			from generate_series(1, 400) i where i % 10 <> 4 or i < 30;
		create index on m (k); create index on m (k desc nulls last, s); create index on m (s); create index on m (d, k); analyze m;`
	for _, port := range []string{pg, goopg} {
		run(port, setup)
	}
	const settings = "set enable_sort = off; set enable_seqscan = off; set enable_bitmapscan = off; set enable_incremental_sort = off; set enable_hashagg = off; set max_parallel_workers_per_gather = 0;"
	for _, q := range []string{
		"select k, h, id from m order by k",
		"select k, h from m order by k desc", // a backward scan has equal keys in another order (P17-151)
		"select k, s, h, id from m order by k desc nulls last, s",
		"select s, h, id from m order by s",
		"select d, k, h, id from m order by d, k",
		"select d, k, h, id from m order by d, k limit 37",
		"select d, k, tableoid::regclass, ctid from m order by d, k",
		"select k, h, id from m where h in (0, 3, 7, 17) order by k",
		"select k, h, id from m where h = any (array[(select 3), 5, 6]) order by k",
		"select k, array_agg(id) from m where k is not null group by k order by k",
		"select x.k, x.id, y.id from (select * from m where id < 40 order by k) x, lateral (select id from m where k > x.k order by k limit 2) y",
		"begin; declare c scroll cursor for select k, h, id from m order by k; move 20 in c; fetch 5 from c; move backward 10 in c; fetch 8 from c; commit",
		"select k, h, id from m order by k offset 11 rows fetch next 9 rows with ties",
	} {
		plan := run(goopg, settings+"explain (costs off) "+strings.TrimPrefix(strings.Split(q, "; move")[0], "begin; declare c scroll cursor for "))
		if !strings.Contains(plan, "Merge Append") {
			t.Errorf("%s: no Merge Append\n%s", q, plan)
		}
		if want, got := run(pg, settings+q), run(goopg, settings+q); got != want {
			t.Errorf("%s:\n%s", q, fdwTextDiff(t, want, got))
		}
	}
}
