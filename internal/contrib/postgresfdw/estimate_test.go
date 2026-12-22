package postgresfdw

import "testing"

func TestParseEstimate(t *testing.T) {
	for line, want := range map[string]remoteCosts{
		`Seq Scan on "T 1"  (cost=0.00..22.50 rows=1000 width=47)`:   {0, 22.5, 1000, 47},
		`Seq Scan on "x (cost=1"  (cost=1e+10..2e10 rows=3 width=0)`: {1e10, 2e10, 3, 0},
	} {
		if got, ok := parseEstimate(line); !ok || got != want {
			t.Errorf("%s: %v %v", line, got, ok)
		}
	}
	for _, line := range []string{"", "Seq Scan on t", "Result  (rows=1 width=4)", "Seq Scan  (cost=1..2 rows=3)", "Seq Scan  (cost=1..2 rows=x width=3)"} {
		if got, ok := parseEstimate(line); ok {
			t.Errorf("%s: %v", line, got)
		}
	}
}
