package testport

import (
	"strings"
	"testing"
)

// DROP CONSTRAINT of a constraint that is an index left the catalog rows and
// the file: after a restart the constraint was back, with an index that had
// missed the rows in between.
func TestPort_DropConstraintSurvivesRestart(t *testing.T) {
	c := newRewriteCluster(t, "drop-constraint-restart")
	for _, s := range []string{
		`CREATE TABLE k (a int PRIMARY KEY, b int, c int, CONSTRAINT ku UNIQUE (b), CONSTRAINT kx EXCLUDE USING btree (c WITH =))`,
		`CREATE TABLE keep (a int PRIMARY KEY, b int CONSTRAINT keepu UNIQUE)`,
		`CREATE TABLE p (a int, b int, CONSTRAINT pu UNIQUE (a, b)) PARTITION BY RANGE (a)`,
		`CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10)`,
		`INSERT INTO k VALUES (1, 1, 1)`,
		`INSERT INTO p VALUES (1, 1)`,
		`BEGIN; ALTER TABLE keep DROP CONSTRAINT keep_pkey; ALTER TABLE keep DROP CONSTRAINT keepu; ROLLBACK`,
		`INSERT INTO keep VALUES (1, 1)`,
		`ALTER TABLE k DROP CONSTRAINT ku`,
		`ALTER TABLE k DROP CONSTRAINT kx`,
		`ALTER TABLE k DROP CONSTRAINT k_pkey`,
		`ALTER TABLE p DROP CONSTRAINT pu`,
	} {
		mustSQL(t, c, s)
	}
	if res, err := c.PSQL("-c", `ALTER TABLE keep DROP CONSTRAINT nosuch`); err == nil && res.ExitCode == 0 {
		t.Error("DROP CONSTRAINT of a missing constraint succeeded")
	}
	check := func(when string) {
		t.Helper()
		mustSQL(t, c, `INSERT INTO k VALUES (1, 1, 1)`)
		mustSQL(t, c, `INSERT INTO p VALUES (1, 1)`)
		res, err := c.PSQL("-Atqc", `SELECT conname FROM pg_constraint WHERE contype IN ('p', 'u', 'x') ORDER BY 1; SELECT indexrelid::regclass::text FROM pg_index WHERE indrelid >= 16384 ORDER BY 1`)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%v %s", err, res.Stderr)
		}
		if got, want := strings.Join(strings.Fields(res.Stdout), " "), "keep_pkey keepu keep_pkey keepu"; got != want {
			t.Errorf("%s: constraints and indexes %s, want %s", when, got, want)
		}
		for _, s := range []string{`INSERT INTO keep VALUES (1, 2)`, `INSERT INTO keep VALUES (2, 1)`} {
			if res, err := c.PSQL("-c", s); err == nil && res.ExitCode == 0 {
				t.Errorf("%s: %s succeeded", when, s)
			}
		}
	}
	check("live")
	for _, kill := range []bool{false, true} {
		restartAfter(t, c, kill)
		check("after a restart")
	}
}
