package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestToTimestampFloat8 pins to_timestamp(double precision), PG's
// float8_timestamptz: Unix seconds to a timestamptz, rounded after the shift
// to the Postgres epoch, with PG's NaN and range errors. The expected values
// are PG 18.3's at TimeZone UTC. M0149-0078d.
func TestToTimestampFloat8(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	for _, tc := range []struct{ arg, want string }{
		{"0", "1970-01-01 00:00:00"},
		{"1284352323.5", "2010-09-13 04:32:03.5"},
		{"1.0000005", "1970-01-01 00:00:01"},
		{"1.0000015", "1970-01-01 00:00:01.000002"},
		{"'infinity'::float8", "infinity"},
		{"'-infinity'::float8", "-infinity"},
	} {
		rows := runSQL(t, ctx, "SELECT to_timestamp("+tc.arg+")")
		d := rows[0][0]
		if !d.IsTimestampTZ() && !strings.Contains(tc.want, "infinity") {
			t.Errorf("to_timestamp(%s) is not a timestamptz datum: %+v", tc.arg, d)
		}
		if got := d.Format(); !strings.HasPrefix(got, tc.want) {
			t.Errorf("to_timestamp(%s) = %q, want %q", tc.arg, got, tc.want)
		}
	}
	for arg, want := range map[string]string{
		"'NaN'::float8": "timestamp cannot be NaN",
		"1e20":          `timestamp out of range: "1e+20"`,
		"-210866803201": `timestamp out of range: "-2.10867e+11"`,
	} {
		if _, err := runSQLErr(t, "SELECT to_timestamp("+arg+")"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("to_timestamp(%s) err = %v, want %q", arg, err, want)
		}
	}
	if rows := runSQL(t, ctx, "SELECT to_timestamp(NULL::float8)"); !rows[0][0].IsNull() {
		t.Errorf("to_timestamp(NULL) = %+v, want NULL", rows[0][0])
	}
}
