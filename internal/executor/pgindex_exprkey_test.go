package executor

import "testing"

// prettyIndexColumn: the 23505 DETAIL prints an expression key in
// pg_get_indexdef_columns' pretty form — create_index.out's
// `Key ((f1 || f2))=(ABCDEF)` and `Key (textcat(f1, f2))=(ABCDEF)`.
func TestPrettyIndexColumn(t *testing.T) {
	for in, want := range map[string]string{
		"((f1 || f2))":             "(f1 || f2)",
		"textcat(f1, f2)":          "textcat(f1, f2)",
		"lower(k)":                 "lower(k)",
		"a":                        "a",
		"((a + b) * (c + d))":      "((a + b) * (c + d))",
		"(((a + b) * c))":          "((a + b) * c)",
		"((a || ')'::text))":       "(a || ')'::text)",
		"((a)::text || (b)::text)": "((a)::text || (b)::text)",
	} {
		if got := prettyIndexColumn(in); got != want {
			t.Errorf("prettyIndexColumn(%q) = %q, want %q", in, got, want)
		}
	}
}
