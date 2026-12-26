package parser

import (
	"fmt"
	"strings"
	"testing"
)

func TestNameRefs(t *testing.T) {
	for _, c := range []struct{ sql, want string }{
		{`select * from t`, `r t`},
		{`select t.a, s.f(b) from s.t, only u where g() = h(1)`, `r s.t|r u|f s.f|f g|f h`},
		{`with t as (select 1 from t) select * from t, s.t`, `r t|r s.t`},
		{`with recursive t as (select 1 from t) select * from t`, ``},
		{`with a as (select 1), b as (select * from a, c) select * from b where exists (select 1 from a, d)`, `r c|r d`},
		{`select (with x as (select 1) select * from x) from x`, `r x`},
		{`select 1 from t union (with t as (select 1) select * from t) union select 1 from t`, `r t|r t`},
		{`select * from gen(f(1)) g, s.gen2(2)`, `t gen|t s.gen2|f f`},
		{`select nextval('q'), 's.t'::regclass, 'x'::regtype`, `f nextval|c q|c s.t`},
		{`select * from "S x"."T""y" /* c */ , a . b`, `r "S x"."T""y"|r a . b`},
	} {
		stmts, err := Parse(c.sql)
		if err != nil {
			t.Fatal(err)
		}
		count := map[string]int{}
		for _, w := range strings.Split(c.want, "|") {
			count[w]++
		}
		for _, r := range NameRefs(stmts[0]) {
			text := r.Name
			if r.Kind != RegclassRef {
				start, end, ok := NameSpan(c.sql, r.Pos)
				if !ok {
					t.Errorf("%s: no span at %d", c.sql, r.Pos)
				}
				text = c.sql[start:end]
			}
			count[fmt.Sprintf("%c %s", r.Kind, text)]--
		}
		delete(count, "")
		for k, n := range count {
			if n != 0 {
				t.Errorf("%s: %q is missing (> 0) or wrong: %d", c.sql, k, n)
			}
		}
	}
}
