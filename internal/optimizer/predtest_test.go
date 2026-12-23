package optimizer

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// TestPredicateProofs has the statements of PostgreSQL's test_predtest module
// with its answers: strong and weak implication, strong and weak refutation. Its
// function opaque_array, of a value that the planner cannot see, is a column here.
func TestPredicateProofs(t *testing.T) {
	savedEnv, savedEval := PruneEnv, EvalConstBool
	defer func() { PruneEnv, EvalConstBool = savedEnv, savedEval }()
	PruneEnv = func(*catalog.InMemory, PlannerSettings) partition.Env { return nil }
	EvalConstBool = func(_ partition.Env, e Expr) (bool, bool) { return compareIntegers(t, e) }
	im := catalog.NewInMemory()
	boolean, integer := catalog.Type{Name: "bool"}, catalog.Type{Name: "int4"}
	column := func(name string, typ catalog.Type, i int) catalog.Column {
		return catalog.Column{Name: name, Type: typ, Ordinal: i}
	}
	tables := map[string]*catalog.Table{
		"booleans": {Name: "booleans", Columns: []catalog.Column{column("x", boolean, 0), column("y", boolean, 1), column("z", boolean, 2), column("w", boolean, 3)}},
		"integers": {Name: "integers", Columns: []catalog.Column{column("x", integer, 0), column("y", integer, 1), column("z", catalog.Type{Name: "int4", IsArray: true}, 2)}},
		"v":        {Name: "v", Columns: []catalog.Column{column("x", catalog.Type{Name: "varchar"}, 0)}},
	}
	strict := &catalog.Routine{Name: "strictf", ArgTypes: []catalog.Type{boolean, boolean}, ReturnType: boolean, Strict: true, Volatile: "v"}
	if _, err := im.Routines().Create(strict, false); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile("testdata/predtest.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(file)), "\n") {
		query, want, _ := strings.Cut(line, " | ")
		stmts, err := parser.Parse(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		sel := stmts[0].(*parser.SelectStmt)
		tbl := tables[strings.Fields(query[strings.LastIndex(query, "from ")+5:])[0]]
		if tbl == nil {
			tbl = tables["v"]
		}
		var e [2]Expr
		for i, target := range sel.Targets {
			if e[i], err = ResolveExprOver(target.Expr, im, "", []*catalog.Table{tbl}, []string{""}); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		got := ""
		p := newProver(im, collatedColumn(tbl))
		predicate, clause := p.prepare(FoldConstants(e[0])), p.prepare(FoldConstants(e[1]))
		for _, proven := range []bool{p.implies(clause, predicate, false), p.implies(clause, predicate, true),
			p.refutes(clause, predicate, false), p.refutes(clause, predicate, true)} {
			got += string("ft"[map[bool]int{true: 1}[proven]])
		}
		if got != want {
			t.Errorf("%s\n\tgot %s want %s", query, got, want)
		}
	}
}

// compareIntegers stands in for the executor, which this package cannot import.
func compareIntegers(t *testing.T, e Expr) (value, ok bool) {
	c, isComparison := e.(*BinaryOp)
	if !isComparison {
		t.Fatalf("a constant condition %T", e)
	}
	l, lok := integerValue(c.Left)
	r, rok := integerValue(c.Right)
	if !lok || !rok {
		return false, false
	}
	switch c.Op {
	case parser.OpEq:
		return l == r, true
	case parser.OpNe:
		return l != r, true
	case parser.OpLt:
		return l < r, true
	case parser.OpLe:
		return l <= r, true
	case parser.OpGt:
		return l > r, true
	case parser.OpGe:
		return l >= r, true
	}
	t.Fatalf("operator %v", c.Op)
	return false, false
}

func integerValue(e Expr) (int64, bool) {
	switch x := e.(type) {
	case *IntegerConst:
		return x.Value, true
	case *CastExpr:
		return integerValue(x.Operand)
	}
	return 0, false
}
