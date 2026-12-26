package parser

import (
	"fmt"
	"slices"
	"testing"
)

func TestSchemaRefs(t *testing.T) {
	for _, c := range []struct {
		sql  string
		refs []string // position, 0 for none, and name
	}{
		{"select a.t.x, 1 from b.t where c.f(1) = 'x'::d.ty", []string{"21 b.t", "31 c.f", "45 d.ty"}},
		{"select nextval('a.s'), 'b.t'::regclass, '\"C.c\".f(int)'::regprocedure, 'd.x'", []string{"15 a.s", "23 b.t", "40 C.c.f"}},
		{"select * from a.f() where x operator(b.+) 1", []string{"14 a.", "28 b.+"}},
		{"with w as (insert into a.t select * from b.t returning *) select (select 1 from c.t) from w", []string{"23 a.t", "41 b.t", "80 c.t"}},
		{"create table a.t (x b.ty, like c.t)", []string{"20 b.ty", "31 c.t"}},
		{"create view a.v as select * from b.t", []string{"33 b.t"}},
		{"drop table a.t", []string{"0 a.t"}},
		{"select * from t", nil},
	} {
		stmts, err := Parse(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		var got []string
		for _, r := range SchemaRefs(stmts[0]) {
			got = append(got, fmt.Sprintf("%d %s.%s", r.Pos(), r.Schema, r.Name))
		}
		slices.Sort(got)
		got = slices.Compact(got) // FROM is in the tree twice
		slices.Sort(c.refs)
		if !slices.Equal(got, c.refs) {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.refs)
		}
	}
}

func TestBareNames(t *testing.T) {
	stmts, err := Parse("select f(x), 'a'::ty, b.g(1) from srf() where exists (select from t)")
	if err != nil {
		t.Fatal(err)
	}
	got := BareNames(stmts[0])
	for _, n := range []string{"f", "ty", "srf", "t"} {
		if !got[n] {
			t.Errorf("%s is missing in %v", n, got)
		}
	}
	if got["g"] || got["x"] {
		t.Errorf("too many names: %v", got)
	}
}
