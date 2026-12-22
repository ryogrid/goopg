package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// resolvedTarget resolves the only target of `SELECT <expr>` without folding.
func resolvedTarget(t *testing.T, cat catalog.Catalog, expr string) Expr {
	t.Helper()
	stmts, err := parser.Parse("SELECT " + expr)
	if err != nil {
		t.Fatalf("parse %s: %v", expr, err)
	}
	e, err := resolveExpr(stmts[0].(*parser.SelectStmt).Targets[0].Expr, &resolveContext{cat: cat})
	if err != nil {
		t.Fatalf("resolve %s: %v", expr, err)
	}
	return e
}

// constType is the recorded type of a string or NULL constant or a parameter.
func constType(t *testing.T, e Expr) string {
	t.Helper()
	var ty catalog.Type
	switch x := e.(type) {
	case *StringConst:
		ty = x.Type
	case *NullConst:
		ty = x.Type
	case *ParamRef:
		ty = x.Type
	default:
		t.Fatalf("got %T, want a string or NULL constant or a parameter", e)
	}
	if ty.IsArray {
		return ty.Name + "[]"
	}
	return ty.Name
}

// TestConstantsKeepTheirType: a literal of the query is unknown, what an
// operator folds to has the operator's result type (evaluate_function's
// result_type), and a type nobody determined stays empty rather than unknown.
func TestConstantsKeepTheirType(t *testing.T) {
	cat := catalog.NewInMemory()
	for _, c := range []struct{ expr, want string }{
		{`'ab'`, "unknown"},
		{`NULL`, "unknown"},
		{`$1`, "unknown"},
		{`B'101'`, "bit"},
		{`'ab' || ' '`, "text"},
		{`'a' || 'b' || 'c'`, "text"},
		{`'a' || NULL`, "text"},
		{`NULL || 'a'`, "text"},
		{`1 = NULL`, "bool"},
		{`NOT NULL`, "bool"},
		{`1 + NULL`, ""},
		{`CASE WHEN false THEN 1::int8 END`, "int8"},
	} {
		if got := constType(t, FoldConstants(resolvedTarget(t, cat, c.expr))); got != c.want {
			t.Errorf("%s: type %q, want %q", c.expr, got, c.want)
		}
	}
}

// TestTextConstantsStillFold: the text type must not stop a chain or a
// comparison from folding.
func TestTextConstantsStillFold(t *testing.T) {
	e := FoldConstants(resolvedTarget(t, catalog.NewInMemory(), `'a' || 'b' || 'c' = 'abc'`))
	if b, ok := e.(*BooleanConst); !ok || !b.Value {
		t.Fatalf("got %#v, want TRUE", e)
	}
}

// TestInListTextsTakeTheListType: two or more items without Vars are compared
// in one common type, so beside a character operand a folded text item is a
// literal again; an array or a lone item keeps text.
func TestInListTextsTakeTheListType(t *testing.T) {
	for _, c := range []struct{ expr, want string }{
		{`'x'::bpchar IN ('a'||' ', 'b'||' ')`, "unknown"},
		{`$1 IN ('a'||' ', 'b'||' ')`, "text"},
		{`1 IN ('1'||'2', '3'||'4')`, "text"}, // PostgreSQL: no such operator
		{`$1 = ANY (ARRAY['a'||' ', 'b'||' '])`, "text"},
	} {
		in, ok := FoldConstants(resolvedTarget(t, catalog.NewInMemory(), c.expr)).(*InExpr)
		if !ok {
			t.Fatalf("%s: not an InExpr", c.expr)
		}
		if got := constType(t, in.List[0]); got != c.want {
			t.Errorf("%s: item type %q, want %q", c.expr, got, c.want)
		}
	}
}

// TestParamRefRecordsDeclaredType: a declared parameter carries its type, an
// undeclared one is unknown.
func TestParamRefRecordsDeclaredType(t *testing.T) {
	cat := catalog.WithSearchPath(catalog.NewInMemory(), nil)
	cat.ParamTypes = []catalog.Type{{Name: "bpchar"}, {}, {Name: "int4", IsArray: true}}
	for expr, want := range map[string]string{`$1`: "bpchar", `$2`: "unknown", `$3`: "int4[]", `$4`: "unknown"} {
		if got := constType(t, resolvedTarget(t, cat, expr)); got != want {
			t.Errorf("%s: type %q, want %q", expr, got, want)
		}
	}
}
