package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IndexBuildPages: CREATE INDEX fills the pages of a btree as _bt_buildadd and
// _bt_load do, so that relpages, on which the costs depend, are those of PG 18.3.
func TestPort_IndexBuildPages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select relname, relpages from pg_class where relname like 't\\_%' order by 1",
		// After inserts between the entries that are there.
		`insert into t select i, 'k' || i, i % 7, i from generate_series(1, 30000, 3) i;
set enable_seqscan = off; set enable_bitmapscan = off;
select count(*), min(a), max(a) from t where a between 100 and 20000;
select count(*) from t where c = 3; select count(*) from t where repeat(md5(a::text), 20) > repeat('8', 640);
select count(*) from t where a / 300 = 7; select count(*) from t where nullif(a % 3, 1) is null`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table t (a int, b text, c int, d numeric);
insert into t select i, 'k' || i, i % 7, i from generate_series(1, 30000) i;
create index t_a on t (a); create index t_b on t (b); create index t_c on t (c); create index t_d on t (d);
create index t_cb on t (c, b); create index t_incl on t (c) include (a);
create index t_dup on t ((a / 40)); create index t_dup2 on t ((a / 300)); create index t_null on t ((nullif(a % 3, 1)));
create index t_nodedup on t (c) with (deduplicate_items = off);
create index t_wide on t ((repeat(md5(a::text), 20))); -- three levels
create index t_f50 on t (a) with (fillfactor = 50); create index t_f100 on t (b) with (fillfactor = 100);
create unique index t_uniqnull on t ((nullif(a % 3, 1) * 0 + a)) where a > 0;
vacuum analyze t`)
			var got []string
			for i, q := range queries {
				if i == 1 {
					n.SafePSQL("postgres", "drop index t_uniqnull")
				}
				got = append(got, n.SafePSQL("postgres", q))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if len(pg) != len(queries) || len(g) != len(queries) {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s: goopg\n%s\nPG 18.3\n%s", q, g[i], pg[i])
		}
	}
}
