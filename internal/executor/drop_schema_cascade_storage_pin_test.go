package executor

import (
	"strings"
	"testing"
)

// TestDropSchemaCascadeRemovesItsTables pins DROP SCHEMA … CASCADE dropping its
// tables and their indexes as relations (performDeletion over every dependent
// object): no pg_class row survives and the names can be used again.
// M0149-0032h suspected the schema branch removed the tables from the
// in-memory catalog only; a fresh-cluster probe (2026-12-30) also showed the
// table and index files gone after commit, which this single-transaction
// fixture cannot observe. Owner work fixed it.
func TestDropSchemaCascadeRemovesItsTables(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	run := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	one := func(q string) string { return strings.Join(renderRows(runSQL(t, ctx, q)), ";") }
	run(`CREATE SCHEMA sx`)
	run(`CREATE TABLE sx.t (a int PRIMARY KEY)`)
	run(`INSERT INTO sx.t VALUES (1)`)
	run(`DROP SCHEMA sx CASCADE`)
	if got := one(`SELECT count(*) FROM pg_class WHERE relname IN ('t', 't_pkey')`); got != "0" {
		t.Errorf("pg_class rows after DROP SCHEMA CASCADE = %s, want 0", got)
	}
	run(`CREATE SCHEMA sx`)
	run(`CREATE TABLE sx.t (a int PRIMARY KEY)`)
	if got := one(`SELECT count(*) FROM sx.t`); got != "0" {
		t.Errorf("recreated sx.t has %s rows, want 0", got)
	}
}
