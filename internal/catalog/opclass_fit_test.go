package catalog

import "testing"

func TestOpclassAcceptsType(t *testing.T) {
	for _, c := range []struct {
		class uint32
		typ   string
		want  bool
	}{
		{1978, "int4", true}, {1978, "integer", true}, {1978, "int8", false}, {1978, "text", false},
		{3126, "text", true}, {3126, "varchar", true}, {3126, "int4", false},
		{1981, "oid", true}, {1981, "regclass", true}, {1981, "int4", false},
		{1978, "some_domain", true}, {999999, "int4", true},
	} {
		if got := OpclassAcceptsType(c.class, c.typ); got != c.want {
			t.Errorf("OpclassAcceptsType(%d, %q) = %t, want %t", c.class, c.typ, got, c.want)
		}
	}
}
