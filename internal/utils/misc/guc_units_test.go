package misc

import (
	"strings"
	"testing"
)

// A setting with a unit in PostgreSQL has it here: without it, '1min' or '1s' is
// refused, and pg_settings does not show it.
func TestSettingsHaveUnits(t *testing.T) {
	r := BuildDefaultRegistry()
	for name, m := range pgSettingsMeta {
		v, ok := r.Get(name)
		if !ok || name == "wal_segment_size" /* a string here */ || m.VarType != "integer" && m.VarType != "real" {
			continue
		}
		if got := v.Unit != UnitNone; got != (m.Unit != "") {
			t.Errorf("%s: has a unit: %v, PostgreSQL's is %q", name, got, m.Unit)
			continue
		}
		var in string
		switch strings.TrimLeft(m.Unit, "0123456789") {
		case "":
			continue
		case "ms", "s", "min":
			in = "1d"
		default:
			in = "1GB"
		}
		if _, err := v.canonicalize(in); err != nil && !strings.Contains(err.Error(), "range") {
			t.Errorf("%s = %s: %v", name, in, err)
		}
	}
}
