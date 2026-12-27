package postmaster

import "testing"

func TestCharacterPosition(t *testing.T) {
	for _, c := range []struct {
		query string
		pos   int
		want  int
	}{{"select a", 8, 8}, {"select ö, a", 12, 11}, {"ö", 1, 1}, {"ö", 3, 2}, {"a", 0, 0}, {"a", 9, 9}} {
		if got := characterPosition(c.query, c.pos); got != c.want {
			t.Errorf("characterPosition(%q, %d) = %d, want %d", c.query, c.pos, got, c.want)
		}
	}
}
