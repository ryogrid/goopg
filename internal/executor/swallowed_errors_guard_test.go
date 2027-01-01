package executor

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// evalCallees are the functions whose error is an error of the user's statement:
// PostgreSQL reports it, so dropping it changes a result.
var evalCallees = regexp.MustCompile(`^(evalExpr\w*|evalFastExpr\w*|aggEvalList\w*|evalSortKeyValue\w*|evalGroup\w+|evalAggOrderByKeys|` +
	`evalReturning|evalPredicateSlot|evalPartitionKeyExpr|` +
	`computeStoredGenerated|fillMissingDefaults|partialIndexAdmits|tiesRowMatches|mergeClauseCondMatches|epqRecheckFilter|` +
	`coerceDatumToType|evalScalarSubquery|evalPLpgSQL\w+)$`)

// allowedSwallows lists the calls that may drop an error, by "file:function", with the reason.
var allowedSwallows = map[string]string{
	"fold_func.go:constOf":                        "a value without a literal stays an expression",
	"exprnode.go:foldConstant":                    "an expression that fails is not folded and fails when it runs",
	"index_early_qual.go:rejects":                 "the Filter above evaluates the condition again and reports it",
	"operators_explain.go:explicitCastText":       "text of a constant in EXPLAIN; the statement reports it",
	"explain_targets.go:regclassText":             "text of a constant in EXPLAIN; the call reports it",
	"operators.go:evalSortKeyValueSlot":           "the whole key is evaluated next and reports it",
	"operators_lockrows.go:pgClassFilterOID":      "recognizes a shape; the filter itself reports it",
	"operators_storage.go:pgClassDeleteTargetOID": "recognizes a shape; the filter itself reports it",
	"partition_prune.go:evalConstBool":            "a condition that fails proves nothing and fails when it runs",
	"pgindex_exprkey.go:expressionKeyDetail":      "text of an error that is being reported",
	"operators_storage.go:extractGinSearchKeys":   "the filter reports it; the whole relation is locked",
	"series_estimate.go:estimateSeriesRows":       "estimate",
	"jit_compile.go:cast":                         "no kernel then; the ordinary code raises it when a tuple gets there",
	"jit_compile.go:loadJitParams":                "the operator does without the kernel; its qual fails when it runs",
}

// TestEvaluationErrorsAreNotSwallowed fails when the error of an expression
// evaluation is assigned to _, or when the branch that handles it does not
// mention it.
func TestEvaluationErrorsAreNotSwallowed(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var bad []string
	used := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := e.Name() + ":" + fd.Name.Name
			for _, s := range swallowedIn(fd.Body) {
				if _, ok := allowedSwallows[key]; ok {
					used[key] = true
					continue
				}
				bad = append(bad, fmt.Sprintf("%s (%s): %s", fset.Position(s.pos), fd.Name.Name, s.what))
			}
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Error(b)
	}
	for k := range allowedSwallows {
		if !used[k] {
			t.Errorf("allowedSwallows[%q] matches nothing any more", k)
		}
	}
}

type swallow struct {
	pos  token.Pos
	what string
}

func swallowedIn(body *ast.BlockStmt) []swallow {
	var out []swallow
	// check judges an assignment by the statements that follow it.
	check := func(as *ast.AssignStmt, rest []ast.Stmt, guard *ast.IfStmt) {
		callee := evalCallee(as)
		if callee == "" {
			return
		}
		id, ok := as.Lhs[len(as.Lhs)-1].(*ast.Ident)
		if !ok {
			return
		}
		if id.Name == "_" {
			out = append(out, swallow{as.Pos(), "error of " + callee + " assigned to _"})
			return
		}
		if guard == nil {
			for _, s := range rest {
				if !mentions(s, id.Name) {
					continue
				}
				if g, ok := s.(*ast.IfStmt); ok && (g.Init == nil || !mentions(g.Init, id.Name)) && mentions(g.Cond, id.Name) {
					guard = g
					rest = rest[1:]
				}
				break
			}
			if guard == nil {
				return // returned or passed on
			}
		}
		if b, ok := guard.Cond.(*ast.BinaryExpr); ok && b.Op == token.EQL {
			for _, s := range rest { // if err == nil { return }; report(err)
				if s != ast.Stmt(guard) && mentions(s, id.Name) {
					return
				}
			}
		}
		if mentions(guard.Body, id.Name) || (guard.Else != nil && mentions(guard.Else, id.Name)) {
			return
		}
		out = append(out, swallow{as.Pos(), "error of " + callee + " only tested, not reported"})
	}
	list := func(stmts []ast.Stmt) {
		for i, s := range stmts {
			switch s := s.(type) {
			case *ast.AssignStmt:
				check(s, stmts[i+1:], nil)
			case *ast.IfStmt:
				for g := s; g != nil; {
					if as, ok := g.Init.(*ast.AssignStmt); ok {
						check(as, nil, g)
					}
					next, _ := g.Else.(*ast.IfStmt)
					g = next
				}
			case *ast.ExprStmt:
				if c, ok := s.X.(*ast.CallExpr); ok && evalCallees.MatchString(calleeName(c)) {
					out = append(out, swallow{s.Pos(), "result of " + calleeName(c) + " ignored"})
				}
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BlockStmt:
			list(n.List)
		case *ast.CaseClause:
			list(n.Body)
		case *ast.CommClause:
			list(n.Body)
		}
		return true
	})
	return out
}

func evalCallee(as *ast.AssignStmt) string {
	if len(as.Rhs) != 1 {
		return ""
	}
	c, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok || !evalCallees.MatchString(calleeName(c)) {
		return ""
	}
	return calleeName(c)
}

func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func mentions(n ast.Node, name string) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}
