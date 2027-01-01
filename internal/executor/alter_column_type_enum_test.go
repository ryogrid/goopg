package executor

import (
	"errors"
	"sort"
	"strings"
	"testing"
)

// TestAlterColumnTypeToEnum pins ALTER TABLE ... ALTER COLUMN ... TYPE to and
// from an enum (ATExecAlterColumnType rewrites the table through the USING
// expression). M0150-0020 found it failing with "kind 9 cannot encode as
// mood"; owner work fixed the rewrite. A label that is not in the enum fails
// as enum_in does, and with no statement position: the value is read at run
// time, not coerced by the parser, so PG reports no cursor. A literal keeps
// its position at the literal, for an array as well.
func TestAlterColumnTypeToEnum(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, q := range []string{
		`CREATE TYPE mood AS ENUM ('sad', 'happy')`,
		`CREATE TABLE m2 (a text)`,
		`INSERT INTO m2 VALUES ('sad'), ('happy'), (NULL)`,
		`ALTER TABLE m2 ALTER COLUMN a TYPE mood USING a::mood`,
		`CREATE TABLE m5 (a text[])`,
		`INSERT INTO m5 VALUES ('{sad,happy}')`,
		`ALTER TABLE m5 ALTER COLUMN a TYPE mood[] USING a::mood[]`,
		`CREATE TABLE m4 (a text)`,
		`INSERT INTO m4 VALUES ('zz')`,
	} {
		if err := runDDL(t, ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rows := renderRows(runSQL(t, ctx, `SELECT a::text, (a < 'happy')::text FROM m2`))
	sort.Strings(rows)
	if got := strings.Join(rows, ";"); got != "NULL|NULL;happy|false;sad|true" {
		t.Errorf("m2 after ALTER: %q", got)
	}
	if got := strings.Join(renderRows(runSQL(t, ctx, `SELECT a::text, (a[2] > 'sad')::text FROM m5`)), ";"); got != "{sad,happy}|true" {
		t.Errorf("m5 after ALTER: %q", got)
	}
	wantPos := map[string]int{
		`ALTER TABLE m4 ALTER COLUMN a TYPE mood USING a::mood`: 0,
		`SELECT a::mood FROM m4`:                                0,
		`SELECT 'zz'::mood`:                                     7, // 0-based: the literal
		`SELECT '{zz}'::mood[]`:                                 7,
	}
	for q, pos := range wantPos {
		err := runDDL(t, ctx, q)
		var ee *ExecError
		if !errors.As(err, &ee) || ee.Message != `invalid input value for enum mood: "zz"` {
			t.Errorf("%s: got %v, want invalid input value for enum mood", q, err)
			continue
		}
		if ee.Pos != pos {
			t.Errorf("%s: position %d, want %d", q, ee.Pos, pos)
		}
	}
}
