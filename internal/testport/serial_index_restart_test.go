package testport

import (
	"strings"
	"testing"
)

// The pg_index row of an index on a serial column named a collation. After a
// restart the index was searched with a text comparison: lookups found nothing
// and the primary key took duplicates.
func TestPort_SerialIndexAfterRestart(t *testing.T) {
	c := newRewriteCluster(t, "serial-index-restart")
	mustSQL(t, c, `CREATE TABLE a (id serial PRIMARY KEY, x int)`)
	mustSQL(t, c, `INSERT INTO a (x) SELECT g FROM generate_series(1, 2000) g`)
	mustSQL(t, c, `CREATE TABLE b (id bigserial, x int)`)
	mustSQL(t, c, `INSERT INTO b (x) SELECT g FROM generate_series(1, 2000) g`)
	mustSQL(t, c, `CREATE INDEX b_id ON b (id)`)
	restartAfter(t, c, false)
	for _, table := range []string{"a", "b"} {
		res, err := c.PSQL("-Atqc", `SET enable_seqscan = off; SELECT count(*) FROM `+table+` WHERE id > 0; SELECT x FROM `+table+` WHERE id = 77`)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%v %s", err, res.Stderr)
		}
		if got := strings.Fields(res.Stdout); strings.Join(got, " ") != "2000 77" {
			t.Errorf("%s by its index: %v, want 2000 rows and 77", table, got)
		}
	}
	if res, err := c.PSQL("-c", `INSERT INTO a VALUES (77, 0)`); err == nil && res.ExitCode == 0 {
		t.Error("the primary key took a duplicate after the restart")
	}
}
