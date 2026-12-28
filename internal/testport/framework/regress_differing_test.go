package framework

import "testing"

func TestDifferingLines(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"a\nb\nc", "a\nb\nc", 0},
		{"a\nb\nc", "c\nb\na", 0},
		{"a\nb\nc", "a\nx\nc", 2},
		{"a\na", "a", 1},
		{"a", "a\nb\nb", 2},
	} {
		if got := differingLines(c.a, c.b); got != c.want {
			t.Errorf("differingLines(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
