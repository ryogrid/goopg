package executor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// The planner refuses a call of an unknown function, so it must know every name
// that evalFuncCall dispatches.
func TestPlannerKnowsDispatchedNames(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "expr.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "evalFuncCall" {
			continue
		}
		for _, stmt := range fn.Body.List {
			sw, ok := stmt.(*ast.SwitchStmt)
			if !ok {
				continue
			}
			for _, c := range sw.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					lit, ok := e.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					name, _ := strconv.Unquote(lit.Value)
					n++
					switch name {
					case "enum_range_bounds", "pg_get_ruledef_ext", "pg_aggregate_is_visible":
						continue // C functions that have another name in pg_proc, or none
					}
					if !optimizer.DispatchesByName(name) {
						t.Errorf("%s is neither in syscat.tsv nor in unlistedFuncNames", name)
					}
				}
			}
		}
	}
	if n < 400 {
		t.Errorf("found only %d names", n)
	}
}
