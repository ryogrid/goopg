package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RowToJSONRecords: row_to_json / to_json render rows with their
// field names (f1.. for an anonymous ROW(...)), also inside an array of
// anonymous rows, whose elements keep their fields (PG's blessed record type);
// the four functions are strict, so NULL::record gives NULL. M0150-0059 found
// row_to_json missing; the array and NULL cases failed with "cannot make JSON
// of a record whose fields are not known here". Expected values are PG 18.3's
// (checked on the reference).
func TestPort_RowToJSONRecords(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "rowjson")
	n.Start()

	for _, c := range []struct{ q, want string }{
		{"SELECT string_agg(row_to_json(wb)::text, ' ') FROM (VALUES (1, 'z'), (2, NULL)) wb(a, b)", `{"a":1,"b":"z"} {"a":2,"b":null}`},
		{"SELECT row_to_json(ROW(1, 'x', true, 2.5, NULL))", `{"f1":1,"f2":"x","f3":true,"f4":2.5,"f5":null}`},
		{"SELECT row_to_json(wb, true) FROM (VALUES (1, 'z')) wb(a, b)", "{\"a\":1,\n \"b\":\"z\"}"},
		{"SELECT row_to_json(s) FROM (SELECT ROW(1,'a') AS r, ARRAY[ROW(1,'b')] AS ra) s", `{"r":{"f1":1,"f2":"a"},"ra":[{"f1":1,"f2":"b"}]}`},
		{"SELECT to_json(ARRAY[ROW(1,'b'), ROW(2, NULL)])", `[{"f1":1,"f2":"b"},{"f1":2,"f2":null}]`},
		{"SELECT to_jsonb(ARRAY[ROW(1,'b')])", `[{"f1": 1, "f2": "b"}]`},
		{"SELECT array_to_json(ARRAY[ROW(1,'b')])", `[{"f1":1,"f2":"b"}]`},
		{"SELECT (ARRAY[ROW(1,'b')])[1]", "(1,b)"},
		{"SELECT coalesce(row_to_json(NULL::record)::text, 'null') || ' ' || coalesce(to_json(NULL::record)::text, 'null') || ' ' || coalesce(array_to_json(NULL::record[])::text, 'null')", "null null null"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
