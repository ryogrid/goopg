package executor

import (
	"strings"
	"testing"
)

// TestArrayElementsGetOneType: transformArrayExpr gives the elements of ARRAY[]
// their common type, and a table made from them stores them.
func TestArrayElementsGetOneType(t *testing.T) {
	ctx, cleanup := newToastFixture(t)
	defer cleanup()
	for _, ddl := range []string{
		"CREATE TABLE src (g int)", "INSERT INTO src VALUES (1)",
		"CREATE TABLE arr AS SELECT array[g, 2.5] a, array[NULL, g] b, array['3', g] c, array[g, 5000000000] d, array[NULL, NULL] e FROM src",
		"CREATE TABLE names AS SELECT array['a', 'b'] a, array[1::int2] b, array[7::oid] c", "CREATE MATERIALIZED VIEW mv AS SELECT array['a', 'b'] a",
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ query, want string }{
		{"SELECT a, b, c, d, e FROM arr", "{1,2.5} {NULL,1} {3,1} {1,5000000000} {NULL,NULL}"},
		{"SELECT pg_typeof(a), pg_typeof(b), pg_typeof(c), pg_typeof(d), pg_typeof(e) FROM arr", "1231 1007 1007 1016 1009"},
		{"SELECT a, b, c FROM names", "{a,b} {1} {7}"},
		{"SELECT a FROM mv", "{a,b}"},
		{"SELECT a[2] * 2 FROM arr", "5.0"},
		{"SELECT array[g, count(*), 1.5] FROM src GROUP BY g", "{1,1,1.5}"},
		{"SELECT array[array[1.5], array[g]] FROM src", "{{1.5},{1}}"},
	} {
		var got []string
		for _, d := range runQuery(t, ctx, c.query)[0] {
			got = append(got, d.Format())
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: got %s, want %s", c.query, s, c.want)
		}
	}
	for query, want := range map[string]string{
		"SELECT array[g, true] FROM src": "ARRAY types integer and boolean cannot be matched",
		"SELECT array[g, 'x'] FROM src":  `invalid input syntax for type integer: "x"`,
	} {
		if err := runQueryExpectErr(ctx, query); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %s", query, err, want)
		}
	}
}
