package executor

import "testing"

// TestBpcharComparedWithTextConstant: a constant that text concatenation folds
// to is text, so a char(n) column is compared as `(c)::text = 'ab '::text` and
// the trailing blank counts. Expected values are PostgreSQL 18.3's.
func TestBpcharComparedWithTextConstant(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	mustExec := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	mustExec(`CREATE TABLE bp (c char(5), i int4)`)
	mustExec(`INSERT INTO bp VALUES ('ab', 1), ('cd', 2)`)
	for _, index := range []bool{false, true} {
		if index {
			mustExec(`CREATE INDEX bp_c ON bp (c)`)
		}
		for _, tc := range []struct{ where, want string }{
			{`c = 'ab '`, "1"},
			{`c = 'ab' || ' '`, "0"},
			{`c = 'a' || 'b'`, "1"},
			{`c <= 'ab' || ' '`, "1"},
			{`c < 'ab' || ' '`, "1"},
			{`c = CASE WHEN true THEN 'ab' || ' ' END`, "0"},
			{`c IN ('ab' || ' ', 'zz' || ' ')`, "1"},
			{`c IN ('ab' || ' ')`, "0"},
			{`c = ANY (ARRAY['ab' || ' ', 'cd'])`, "1"},
		} {
			if got := bpcharValues(t, ctx, `SELECT count(*) FROM bp WHERE `+tc.where); got != tc.want {
				t.Errorf("index=%v %s: got %s rows, want %s", index, tc.where, got, tc.want)
			}
		}
	}
}
