package misc

import "testing"

// TestParseIntRejectsOverflow: a value that does not fit has to be an error with
// a hint, whatever its unit.
func TestParseIntRejectsOverflow(t *testing.T) {
	for _, c := range []struct {
		in     string
		native Unit
	}{
		{"9000000TB", UnitKB},
		{"9223372036854775d", UnitMs},
		{"9223372036854775807TB", UnitKB},
		{"2TB", UnitKB},
		{"99999999999999999999", UnitNone},
	} {
		if got, hint, ok := parseInt(c.in, c.native); ok || hint != intRangeHint {
			t.Errorf("parseInt(%q) = %d, %q, %v", c.in, got, hint, ok)
		}
	}
	for in, want := range map[string]int64{"8MB": 8 * 1024, "1.5MB": 1536, "0x10kB": 16, "010": 8, "1e3": 1000, " 1 MB ": 1024, "100000B": 98} {
		if got, _, ok := parseInt(in, UnitKB); !ok || got != want {
			t.Errorf("parseInt(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
}
