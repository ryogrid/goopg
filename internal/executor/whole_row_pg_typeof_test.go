package executor

import (
	"strings"
	"testing"
)

// TestWholeRowPgTypeofIsTheRelationRowtype: a whole-row reference to a table
// or a view is a Var of the relation's rowtype (pg_class.reltype), so
// pg_typeof reports the relation's type, as it does for `rel.*` and for a
// grouped whole-row reference; a row constructor and a derived table's row
// stay `record`. goopg reported text for all of them. Each want is
// PG 18.3's answer. M0149-0001h1a36.
func TestWholeRowPgTypeofIsTheRelationRowtype(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE wr1 (a int, b text)")
	runSQL(t, ctx, "INSERT INTO wr1 VALUES (1, 'x')")
	runSQL(t, ctx, "CREATE VIEW wrv AS SELECT * FROM wr1")
	for _, c := range []struct{ query, want string }{
		{"SELECT pg_typeof(wr1)::text, pg_typeof(wr1.*)::text FROM wr1", "wr1|wr1"},
		{"SELECT pg_typeof(v)::text FROM wrv v", "wrv"},
		{"SELECT pg_typeof(x)::text, count(*) FROM wr1 x GROUP BY x", "wr1|1"},
		{"SELECT pg_typeof(ROW(1, 2))::text", "record"},
		{"SELECT pg_typeof(d)::text FROM (SELECT 1 AS z) d", "record"},
		{"SELECT pg_typeof(wr1)::oid = 'wr1'::regtype::oid FROM wr1", "t"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.query)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.query, got, c.want)
		}
	}
}

// TestPgTypeofArrayColumns: an array column's type is its element's array
// type — `int[]` is integer[], an enum array en[] — not the element type
// goopg reported. Each want is PG 18.3's answer. M0149-0001h1a41.
func TestPgTypeofArrayColumns(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TYPE pta_en AS ENUM ('a')")
	runSQL(t, ctx, "CREATE TABLE pta (i int[], tx text[], e pta_en[])")
	runSQL(t, ctx, "INSERT INTO pta VALUES ('{1}', '{a}', '{a}')")
	q := "SELECT pg_typeof(i)::text, pg_typeof(tx)::text, pg_typeof(e)::text, pg_typeof(i[1])::text, pg_typeof(array[1,2])::text FROM pta"
	if got, want := strings.Join(renderRows(runSQL(t, ctx, q)), ";"), "integer[]|text[]|pta_en[]|integer|integer[]"; got != want {
		t.Errorf("got %q, want PG's %q", got, want)
	}
}

// TestPgTypeofDomainColumns pins pg_typeof of a column declared over a
// domain: PG reports the domain (the Var's type is the attribute's
// atttypid), the domain's array type for a `d[]` column, and the domain for
// one element of it. An expression over the column is of the base type,
// because the operator coerces the domain to its base. Expected values are
// PG 18.3's. M0149-0001h1a41.
func TestPgTypeofDomainColumns(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE DOMAIN ptd_w AS int")
	runSQL(t, ctx, "CREATE TABLE ptd (a ptd_w, c ptd_w[], d int)")
	runSQL(t, ctx, "INSERT INTO ptd VALUES (1, '{1}', 2)")
	for _, tc := range []struct{ q, want string }{
		{"SELECT pg_typeof(a)::text, pg_typeof(c)::text, pg_typeof(d)::text FROM ptd", "ptd_w|ptd_w[]|integer"},
		{"SELECT pg_typeof(a + 1)::text, pg_typeof(c[1])::text, pg_typeof(c[1:1])::text, pg_typeof(a::int)::text FROM ptd", "integer|ptd_w|ptd_w[]|integer"},
		{"SELECT pg_typeof(a)::text FROM ptd GROUP BY a", "ptd_w"},
		{"SELECT (SELECT pg_typeof(a)::text) FROM ptd", "ptd_w"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, tc.q)), ";"); got != tc.want {
			t.Errorf("%s: got %q, want PG's %q", tc.q, got, tc.want)
		}
	}
}

// TestPgTypeofMultidimArrayConstructor pins the type of a multidimensional
// ARRAY constructor: elements that are arrays build an array of the same
// array type (PG array types carry no dimension count), and any number of
// subscripts on it yields the scalar element. Expected values are PG 18.3's.
// M0149-0001h1a41.
func TestPgTypeofMultidimArrayConstructor(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	q := "SELECT pg_typeof(array[[1]])::text, pg_typeof(array[array[1]])::text, pg_typeof(array[['a']])::text, pg_typeof((array[[1,2],[3,4]])[2][1])::text, (array[[1,2],[3,4]])[2][1]"
	if got, want := strings.Join(renderRows(runSQL(t, ctx, q)), ";"), "integer[]|integer[]|text[]|integer|3"; got != want {
		t.Errorf("got %q, want PG's %q", got, want)
	}
}
