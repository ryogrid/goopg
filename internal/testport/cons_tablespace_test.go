package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ConstraintIndexTablespace: USING INDEX TABLESPACE on CREATE
// TABLE's column and table PRIMARY KEY / UNIQUE, on EXCLUDE (also in ALTER
// TABLE ADD) puts the constraint's index there; a partition's cloned index
// takes its parent index's tablespace (generateClonedIndexStmt); all of it
// survives a restart. M0150-0101 found the clause a syntax error.
func TestPort_ConstraintIndexTablespace(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "constblspc")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLESPACE ts LOCATION '"+t.TempDir()+"'")
	n.SafePSQL("postgres", `CREATE TABLE t1 (a int PRIMARY KEY USING INDEX TABLESPACE ts, b int UNIQUE USING INDEX TABLESPACE ts);
		CREATE TABLE t2 (a int, b int, PRIMARY KEY (a) USING INDEX TABLESPACE ts, UNIQUE (b) USING INDEX TABLESPACE pg_default);
		CREATE TABLE t3 (c int, EXCLUDE USING btree (c WITH =) USING INDEX TABLESPACE ts);
		CREATE TABLE t4 (a int PRIMARY KEY USING INDEX TABLESPACE ts) PARTITION BY LIST (a);
		CREATE TABLE t4a PARTITION OF t4 FOR VALUES IN (1);
		CREATE TABLE t5 (c int);
		ALTER TABLE t5 ADD EXCLUDE USING btree (c WITH =) USING INDEX TABLESPACE ts;
		INSERT INTO t1 VALUES (1, 1)`)
	const q = `SELECT string_agg(c.relname || ':' || coalesce((SELECT spcname FROM pg_tablespace WHERE oid = c.reltablespace), '-'), ',' ORDER BY c.relname)
		FROM pg_class c WHERE c.relkind IN ('i', 'I') AND c.relname ~ '^t[0-9]'`
	const want = "t1_b_key:ts,t1_pkey:ts,t2_b_key:-,t2_pkey:ts,t3_c_excl:ts,t4_pkey:ts,t4a_pkey:ts,t5_c_excl:ts"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("before restart:\n got %s\nwant %s", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("after restart:\n got %s\nwant %s", got, want)
	}
	if got := n.SafePSQL("postgres", "SET enable_seqscan = off; SELECT b FROM t1 WHERE a = 1"); got != "1" {
		t.Errorf("t1 by its primary key: %q", got)
	}
	if _, stderr, code := n.PSQLExit("postgres", "CREATE TABLE t6 (a int PRIMARY KEY USING INDEX TABLESPACE nosuch)"); code == 0 || !strings.Contains(stderr, `tablespace "nosuch" does not exist`) {
		t.Errorf("unknown tablespace: exit %d, %q", code, stderr)
	}
}
