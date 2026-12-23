package testport

import (
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RenameColumnFollowsExpressions: goopg keeps the expressions of a
// table by column name, so RENAME COLUMN has to change them.
func TestPort_RenameColumnFollowsExpressions(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "rename")
	n.Start()
	n.SafePSQL("postgres", `CREATE TABLE pk (k int PRIMARY KEY)`)
	n.SafePSQL("postgres", `INSERT INTO pk VALUES (1)`)
	n.SafePSQL("postgres", `CREATE TABLE t (a int CHECK (a > 0), b int, g int GENERATED ALWAYS AS (a + 1) STORED, r int NOT NULL REFERENCES pk (k), CHECK (b IS NULL OR b > a))`)
	n.SafePSQL("postgres", `CREATE INDEX ti ON t ((a + b)) INCLUDE (r) WHERE a > 1`)
	n.SafePSQL("postgres", `CREATE STATISTICS ts ON a, b, (a * 2) FROM t`)
	n.SafePSQL("postgres", `INSERT INTO t (a, b, r) VALUES (3, 4, 1)`)
	n.SafePSQL("postgres", `ALTER TABLE t RENAME a TO aa`)
	n.SafePSQL("postgres", `ALTER TABLE t RENAME r TO rr`)
	n.SafePSQL("postgres", `ALTER TABLE pk RENAME k TO kk`)
	a := 10
	check := func(when string) {
		t.Helper()
		a++
		n.SafePSQL("postgres", `INSERT INTO t (aa, b, rr) VALUES (`+strconv.Itoa(a)+`, 50, 1)`)
		for stmt, want := range map[string]string{
			`INSERT INTO t (aa, b, rr) VALUES (-1, 5, 1)`:   "t_a_check",
			`INSERT INTO t (aa, b, rr) VALUES (9, 5, 1)`:    "t_check",
			`INSERT INTO t (aa, b, rr) VALUES (5, 6, 2)`:    "t_r_fkey",
			`INSERT INTO t (aa, b, rr) VALUES (5, 6, NULL)`: "not-null",
			`DELETE FROM pk`: "t_r_fkey",
		} {
			if out, err := n.PSQL("postgres", stmt); err == nil || !strings.Contains(out+err.Error(), want) {
				t.Errorf("%s: %s: %s %v, want %s", when, stmt, out, err, want)
			}
		}
		for q, want := range map[string]string{
			`SELECT g FROM t WHERE aa = ` + strconv.Itoa(a):       strconv.Itoa(a + 1),
			`SELECT pg_get_indexdef('ti'::regclass)`:      "CREATE INDEX ti ON public.t USING btree (((aa + b))) INCLUDE (rr) WHERE (aa > 1)",
			`SELECT pg_get_statisticsobjdef(oid) FROM pg_statistic_ext WHERE stxname = 'ts'`: "CREATE STATISTICS public.ts ON aa, b, (aa * 2) FROM public.t",
			`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 't_r_fkey'`: "FOREIGN KEY (rr) REFERENCES pk(kk)",
		} {
			if got := n.SafePSQL("postgres", q); got != want {
				t.Errorf("%s: %s:\n%s\nwant\n%s", when, q, got, want)
			}
		}
	}
	check("after RENAME")
	n.SafePSQL("postgres", `BEGIN; ALTER TABLE t RENAME aa TO zz; ROLLBACK`)
	check("after a rolled back RENAME")
	n.Stop("fast")
	n.Start()
	check("after a restart")
	// Read for its predicate alone, the index has no key to look up.
	if got := n.SafePSQL("postgres", `SET enable_seqscan = off; SELECT count(*) FROM t WHERE aa + b = 7 AND aa > 1`); strings.TrimPrefix(got, "SET\n") != "1" {
		t.Errorf("scan of the partial expression index: %s", got)
	}
}
