package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PartitionExpressionKeyRouting: tuple routing computes a partition
// key expression with the full expression evaluator, as PG's
// FormPartitionKeyDatum (execPartition.c) does — upper(), ltrim(), modulo,
// a boolean comparison, multi-column RANGE expressions and a nested level all
// route INSERT, COPY and a partition-moving UPDATE to the partition PG picks.
// goopg evaluated keys with a small hand-written evaluator that returned NULL
// for any function but abs() and rejected `%` and `>`, so the INSERT failed
// with "no partition of relation … found for row" (regress partition_join's
// plt1_e stayed empty) or landed in the DEFAULT partition. The PG 18.3 arm is
// the oracle. P0-E31.
func TestPort_PartitionExpressionKeyRouting(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	steps := []string{
		`create table ex1 (c text) partition by list (upper(c)); create table ex1_a partition of ex1 for values in ('A'); create table ex1_d partition of ex1 default; insert into ex1 values ('a'), ('b'), (null); select tableoid::regclass, c from ex1 order by c`,
		`create table plt1_e (a int, b int, c text) partition by list (ltrim(c, 'A')); create table plt1_e_p1 partition of plt1_e for values in ('0000', '0003'); create table plt1_e_p2 partition of plt1_e for values in ('0001', '0002'); insert into plt1_e select i, i, 'A' || to_char(i, 'FM0000') from generate_series(0, 3) i; select tableoid::regclass, * from plt1_e order by a`,
		`update plt1_e set c = 'A0003' where a = 2; select tableoid::regclass, a, c from plt1_e order by a`,
		`create table rx (a int, b int) partition by range ((a + b), (a * 2)); create table rx1 partition of rx for values from (0, 0) to (10, 100); create table rx2 partition of rx for values from (10, 100) to (100, 1000); insert into rx values (1, 2), (5, 4), (50, 1); select tableoid::regclass, * from rx order by a`,
		`create table nx (a int) partition by list ((a % 3)); create table nx0 partition of nx for values in (0); create table nx1 partition of nx for values in (1, 2); insert into nx values (3), (4), (5); select tableoid::regclass, a from nx order by a`,
		`create table bx (a int) partition by list ((a > 5)); create table bxt partition of bx for values in (true); create table bxf partition of bx for values in (false); insert into bx values (1), (9); select tableoid::regclass, a from bx order by a`,
		`create table nest (a int, b text) partition by list (lower(b)); create table nest_x partition of nest for values in ('x') partition by range ((a * 10)); create table nest_x1 partition of nest_x for values from (0) to (100); insert into nest values (5, 'X'); select tableoid::regclass, * from nest`,
		`select c from ex1 where upper(c) = 'A' order by c; select a from plt1_e where ltrim(c, 'A') = '0003' order by a`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range steps {
				got = append(got, n.SafePSQL("postgres", q))
			}
			copyFile := filepath.Join(t.TempDir(), "ex1.txt")
			if err := os.WriteFile(copyFile, []byte("A\nq\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			n.SafePSQL("postgres", "copy ex1 from '"+copyFile+"'")
			got = append(got, n.SafePSQL("postgres", "select tableoid::regclass, c from ex1 order by c"))
			if _, _, exit := n.PSQLExit("postgres", "insert into nx values (-1)"); exit == 0 {
				t.Errorf("insert of a row whose key matches no partition succeeded")
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	all := append(append([]string{}, steps...), "copy ex1")
	for i, q := range all {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
