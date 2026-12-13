package postmaster

import "testing"

// TestPublisherRelName pins the table name a table sync sends to the
// publisher: always schema-qualified, public included, and quoted only where
// quote_identifier would. M0149-0080d.
func TestPublisherRelName(t *testing.T) {
	for _, c := range []struct{ schema, name, want string }{
		{"public", "tab_full2", "public.tab_full2"},
		{"sch1", "T1", `sch1."T1"`},
		{"My Schema", `a"b`, `"My Schema"."a""b"`},
		{"public", "select", `public."select"`},
	} {
		if got := publisherRelName(c.schema, c.name); got != c.want {
			t.Errorf("publisherRelName(%q, %q) = %s, want %s", c.schema, c.name, got, c.want)
		}
	}
}
