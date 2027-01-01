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
// M0149-0001h1a40; RETURNING lists M0150-0126.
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
		// NATURAL merges the common columns as USING does: the bare a is the
		// merged column, not ambiguous (M0150-0125).
		{"select a, o2.a from o1 natural join o2", "o1.1 o2.1"},
		{"select * from o1 natural join o2", "o1.1 o1.2 o2.2"},
		{"select a from o1 natural right join o2", "o2.1"},
		{"select a from o1 natural full join o2", "-"},
		{"with c as (select b from o1) select b from c", "o1.2"},
		{"select a from o1 union select a from o2", "-"},
		{"select count(*), a from o1 group by a", "- o1.1"},
		{"select * from (values (1)) v(z)", "-"},
		{"select (select a from o1 limit 1)", "-"},
		// A whole-row reference: the relation, attnum 0.
		{"select o1 from o1", "o1.0"},
		{"select x from o1 x", "o1.0"},
		// RETURNING lists (transformReturningList; M0150-0126): the target
		// under its alias and OLD / NEW, then UPDATE FROM / DELETE USING
		// items; MERGE's source expands before the target.
		{"insert into o1 values (1, 'x') returning a, b", "o1.1 o1.2"},
		{"insert into o1 values (1, 'x') returning b, a+1, o1.a, 5", "o1.2 - o1.1 -"},
		{"insert into o1 as z values (1, 'x') returning z.a, z", "o1.1 o1.0"},
		{"insert into o1 values (1, 'x') returning old.a, new.*", "o1.1 o1.1 o1.2"},
		{"update o1 set b = 'y' returning with (old as p, new as q) p.b, q.b", "o1.2 o1.2"},
		{"update o1 set b = 'y' from o2 where o1.a = o2.a returning *", "o1.1 o1.2 o2.1 o2.2"},
		{"delete from o1 using o2 where o1.a = o2.a returning o2.e, b", "o2.2 o1.2"},
		{"merge into o1 using o2 s on o1.a = s.a when matched then update set b = 'm' returning *", "o2.1 o2.2 o1.1 o1.2"},
		{"merge into o1 using o2 s on o1.a = s.a when matched then delete returning merge_action(), o1.a, s.e", "- o1.1 o2.2"},
		{"with w as (insert into o1 values (2, 'w') returning b, a) select * from w", "o1.2 o1.1"},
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

// TestDomainArrayWireTypeAndSubscriptTypes pins the result types of array
// columns that printtup reports differently from their base:
//   - a plain reference to a `d[]` column of a domain d is sent as the
//     domain's array type (only a domain is replaced by its base), carried on
//     SchemaColumn.WireTypeOID through derived tables and joins;
//   - one element of a varchar(3)[] keeps the (3), and a slice keeps the
//     array type (SubscriptingRef's reftypmod / refrestype).
//
// Each expectation is PG 18.3's \gdesc. M0149-0001h1a41.
func TestDomainArrayWireTypeAndSubscriptTypes(t *testing.T) {
	c := catalog.NewInMemory()
	d, err := c.RegisterDomain("wd", catalog.Type{Name: "int4"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateTable(parser.ObjectName{Name: "dt"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0, DeclaredTypeName: "wd"},
		{Name: "c", Type: catalog.Type{Name: "int4", IsArray: true}, Ordinal: 1, DeclaredTypeName: "wd"},
		{Name: "f", Type: catalog.Type{Name: "varchar", Args: []int64{3}, IsArray: true}, Ordinal: 2},
	}); err != nil {
		t.Fatal(err)
	}
	plan := func(sql string) Schema {
		stmts, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		node, err := Plan(stmts[0], c)
		if err != nil {
			t.Fatalf("plan %q: %v", sql, err)
		}
		return node.Output()
	}
	for _, tc := range []struct {
		sql  string
		want []uint32
	}{
		{"select a, c, f from dt", []uint32{0, d.ArrayOID, 0}},
		{"select s.c from (select c from dt) s", []uint32{d.ArrayOID}},
		{"select x.c, y.c from dt x join dt y using (a)", []uint32{d.ArrayOID, d.ArrayOID}},
		{"select c[1] from dt", []uint32{0}},
	} {
		var got []uint32
		for _, sc := range plan(tc.sql) {
			got = append(got, sc.WireTypeOID)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s: WireTypeOID %v, want %v", tc.sql, got, tc.want)
		}
	}
	out := plan("select f[1], f[1:1] from dt")
	if ty := out[0].Type; ty.Name != "varchar" || ty.IsArray || fmt.Sprint(ty.Args) != "[3]" {
		t.Errorf("f[1]: type %+v, want varchar(3)", ty)
	}
	if ty := out[1].Type; ty.Name != "varchar" || !ty.IsArray || fmt.Sprint(ty.Args) != "[3]" {
		t.Errorf("f[1:1]: type %+v, want varchar(3)[]", ty)
	}
}

// TestWholeRowWireType pins the RowDescription type of a whole-row
// reference: a FROM-clause table's (or view's) rowtype, not record, while a
// subquery's or CTE's whole row stays record and a same-named column wins
// over the relation (transformColumnRef). Each expectation is PG 18.3's
// \gdesc. M0149-0001h1a41.
func TestWholeRowWireType(t *testing.T) {
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "wr"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "b", Type: catalog.Type{Name: "text"}, Ordinal: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tbl.RowTypeOID == 0 {
		t.Skip("catalog assigns no rowtype OID")
	}
	rt := tbl.RowTypeOID
	for _, tc := range []struct {
		sql  string
		want []uint32
	}{
		{"select wr from wr", []uint32{rt}},
		{"select x, x.a from wr x", []uint32{rt, 0}},
		{"select x from wr x join wr y using (a)", []uint32{rt}},
		{"select s from (select a from wr) s", []uint32{0}},
		{"with q as (select a from wr) select q from q", []uint32{0}},
		{"select a from wr a", []uint32{0}},
	} {
		stmts, err := parser.Parse(tc.sql)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.sql, err)
		}
		node, err := Plan(stmts[0], c)
		if err != nil {
			t.Fatalf("plan %q: %v", tc.sql, err)
		}
		var got []uint32
		for _, sc := range node.Output() {
			if !sc.Resjunk {
				got = append(got, sc.WireTypeOID)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s: WireTypeOID %v, want %v", tc.sql, got, tc.want)
		}
	}
}

// TestArrayAndNullifTypmods pins two result typmods: an ARRAY constructor
// keeps its elements' common typmod, and NULLIF has its first argument's
// type and typmod as coerced to the `=` operator's input (varchar → text,
// whose texteq relabels it). Each expectation is PG 18.3's \gdesc.
// M0149-0001h1a41.
func TestArrayAndNullifTypmods(t *testing.T) {
	c := catalog.NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "tm"}, []catalog.Column{
		{Name: "v5", Type: catalog.Type{Name: "varchar", Args: []int64{5}}, Ordinal: 0},
		{Name: "v7", Type: catalog.Type{Name: "varchar", Args: []int64{7}}, Ordinal: 1},
		{Name: "n", Type: catalog.Type{Name: "numeric", Args: []int64{10, 2}}, Ordinal: 2},
	}); err != nil {
		t.Fatal(err)
	}
	stmts, err := parser.Parse("select array[v5], array[v5, v7], array[n], nullif(v5, v5), nullif(n, n) from tm")
	if err != nil {
		t.Fatal(err)
	}
	node, err := Plan(stmts[0], c)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, sc := range node.Output() {
		got = append(got, fmt.Sprintf("%s%v", sc.Type.Name, sc.Type.Args))
	}
	want := "[varchar[][5] varchar[][] numeric[][10 2] text[] numeric[10 2]]"
	if fmt.Sprint(got) != want {
		t.Errorf("types %v, want %s", got, want)
	}
}
