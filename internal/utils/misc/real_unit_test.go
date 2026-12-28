package misc

import "testing"

// TestRealSettingKeepsBaseUnit: the stored value of a real setting with a unit is
// a bare number that its readers can parse; SHOW adds the unit (PostgreSQL 18.3).
func TestRealSettingKeepsBaseUnit(t *testing.T) {
	r := BuildDefaultRegistry()
	s := NewSessionRegistry(r)
	for _, c := range []struct{ set, value, show string }{
		{"50", "50", "50ms"},
		{"1500us", "1.5", "1500us"},
		{"80.1", "80.1", "80100us"},
		{"0.0005", "0.0005", "0.5us"},
		{"0.1s", "100", "100ms"},
		{"0", "0", "0"},
	} {
		if err := s.Set("vacuum_cost_delay", c.set, false); err != nil {
			t.Fatal(err)
		}
		_, value, _ := s.Get("vacuum_cost_delay")
		_, show, _ := s.GetDisplay("vacuum_cost_delay")
		if value != c.value || show != c.show {
			t.Errorf("%s: value %q, shown %q; want %q, %q", c.set, value, show, c.value, c.show)
		}
	}
}
