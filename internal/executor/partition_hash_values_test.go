package executor

import (
	"fmt"
	"testing"
)

// The partitions PostgreSQL 18.3 chooses out of 1024. The shards of one table can run on
// different processors, so this has to hold where no PostgreSQL is there to compare with.
func TestPartitionHashValues(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	for i, c := range []struct {
		typ, value string
		remainder  int
	}{
		{"numeric", "1234567.8900::numeric", 626},
		{"numeric", "(-0.00001)::numeric", 152},
		{"numeric", "5999972::numeric", 388},
		{"text", "'1-URGENT'::text", 569},
		{"text", "'a longer text than twelve bytes, ü'::text", 381},
		{"timestamp", "'1994-01-01 12:34:56.789'::timestamp", 255},
		{"char(10)", "'AIR'::char(10)", 199},
		{"float8", "(-1.5e300)::float8", 121},
		{"float8", "0.1::float8", 502},
	} {
		table := fmt.Sprintf("hashed%d", i)
		if err := runDDL(t, ctx, fmt.Sprintf("CREATE TABLE %s (k %s) PARTITION BY HASH (k)", table, c.typ)); err != nil {
			t.Fatal(err)
		}
		rows := runQuery(t, ctx, fmt.Sprintf("SELECT r FROM generate_series(0, 1023) r WHERE satisfies_hash_partition('%s'::regclass, 1024, r, %s)", table, c.value))
		if len(rows) != 1 || rows[0][0].Int != int64(c.remainder) {
			t.Errorf("%s: %v, want %d", c.value, rows, c.remainder)
		}
	}
}

// 2^63 does not fit; what the processor makes of it differs.
func TestFloatToBigintAtTheLimit(t *testing.T) {
	for _, text := range []string{"9223372036854775808", "9223372036854775807", "-9223372036854777856"} {
		if v, err := roundFloatToInt(NewStringDatum(text), 0); err == nil {
			t.Errorf("float8 %s: %d", text, v)
		}
	}
	if v, err := roundFloat4ToInt(NewStringDatum("9223372036854775808"), 0); err == nil {
		t.Errorf("float4: %d", v)
	}
	if v, err := roundFloatToInt(NewStringDatum("-9223372036854775808"), 0); err != nil || v != -1<<63 {
		t.Errorf("%d, %v", v, err)
	}
}
