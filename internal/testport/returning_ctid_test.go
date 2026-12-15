package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ReturningCtid: RETURNING ctid reports the TID of the tuple the
// statement wrote — the new tuple for INSERT and UPDATE (HOT or not, across
// partitions, ON CONFLICT DO UPDATE), the deleted tuple for DELETE — as PG's
// RETURNING projects from the slot the table AM filled. goopg evaluated
// RETURNING over a bare row, so ctid read NULL, including in PL/pgSQL's
// RETURNING ctid INTO. The PG 18.3 arm is the oracle. M0149-0001h1a84.
func TestPort_ReturningCtid(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	steps := []string{
		`create table t (a int, b text)`,
		`insert into t values (1, 'x') returning ctid`,
		`insert into t values (2, 'y'), (3, 'z') returning ctid, a`,
		`insert into t values (4, 'w') returning t.ctid, *`,
		`update t set b = 'u' where a = 2 returning ctid, a`,
		`update t set a = a + 100 where a > 3 returning ctid, a`,
		`delete from t where a = 1 returning ctid, a`,
		`insert into t select 5, 'q' returning ctid`,
		`do $$ declare c tid; begin insert into t values (8, 'p') returning ctid into c; raise notice 'c=%', c; end $$`,
		`with ins as (insert into t values (10, 'm') returning ctid) select * from ins`,
		`create table p (k int, v int) partition by range (k); create table p1 partition of p for values from (0) to (10); create table p2 partition of p for values from (10) to (20)`,
		`insert into p values (1, 1), (11, 2) returning ctid, k`,
		`update p set k = 12 where k = 1 returning ctid, k`,
		`delete from p where k = 11 returning ctid`,
		`create table big (a int, pad text); insert into big select g, repeat('x', 500) from generate_series(1, 30) g`,
		`update big set pad = repeat('y', 600) where a = 1 returning ctid`,
		`create table uq (k int primary key, v int)`,
		`insert into uq values (1, 1) on conflict (k) do update set v = uq.v + 1 returning ctid, v`,
		`insert into uq values (1, 1) on conflict (k) do update set v = uq.v + 1 returning ctid, v`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range steps {
				out, stderr, _ := n.PSQLExit("postgres", q)
				got = append(got, out+"|"+stderr)
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range steps {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg: %s\nPG 18.3: %s", q, g[i], pg[i])
		}
	}
}
