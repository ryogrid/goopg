package parser

import (
	"errors"
	"strings"
	"testing"
)

func TestTreeDepthLimit(t *testing.T) {
	for _, c := range []struct{ name, sql, code string }{
		{"operators", "select a" + strings.Repeat(" + 1", maxTreeDepth+1) + " from t", "54001"},
		{"below", "select a" + strings.Repeat(" + 1", maxTreeDepth-10) + " from t", ""},
		{"in a list", "select 1, 2, (3), a" + strings.Repeat("::int", maxTreeDepth+1) + ", 4 from t", "54001"},
		{"parentheses", "select " + strings.Repeat("(", 20000) + "1" + strings.Repeat(")", 20000), "42601"},
		{"or", "select 1 from t where a = 1" + strings.Repeat(" or a = 1", 50000), ""},
		{"in", "select 1 from t where a in (1" + strings.Repeat(", 1", 50000) + ")", ""},
		{"union", "select 1" + strings.Repeat(" union all select 1", 7000), ""},
		{"deep term of a chain", "select 1 from t where a = 1" + strings.Repeat(" or a = 1", 1000) + " or a" + strings.Repeat(" + 1", maxTreeDepth) + " = 1", "54001"},
	} {
		_, err := Parse(c.sql)
		code := ""
		var se *SyntaxError
		if errors.As(err, &se) {
			if code = se.Code; code == "" {
				code = "42601"
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if code != c.code {
			t.Errorf("%s: %q, want %q (%.80v)", c.name, code, c.code, err)
		}
	}
}

// The balanced tree of a long chain has its terms in their order.
func TestLongChainOrder(t *testing.T) {
	var b strings.Builder
	b.WriteString("select 1 from t where a = 0")
	for i := range 2000 {
		b.WriteString(" and a = " + string(rune('0'+i%10)))
	}
	stmts, err := Parse(b.String())
	if err != nil {
		t.Fatal(err)
	}
	terms := chainOperands(stmts[0].(*SelectStmt).Where.(*BinaryOp))
	if len(terms) != 2001 {
		t.Fatalf("%d terms", len(terms))
	}
	for i, e := range terms[1:] {
		if got := e.(*BinaryOp).Right.(*IntegerConst).Value; int(got) != i%10 {
			t.Fatalf("term %d: %v", i, got)
		}
	}
}

func TestTreeDepthBound(t *testing.T) {
	for sql, want := range map[string]int{
		"select a, b, c, d":           2, // select a
		"select f(1, 2, g(3 + 4)), 5": 0,
		"select a + 1 + 1 + 1":        6,
	} {
		toks, err := lexInto(nil, sql)
		if err != nil {
			t.Fatal(err)
		}
		if got := treeDepthBound(toks); got < want || got > len(toks) {
			t.Errorf("%s: %d, want %d to %d", sql, got, want, len(toks))
		}
	}
}
