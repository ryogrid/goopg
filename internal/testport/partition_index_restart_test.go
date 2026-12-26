package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PartitionedIndexesSurviveRestart (M0150-0109): the index of a
// partitioned table was gone after a restart, so that a partition created later
// had no index and took duplicate keys.
func TestPort_PartitionedIndexesSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "partindex")
	n.Start()
	n.SafePSQL("postgres", "CREATE DATABASE other")
	dbs := []string{"postgres", "other"}
	for _, db := range dbs {
		n.SafePSQL(db, `CREATE TABLE p (id int PRIMARY KEY, v int, w text) PARTITION BY RANGE (id);
CREATE INDEX pv ON p (v DESC, lower(w)) WHERE v > 0;
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (1) TO (10);
CREATE TABLE sub PARTITION OF p FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (id);
CREATE TABLE sub1 PARTITION OF sub FOR VALUES FROM (10) TO (20);
CREATE TABLE loose (LIKE p);
CREATE INDEX po ON ONLY p (w)`)
	}
	const state = `SELECT c.relname, c.relkind, i.indisvalid, i.indisprimary, h.inhparent::regclass, pg_get_indexdef(c.oid)
FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid LEFT JOIN pg_inherits h ON h.inhrelid = c.oid
WHERE i.indrelid >= 16384 ORDER BY 1`
	before := map[string]string{}
	for _, db := range dbs {
		before[db] = n.SafePSQL(db, state)
	}
	if !strings.Contains(before["other"], "p_pkey|I|t|t||CREATE UNIQUE INDEX p_pkey ON ONLY public.p") ||
		!strings.Contains(before["other"], "sub1_pkey|i|t|t|sub_pkey|") || !strings.Contains(before["other"], "po|I|f|f||") {
		t.Fatalf("indexes:\n%s", before["other"])
	}
	for _, how := range []string{"clean", "killed"} {
		if how == "clean" {
			n.Restart()
		} else {
			n.Stop(tapnode.StopImmediate)
			n.Start()
		}
		for _, db := range dbs {
			if got := n.SafePSQL(db, state); got != before[db] {
				t.Errorf("%s, %s:\n%s\nwant\n%s", how, db, got, before[db])
			}
		}
	}

	for _, db := range dbs {
		n.SafePSQL(db, `CREATE TABLE p3 PARTITION OF p FOR VALUES FROM (20) TO (30);
ALTER TABLE p ATTACH PARTITION loose FOR VALUES FROM (30) TO (40);
INSERT INTO p VALUES (1, 1), (11, 1), (21, 1), (31, 1)`)
		for _, id := range []string{"1", "11", "21", "31"} {
			if _, err := n.PSQL(db, "INSERT INTO p VALUES ("+id+", 2)"); err == nil || !strings.Contains(err.Error(), "duplicate key value violates unique constraint") {
				t.Errorf("%s: duplicate key %s: %v", db, id, err)
			}
		}
		if got := n.SafePSQL(db, `SELECT inhrelid::regclass FROM pg_inherits WHERE inhparent IN ('p_pkey'::regclass, 'pv'::regclass) ORDER BY inhrelid::regclass::text`); got != "loose_pkey\nloose_v_lower_idx\np1_pkey\np1_v_lower_idx\np3_pkey\np3_v_lower_idx\nsub_pkey\nsub_v_lower_idx" {
			t.Errorf("%s: partitions of the indexes:\n%s", db, got)
		}
	}

	// A detached partition keeps its indexes as its own; one still attached
	// goes with the parent's only.
	if _, err := n.PSQL("other", "DROP INDEX p1_v_lower_idx"); err == nil || !strings.Contains(err.Error(), "cannot drop index p1_v_lower_idx because index pv requires it") {
		t.Errorf("DROP INDEX of a partition: %v", err)
	}
	n.SafePSQL("other", "ALTER TABLE p DETACH PARTITION p1; DROP INDEX pv; DROP INDEX p1_v_lower_idx")
	n.Restart()
	if got := n.SafePSQL("other", `SELECT count(*) FROM pg_class WHERE relname ~ '_v_|^pv$'; SELECT count(*) FROM pg_inherits WHERE inhrelid = 'p1_pkey'::regclass; INSERT INTO p1 VALUES (1) ON CONFLICT DO NOTHING; SELECT count(*) FROM p1`); got != "0\n0\n1" {
		t.Errorf("after DETACH and DROP INDEX: %s", got)
	}
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM pg_class WHERE relname ~ '_v_|^pv$'"); got == "0" {
		t.Error("DROP INDEX reached the other database")
	}
}

// TestPort_PartitionKeepsItsConstraintIndex: an index of the partitioned table
// takes the primary key of a partition for it instead of a second index; for a
// primary key, only a primary key will do. PostgreSQL gives the same.
func TestPort_PartitionKeepsItsConstraintIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "partconstraint")
	n.Start()
	got := n.SafePSQL("postgres", `CREATE TABLE t (a int NOT NULL, b int) PARTITION BY RANGE (a); CREATE TABLE tp (a int PRIMARY KEY, b int, UNIQUE (b, a));
ALTER TABLE t ATTACH PARTITION tp FOR VALUES FROM (1) TO (9);
CREATE UNIQUE INDEX i1 ON t (a); CREATE UNIQUE INDEX i2 ON t (b, a); ALTER INDEX i1 ATTACH PARTITION tp_pkey; ALTER TABLE t ADD CONSTRAINT u UNIQUE (a);
SELECT inhrelid::regclass, inhparent::regclass FROM pg_inherits WHERE inhparent IN ('i1'::regclass, 'i2'::regclass, 'u'::regclass) ORDER BY 2, 1`)
	if want := "tp_pkey|i1\ntp_b_a_key|i2\ntp_a_key|u"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestPort_AddConstraintToPartitionedTable: the partitions get the index too.
// They did not, so that no row was checked.
func TestPort_AddConstraintToPartitionedTable(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "partadd")
	n.Start()
	n.SafePSQL("postgres", `CREATE TABLE t (a int NOT NULL, b int) PARTITION BY RANGE (a); CREATE TABLE t1 PARTITION OF t FOR VALUES FROM (1) TO (10);
CREATE TABLE t2 PARTITION OF t FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (a); CREATE TABLE t21 PARTITION OF t2 FOR VALUES FROM (10) TO (20);
ALTER TABLE t ADD CONSTRAINT u UNIQUE (a); ALTER TABLE t ADD PRIMARY KEY (a, b); INSERT INTO t VALUES (1, 1), (11, 1);
CREATE TABLE o (a int) PARTITION BY RANGE (a); CREATE TABLE o1 PARTITION OF o FOR VALUES FROM (1) TO (10); ALTER TABLE ONLY o ADD UNIQUE (a)`)
	for _, db := range []string{"new", "restarted"} {
		if got := n.SafePSQL("postgres", "SELECT string_agg(indexrelid::regclass::text, ' ' ORDER BY indexrelid::regclass::text) FROM pg_index WHERE indrelid >= 16384 AND indisvalid"); got != "t1_a_key t1_pkey t21_a_key t21_pkey t2_a_key t2_pkey t_pkey u" {
			t.Errorf("%s: valid indexes: %s", db, got)
		}
		for _, row := range []string{"(1, 2)", "(11, 2)"} {
			if _, err := n.PSQL("postgres", "INSERT INTO t VALUES "+row); err == nil || !strings.Contains(err.Error(), "duplicate key value violates unique constraint") {
				t.Errorf("%s: INSERT %s: %v", db, row, err)
			}
		}
		n.Restart()
	}
	n.SafePSQL("postgres", "ALTER TABLE t DROP CONSTRAINT u; INSERT INTO t VALUES (1, 2)")
	if _, err := n.PSQL("postgres", "CREATE TABLE q (b int NOT NULL) PARTITION BY RANGE (b); CREATE TABLE q1 (b int NOT NULL, k int PRIMARY KEY); ALTER TABLE q1 DROP COLUMN k; ALTER TABLE q1 ADD COLUMN c int; ALTER TABLE q ADD COLUMN c int NOT NULL; ALTER TABLE q1 ALTER c SET NOT NULL; ALTER TABLE q1 ADD PRIMARY KEY (c); ALTER TABLE q ATTACH PARTITION q1 FOR VALUES FROM (1) TO (5); ALTER TABLE q ADD PRIMARY KEY (b)"); err == nil || !strings.Contains(err.Error(), `multiple primary keys for table "q1" are not allowed`) {
		t.Errorf("a partition with another primary key: %v", err)
	}
}
