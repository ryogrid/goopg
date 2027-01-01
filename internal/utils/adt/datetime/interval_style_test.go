package datetime

import "testing"

// TestEncodeIntervalStyles pins interval_out under all four IntervalStyle
// values (EncodeInterval, datetime.c). M0149-0001h1a89 found the setting
// ignored; it now matches PG 18.3. Expected strings are PG's — the
// sql_standard ones are interval.out's "non-standard interval values in the
// sql style" block.
func TestEncodeIntervalStyles(t *testing.T) {
	const h = int64(3600_000_000)
	const m = int64(60_000_000)
	const s = int64(1_000_000)
	cases := []struct {
		style        IntervalStyle
		months, days int32
		micros       int64
		want         string
	}{
		{IntervalPostgresVerbose, 0, 0, 5*h + 30*m, "@ 5 hours 30 mins"},
		{IntervalPostgresVerbose, 0, 0, -h, "@ 1 hour ago"},
		{IntervalPostgresVerbose, 14, -3, 4*h + 5*m + 6*s, "@ 1 year 2 mons -3 days 4 hours 5 mins 6 secs"},
		{IntervalSQLStandard, 0, 1, -h, "+0-0 +1 -1:00:00"},
		{IntervalSQLStandard, 0, -1, h, "+0-0 -1 +1:00:00"},
		{IntervalSQLStandard, 14, -3, 4*h + 5*m + 6789000, "+1-2 -3 +4:05:06.789"},
		{IntervalSQLStandard, -14, 3, -(4*h + 5*m + 6789000), "-1-2 +3 -4:05:06.789"},
		{IntervalSQLStandard, 0, 1, 2*h + 3*m + 4*s, "1 2:03:04"},
		{IntervalSQLStandard, -14, 0, 0, "-1-2"},
		{IntervalSQLStandard, 0, 0, 0, "0"},
		{IntervalISO8601, 14, 3, 4*h + 5*m + 6500000, "P1Y2M3DT4H5M6.5S"},
		{IntervalISO8601, 0, -1, 0, "P-1D"},
		{IntervalISO8601, 0, 0, 0, "PT0S"},
		{IntervalPostgres, 0, 1, -h, "1 day -01:00:00"},
	}
	for _, c := range cases {
		if got := EncodeInterval(c.months, c.days, c.micros, c.style); got != c.want {
			t.Errorf("style %d (%d mons, %d days, %d us): got %q, want PG's %q", c.style, c.months, c.days, c.micros, got, c.want)
		}
	}
}
