package executor

import "testing"

// TestArrayIndexQuotedBraceElement: a brace in a quoted element does not make an
// array nested, and a nested array is looked up in the index as well
// (review/260831-2 EC-3).
func TestArrayIndexQuotedBraceElement(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, `CREATE TABLE zbrace (a text[])`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE INDEX zbrace_idx ON zbrace (a)`); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	runSQL(t, ctx, `INSERT INTO zbrace VALUES ('{"a{b"}'), ('{x}')`)

	rows, err := runSQLCtxErr(t, ctx, `SELECT count(*) FROM zbrace WHERE a = '{"a{b"}'`)
	if err != nil {
		t.Fatalf("equality probe on a quoted-brace element: %v", err)
	}
	if len(rows) != 1 || rows[0][0].Format() != "1" {
		t.Errorf("count = %v, want 1 (PG 18.3 returns 1)", rows)
	}

	// A nested literal: array_eq finds no one-dimensional row equal to it.
	rows, err = runSQLCtxErr(t, ctx, `SELECT count(*) FROM zbrace WHERE a = '{{1,2},{3,4}}'`)
	if err != nil {
		t.Fatalf("nested literal: %v (PG 18.3 returns count 0)", err)
	}
	if len(rows) != 1 || rows[0][0].Format() != "0" {
		t.Errorf("nested literal count = %v, want 0 (PG 18.3)", rows)
	}
}
