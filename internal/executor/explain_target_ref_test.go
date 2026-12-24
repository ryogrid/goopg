package executor

import "testing"

// A partition's name in the range table is its own; ExplainTargetRel prints it
// once, also behind the schema that VERBOSE adds.
func TestScanTargetRef(t *testing.T) {
	for _, c := range []struct{ rel, ref, want string }{
		{"public.t_1", "t_1", "public.t_1"},
		{"t_1", "t_1", "t_1"},
		{"public.t_1", "t", "public.t_1 t"},
		{"public.at_1", "t_1", "public.at_1 t_1"},
		{`public."T.t_1"`, "t_1", `public."T.t_1" t_1`},
		{"", "t", "t"},
	} {
		if got := scanTargetRef(c.rel, c.ref); got != c.want {
			t.Errorf("scanTargetRef(%q, %q) = %q, want %q", c.rel, c.ref, got, c.want)
		}
	}
}
