package executor

import (
	"reflect"
	"testing"
)

// TestByteaAssignedToTextColumnUsesByteaout pins M0149-0065 against PG
// 18.3's assignment coercion (coerce_via_io): a bytea value stored into a
// text / varchar / char(n) column is converted through byteaout, so the
// column holds the '\x…' text an explicit ::text cast yields. goopg stored
// the raw bytes instead (length 2, not 6), for INSERT VALUES, INSERT …
// SELECT and UPDATE alike; logical replication then shipped those bytes
// and a bytea subscriber column rejected them (017_stream_ddl.pl).
func TestByteaAssignedToTextColumnUsesByteaout(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, "CREATE TABLE bt (k int, v varchar, t text, c char(8))"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO bt VALUES (1, '\x01ff'::bytea, '\x01ff'::bytea, '\x01ff'::bytea)`,
		`INSERT INTO bt SELECT 2, '\x0a0b'::bytea, '\x0a0b'::bytea, '\x0a0b'::bytea`,
		"INSERT INTO bt VALUES (3, 'x', 'x', 'x')",
		`UPDATE bt SET v = '\xab'::bytea WHERE k = 3`,
	} {
		if _, err := runQueryWithErr(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	got := runSQLRows(t, ctx, "SELECT k, v, length(v), t, c FROM bt ORDER BY k")
	want := []string{`1|\x01ff|6|\x01ff|\x01ff  `, `2|\x0a0b|6|\x0a0b|\x0a0b  `, `3|\xab|4|x|x       `}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %q\nwant %q", got, want)
	}
}
