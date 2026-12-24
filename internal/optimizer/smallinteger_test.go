package optimizer

import "testing"

func TestSmallIntegersCompareAsNumbers(t *testing.T) {
	for _, c := range []struct {
		a, b, typ string
		want      int
	}{
		{"9", "10", "int4", -1}, {"-9", "-10", "numeric", 1}, {"-5.00", "-5", "numeric", 0},
		{"007", "7", "int8", 0}, {"9", "10", "text", 1}, {"9", "10", "bpchar", 1},
		{"999999999999999", "1000000000000000", "numeric", -1}, {"-", "1", "text", -1}, {"0", "-0", "float8", 0},
	} {
		if got := histCmp(c.a, c.b, c.typ); got != c.want {
			t.Errorf("histCmp(%q, %q, %s) = %d, want %d", c.a, c.b, c.typ, got, c.want)
		}
		if c.typ != "text" && c.typ != "bpchar" && statLiteralEqual(c.a, c.b, c.typ) != (c.want == 0) {
			t.Errorf("statLiteralEqual(%q, %q, %s) = %v", c.a, c.b, c.typ, c.want != 0)
		}
	}
}
