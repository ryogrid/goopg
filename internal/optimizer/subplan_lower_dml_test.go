package optimizer

import (
	"testing"
)

// R3-5: correlated sublinks in UPDATE / DELETE / INSERT…SELECT WHERE
// clauses are lowered to param slots like their SELECT counterparts.
//
// Host discovery starts at Plan()'s root, and lowerSubPlanParams has
// always run for DML roots — but its walker had no *Update / *Delete /
// *Insert case, so a DML root fell through the type switch without ever
// descending into Child, where planUpdate hangs the WHERE. Those sublinks
// therefore kept full-outer-row cache keys and scoped clearing: correct,
// but with far weaker reuse than a projected param key.
//
// The fix is a host-discovery-local wrapper rather than new cases inside
// walkPlanExprs — see walkPlanExprsIncludingDML's comment for why the
// shared walker must not grow them (two of its callers mutate/harvest
// rather than detect, and DML is already reachable there via CTEDMLPrefix).

// TestLowerUpdateWhereExists pins that an UPDATE's correlated EXISTS gets
// param slots and its inner plan is rewritten to read them.
func TestLowerUpdateWhereExists(t *testing.T) {
	cat := threeTablesCatalog(t)
	node, err := Plan(parseOne(t, `update t1 set x = 0 where x = 7 or exists (select 1 from t2 where t2.y > t1.x)`), cat)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	ex := findExistsExprInDML(node)
	if ex == nil {
		t.Fatalf("no ExistsExpr survived in the UPDATE plan")
	}
	if len(ex.ParParam) != 1 {
		t.Fatalf("UPDATE WHERE EXISTS not lowered: ParParam = %v, want one slot", ex.ParParam)
	}
	if len(ex.Args) != 1 {
		t.Fatalf("expected one host-scope Arg, got %v", ex.Args)
	}
	if _, ok := ex.Args[0].(*ColumnRef); !ok {
		t.Fatalf("Arg[0] = %T, want *ColumnRef resolved in the DML target's scope", ex.Args[0])
	}
	outer, execParam := countRefsInPlan(t, ex.Plan)
	if outer != 0 {
		t.Fatalf("inner plan still has %d OuterColumnRef(s) after lowering", outer)
	}
	if execParam == 0 {
		t.Fatalf("inner plan has no ExecParamRef — the rewrite phase did not run")
	}
}

// TestLowerDeleteWhereIn pins the same for DELETE with a correlated IN.
func TestLowerDeleteWhereIn(t *testing.T) {
	cat := threeTablesCatalog(t)
	node, err := Plan(parseOne(t, `delete from t2 where t2.y = 7 or t2.y in (select t3.a from t3 where t3.b = t2.z)`), cat)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	in := findInExprInDML(node)
	if in == nil {
		t.Fatalf("no InExpr survived in the DELETE plan")
	}
	if len(in.ParParam) != 1 {
		t.Fatalf("DELETE WHERE IN not lowered: ParParam = %v, want one slot", in.ParParam)
	}
	outer, execParam := countRefsInPlan(t, in.Plan)
	if outer != 0 {
		t.Fatalf("inner plan still has %d OuterColumnRef(s) after lowering", outer)
	}
	if execParam == 0 {
		t.Fatalf("inner plan has no ExecParamRef — the rewrite phase did not run")
	}
}

// TestLowerInDataModifyingWith does it for the statements of a WITH list.
// An EXISTS with an equality would be hashed.
func TestLowerInDataModifyingWith(t *testing.T) {
	cat := threeTablesCatalog(t)
	for _, q := range []string{
		`with w as (update t1 set x = 0 where x = 7 or exists (select 1 from t2 where t2.y > t1.x) returning x) select * from w`,
		`with w as (delete from t1 where x = 7 or exists (select 1 from t2 where t2.y > t1.x)) select 1`,
		`with w as (insert into t1 select a from t3 where a = 7 or exists (select 1 from t2 where t2.y > t3.a)) select 1`,
	} {
		node, err := Plan(parseOne(t, q), cat)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if _, ok := node.(*CTEDMLPrefix); !ok {
			t.Fatalf("%s: plan root = %T, want *CTEDMLPrefix", q, node)
		}
		ex := findExistsExprInDML(node)
		if ex == nil {
			t.Fatalf("%s: no ExistsExpr in the plan", q)
		}
		if len(ex.ParParam) != 1 || len(ex.Args) != 1 {
			t.Errorf("%s: ParParam = %v, want one slot", q, ex.ParParam)
		}
	}
}

// TestWalkPlanExprsStillSkipsDML protects the callers that mutate
// (remapOuterRefsInSubplan) rather than merely detect: walkPlanExprs itself must NOT descend into a
// DML node's child, or those passes would newly see CTE-DML bodies.
func TestWalkPlanExprsStillSkipsDML(t *testing.T) {
	cat := threeTablesCatalog(t)
	node, err := Plan(parseOne(t, `update t1 set x = 0 where exists (select 1 from t2 where t2.y = t1.x)`), cat)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, ok := node.(*Update); !ok {
		t.Fatalf("plan root = %T, want *Update", node)
	}
	var shared int
	walkPlanExprs(node, func(Expr) { shared++ })
	if shared != 0 {
		t.Fatalf("walkPlanExprs descended into the UPDATE (%d exprs visited); the DML cases belong to "+
			"walkPlanExprsIncludingDML only", shared)
	}
	var viaWrapper int
	walkPlanExprsIncludingDML(node, func(Expr) { viaWrapper++ })
	if viaWrapper == 0 {
		t.Fatalf("walkPlanExprsIncludingDML visited nothing — host discovery would miss DML sublinks")
	}
}

// findExistsExprInDML / findInExprInDML mirror the SELECT-side helpers but
// use the DML-aware wrapper so they can see into an Update/Delete child.
func findExistsExprInDML(node Node) *ExistsExpr {
	var found *ExistsExpr
	walkPlanExprsIncludingDML(node, func(e Expr) {
		if x, ok := e.(*ExistsExpr); ok && found == nil {
			found = x
		}
	})
	return found
}

func findInExprInDML(node Node) *InExpr {
	var found *InExpr
	walkPlanExprsIncludingDML(node, func(e Expr) {
		if x, ok := e.(*InExpr); ok && found == nil {
			found = x
		}
	})
	return found
}
