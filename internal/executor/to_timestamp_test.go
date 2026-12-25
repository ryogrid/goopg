package executor

import "testing"

// TestParseFromChar pins do_to_timestamp's fields; messages and the errors are compared
// with PostgreSQL in testdata/types/formatting_input.sql.
func TestParseFromChar(t *testing.T) {
	for _, c := range []struct{ text, format, want string }{
		{"1994-Feb-03", "YYYY-Mon-DD", "1994-02-03 00:00:00"}, // HammerDB's loader
		{"2006-01-02 15:04:05", "YYYY-MM-DD HH24:MI:SS", "2006-01-02 15:04:05"},
		{"06/Jan/02", "YY/Mon/DD", "2006-01-02 00:00:00"},
		{"20060102150405", "YYYYMMDDHH24MISS", "2006-01-02 15:04:05"},
		{"2006  1 2", "YYYY MM DD", "2006-01-02 00:00:00"},
		{"2006x01x02", "YYYYxMMxDD", "2006-01-02 00:00:00"},
		{"2454000", "J", "2006-09-21 00:00:00"},
		{"2006 W01 2", `IYYY "W"IW ID`, "2006-01-03 00:00:00"},
		{"2006 366", "YYYY DDD", ""},
		{"25", "HH24", ""},
	} {
		r, err := parseFromChar(nil, c.text, c.format)
		if got := r.wall().Format("2006-01-02 15:04:05"); (err == nil) != (c.want != "") || err == nil && got != c.want {
			t.Errorf("to_timestamp(%q, %q) = %s, %v, want %q", c.text, c.format, got, err, c.want)
		}
	}
}
