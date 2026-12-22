package optimizer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestTargetListOrigins pins markTargetListOrigins (parse_target.c): a
// top-level SELECT's output column that is a plain reference to a relation
// column carries (relation OID, attnum) on the plan's output schema, sent as
// RowDescription's table OID / column number. Each want is PG 18.3's
// PQftable / PQftablecol, written as table.attnum (- for none).
// M0149-0001h1a40.
func TestTargetListOrigins(t *testing.T) {
	c := catalog.NewInMemory()
	t1, err := c.CreateTable(parser.ObjectName{Name: "o1"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "b", Type: catalog.Type{Name: "text"}, Ordinal: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := c.CreateTable(parser.ObjectName{Name: "o2"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "e", Type: catalog.Type{Name: "int4"}, Ordinal: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	name := map[uint32]string{t1.OID: "o1", t2.OID: "o2"}
	for _, tc := range []struct{ sql, want string }{
		{"select * from o1", "o1.1 o1.2"},
		{"select b, a, a+1, 'k' as k from o1", "o1.2 o1.1 - -"},
		{"select x.* from o1 x", "o1.1 o1.2"},
		{"select o1.a, o2.e from o1 join o2 on o1.a = o2.a", "o1.1 o2.2"},
		{"select * from o1 join o2 using (a)", "o1.1 o1.2 o2.2"},
		{"select * from o1 right join o2 using (a)", "o2.1 o1.2 o2.2"},
		{"select * from o1 full join o2 using (a)", "- o1.2 o2.2"},
		{"select q.a, q.z from (select a, b as z from o1) q", "o1.1 o1.2"},
		{"with c as (select b from o1) select b from c", "o1.2"},
		{"select a from o1 union select a from o2", "-"},
		{"select count(*), a from o1 group by a", "- o1.1"},
		{"select * from (values (1)) v(z)", "-"},
		{"select (select a from o1 limit 1)", "-"},
	} {
		stmts, err := parser.Parse(tc.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.sql, err)
		}
		node, err := Plan(stmts[0], c)
		if err != nil {
			t.Fatalf("plan %q: %v", tc.sql, err)
		}
		var got []string
		for _, sc := range node.Output() {
			if sc.Resjunk {
				continue
			}
			if sc.OrigTable == 0 {
				got = append(got, "-")
				continue
			}
			got = append(got, fmt.Sprintf("%s.%d", name[sc.OrigTable], sc.OrigCol))
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: got %s, want %s", tc.sql, g, tc.want)
		}
	}
}
