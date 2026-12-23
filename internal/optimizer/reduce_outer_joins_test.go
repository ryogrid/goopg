package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// reduceAll reduces the items in place.
func reduceAll(from []parser.FromExpr, where parser.Expr, cat catalog.Catalog) {
	for i := range from {
		from[i], _ = reduceOuterJoins(from[i], where, cat)
	}
}

// TestReduceOuterJoins is the M0128-P4.1 strict-qual demotion matrix. Each case
// verifies that outer joins are demoted to inner only when a strict qual above
// them constrains the nullable side.

func TestReduceOuterJoinsLeftDemotion(t *testing.T) {
	// a LEFT JOIN b WHERE b.x = 5 → the LEFT JOIN becomes INNER.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with strict WHERE on nullable side: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsLeftNoDemotionPreservedSide(t *testing.T) {
	// a LEFT JOIN b WHERE a.x = 5 → no demotion (strict qual on preserved side).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "a", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with strict WHERE on preserved side: got %v, want JoinLeft (no demotion)", got)
	}
}

func TestReduceOuterJoinsLeftNoWhere(t *testing.T) {
	// a LEFT JOIN b with no WHERE → no demotion.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}

	reduceAll(from, nil, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with no WHERE: got %v, want JoinLeft", got)
	}
}

func TestReduceOuterJoinsRightDemotion(t *testing.T) {
	// a RIGHT JOIN b WHERE a.x = 5 → RIGHT flipped to LEFT, then LEFT→INNER
	// (strict qual constrains the nullable side after flip).
	// S9.4: RIGHT(A,B) → LEFT(B,A); then LEFT→INNER because A is in
	// accumulatedNN (WHERE a.x = 5 constrains the nullable side).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "a", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("RIGHT JOIN with strict WHERE on nullable (left) side: got %v, want JoinInner", got)
	}
	// The sides stay as written.
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("expected Base 'a', got %q", got)
	}
}

func TestReduceOuterJoinsRightNoDemotion(t *testing.T) {
	// a RIGHT JOIN b WHERE b.x = 5 → RIGHT flipped to LEFT, no further demotion
	// (strict qual is on the preserved side after flip).
	// S9.4: RIGHT(A,B) → LEFT(B,A); LEFT→INNER doesn't fire because A (the
	// nullable side after flip) is NOT in accumulatedNN — only B is.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	// B is preserved and constrained (b.x = 5), which demotes nothing. The sides
	// stay as written.
	if got := from[0].Joins[0].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN with strict WHERE on preserved side: got %v, want JoinRight", got)
	}
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("expected Base 'a', got %q", got)
	}
}

func TestReduceOuterJoinsFullDemotionBothSides(t *testing.T) {
	// a FULL JOIN b WHERE a.x = 5 AND b.y = 10 → FULL becomes INNER.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpAnd,
		Left: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "a", Column: "x"},
			Right: &parser.IntegerConst{Value: 5},
		},
		Right: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "b", Column: "y"},
			Right: &parser.IntegerConst{Value: 10},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("FULL JOIN with strict WHERE on both sides: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsFullDemotionOneSide(t *testing.T) {
	// a FULL JOIN b WHERE b.y = 10 → FULL→RIGHT→LEFT flip.
	// PG prepjointree.c:3334-3340 (FULL→RIGHT when only right constrained)
	// + 3366-3376 (RIGHT→LEFT flip).
	// Result: FULL(A,B) → RIGHT(A,B) → LEFT(B,A).
	// B is preserved (and constrained by WHERE), A is nullable.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "y"},
		Right: &parser.IntegerConst{Value: 10},
	}

	reduceAll(from, where, nil)

	// With the sides as written that is a RIGHT JOIN b.
	if got := from[0].Joins[0].Type; got != parser.JoinRight {
		t.Errorf("FULL JOIN with strict WHERE on right side only: got %v, want JoinRight", got)
	}
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("expected Base 'a', got %q", got)
	}
	if got := from[0].Joins[0].Right.Name; got != "b" {
		t.Errorf("expected Right 'b', got %q", got)
	}
}

func TestReduceOuterJoinsIsNotNull(t *testing.T) {
	// a LEFT JOIN b WHERE b.x IS NOT NULL → demote to INNER.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "x"},
		Negated: true, // IS NOT NULL
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with IS NOT NULL on nullable side: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsIsNullNoDemotion(t *testing.T) {
	// a LEFT JOIN b WHERE b.x IS NULL → NO demotion.
	// IS NULL does not force the column to be non-null.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "x"},
		Negated: false, // IS NULL
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with IS NULL on nullable side: got %v, want JoinLeft (no demotion)", got)
	}
}

func TestReduceOuterJoinsOrNoDemotion(t *testing.T) {
	// a LEFT JOIN b WHERE b.x = 5 OR c.y = 10 → no demotion.
	// OR is too complex — conservative, no false demotion.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpOr,
		Left: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "b", Column: "x"},
			Right: &parser.IntegerConst{Value: 5},
		},
		Right: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "c", Column: "y"},
			Right: &parser.IntegerConst{Value: 10},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with OR in WHERE: got %v, want JoinLeft (no demotion)", got)
	}
}

func TestReduceOuterJoinsMultiJoinChain(t *testing.T) {
	// a LEFT JOIN b LEFT JOIN c WHERE c.x = 5
	// → only the second (outermost) join demotes.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "c"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "c", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("multi-join: first LEFT JOIN with no constraint: got %v, want JoinLeft", got)
	}
	if got := from[0].Joins[1].Type; got != parser.JoinInner {
		t.Errorf("multi-join: second LEFT JOIN with constraint on nullable side: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsLikeNoDemotion(t *testing.T) {
	// a LEFT JOIN b WHERE b.x LIKE 'foo' → no demotion (LIKE is not strict).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpLike,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.StringConst{Value: "foo"},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with LIKE in WHERE: got %v, want JoinLeft (no demotion)", got)
	}
}

func TestReduceOuterJoinsAliasDemotion(t *testing.T) {
	// a LEFT JOIN b AS b2 WHERE b2.x = 5 → demote using alias.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b", Alias: "b2"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b2", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with alias qual on nullable side: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsNeOperator(t *testing.T) {
	// a LEFT JOIN b WHERE b.x <> 5 → demote (<> is strict).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpNe,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with <> on nullable side: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsEmptyFromExprs(t *testing.T) {
	// Empty FromExprs: should not panic.
	reduceAll(nil, &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "x", Column: "y"},
		Right: &parser.IntegerConst{Value: 1},
	}, nil)
}

func TestReduceOuterJoinsInnerUnaffected(t *testing.T) {
	// a INNER JOIN b WHERE b.x = 5 → no change (already inner).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("INNER JOIN should stay INNER: got %v", got)
	}
}

// ---- M0129-S9.2: ON-clause propagation tests ----

func TestReduceOuterJoinsInnerOnPropagatesToRightDemotion(t *testing.T) {
	// a INNER JOIN b ON a.x = b.y RIGHT JOIN c, no WHERE.
	//
	// CORRECTED R27/2 (K29). This test used to assert the RIGHT join demotes
	// to INNER, reasoning that the inner ON's strict quals put {a, b} in the
	// accumulated nonnullable set and the RIGHT join's nullable side is
	// {a, b}. That reasoning is wrong, and the assertion described a
	// row-dropping bug: the RIGHT join null-extends {a, b} AFTER the inner
	// join produced them, so the inner ON is never evaluated on the
	// null-extended rows and cannot make those rels non-nullable here.
	//
	// VERIFIED AGAINST THE ORACLE, not argued: PG 18.3 on
	//   select * from ra join rb on ra.x = rb.y right join rc on rb.z = rc.id
	// emits `Merge LEFT Join` (RIGHT normalised to LEFT, still OUTER) and
	// returns BOTH rows — the matched one and the null-extended one. It does
	// not demote. goopg demoting here returned 0 rows where 1 was correct on
	// the executor's own `WHERE rj_a.id IS NULL` fixture.
	//
	// PG's rule (`reduce_outer_joins_pass2`) is that only quals from ABOVE a
	// join constrain it. So the RIGHT arm is now judged against `upperNN`.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinRight, Right: parser.RangeVar{Name: "c"},
			},
		},
	}}

	reduceAll(from, nil, nil) // no WHERE

	if got := from[0].Joins[1].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN after INNER JOIN with strict ON (no WHERE): got %v, want JoinRight "+
			"(unchanged — an inner ON below cannot constrain a join that null-extends its result; "+
			"PG emits Merge Left Join here and keeps the null-extended row)", got)
	}
}

func TestReduceOuterJoinsInnerOnPropagatesToLeftCheck(t *testing.T) {
	// a INNER JOIN b ON a.x = b.y LEFT JOIN c ON b.z = c.w
	// WHERE empty.
	// → INNER ON: localNN = {a, b} → accumulatedNN = {a, b}
	// → LEFT JOIN: check "c" (nullable side) against {a, b} → NO match
	// → stays LEFT (propagation should not cause false demotion).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "z"},
					Right: &parser.ColumnRef{Table: "c", Column: "w"},
				},
			},
		},
	}}

	reduceAll(from, nil, nil)

	// c is the nullable side; it is NOT in accumulatedNN ({a, b}).
	if got := from[0].Joins[1].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with nullable side not in accumulatedNN: got %v, want JoinLeft", got)
	}
}

func TestReduceOuterJoinsLeftOnDoesNotSelfDemote(t *testing.T) {
	// a LEFT JOIN b ON b.x = 5
	// The ON clause b.x = 5 is strict, but b can still be null-extended
	// for non-matching rows → no self-demotion by local ON clause.
	// PG reduce_outer_joins_pass2 uses only upper nonnullable_rels for
	// demotion, never the local ON clause's own findings.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "x"},
					Right: &parser.IntegerConst{Value: 5},
				},
			},
		},
	}}

	reduceAll(from, nil, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with strict ON referencing only nullable side: got %v, want JoinLeft (no self-demotion)", got)
	}
}

func TestReduceOuterJoinsMultiInnerOnChain(t *testing.T) {
	// a INNER JOIN b ON a.x = b.y INNER JOIN c ON b.z = c.w RIGHT JOIN d
	// → accumulatedNN after first INNER: {a, b}
	// → accumulatedNN after second INNER: {a, b, c} (merged from second ON)
	// → RIGHT JOIN: nullable left side = {a, b, c}, accumulatedNN overlap → demote!
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "z"},
					Right: &parser.ColumnRef{Table: "c", Column: "w"},
				},
			},
			{
				Type: parser.JoinRight, Right: parser.RangeVar{Name: "d"},
			},
		},
	}}

	reduceAll(from, nil, nil)

	if got := from[0].Joins[2].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN after two INNER joins with strict ONs (no WHERE): got %v, want JoinRight "+
			"(unchanged — R27/2/K29: inner ONs below cannot constrain a join that null-extends "+
			"their result; PG keeps the outer join here)", got)
	}
}

func TestReduceOuterJoinsWhereCombinedWithInnerOnPropagation(t *testing.T) {
	// a INNER JOIN b ON a.x = b.y LEFT JOIN c ON b.z = c.w WHERE c.v = 5
	// → upperNN from WHERE = {c}
	// → INNER ON: localNN = {a, b} → accumulatedNN = {a, b, c}
	// → LEFT JOIN: check "c" against accumulatedNN → "c" IS in accumulatedNN
	// → demote LEFT to INNER.
	// This is a regression guard that WHERE + ON interplay correctly.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "z"},
					Right: &parser.ColumnRef{Table: "c", Column: "w"},
				},
			},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "c", Column: "v"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[1].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with WHERE on nullable side + INNER ON propagation: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsLeftOnDoesNotPropagate(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y RIGHT JOIN c
	// → LEFT ON: localNN = {a, b} but LEFT propagation → does NOT merge
	// → accumulatedNN stays empty
	// → RIGHT JOIN: nullable side = {a, b}, accumulatedNN = {} → no demotion.
	// This is the key guard: LEFT JOIN's ON findings don't leak to subsequent
	// joins because b can be null-extended.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinRight, Right: parser.RangeVar{Name: "c"},
			},
		},
	}}

	reduceAll(from, nil, nil)

	if got := from[0].Joins[1].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN after LEFT JOIN with strict ON (no WHERE): got %v, want JoinRight (LEFT ON does not propagate)", got)
	}
}

func TestReduceOuterJoinsFullJoinResetsAccumulated(t *testing.T) {
	// a INNER JOIN b ON a.x = b.y FULL JOIN c RIGHT JOIN d
	// S9.4 + S9.2: goopg's flat-chain model propagates INNER→ON nonnullable
	// findings through the chain. PG's top-down tree would keep both outer
	// joins, but goopg's left-to-right chain demotes both.
	//
	// → INNER ON a.x = b.y: localNN = {a,b} → merge into accumulatedNN = {a,b}
	// → FULL JOIN: leftNames={a,b}, rightName=c
	//     leftConstrained (anyNameIn({a,b}, {a,b})) = true → FULL→LEFT
	//     LEFT propagation: accumulatedNN stays {a,b}
	// → RIGHT JOIN: leftNames={a,b,c}, accumulatedNN={a,b}
	//     RIGHT→INNER: anyNameIn({a,b,c}, {a,b}) = true → INNER
	// Quality note: PG would NOT demote here because nonnullable_rels flows
	// top-down and INNER→ON findings don't reach the FULL parent.
	// goopg is more aggressive but still correct (demotion never loses rows).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinFull, Right: parser.RangeVar{Name: "c"},
			},
			{
				Type: parser.JoinRight, Right: parser.RangeVar{Name: "d"},
			},
		},
	}}

	reduceAll(from, nil, nil)

	// FULL→LEFT demotion (left side constrained by propagated INNER→ON NN).
	if got := from[0].Joins[1].Type; got != parser.JoinFull {
		t.Errorf("FULL JOIN after INNER ON chain: got %v, want JoinFull "+
			"(unchanged — R27/2/K29: a FULL join's LEFT arm is nullable too, so strictness "+
			"merged from inner ONs below does not survive it)", got)
	}
	// RIGHT→INNER demotion (right was flipped to LEFT, but this is pos 2,
	// not first, so not flipped — RIGHT→INNER fires because left side
	// {a,b,c} overlaps accumulatedNN {a,b}).
	if got := from[0].Joins[2].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN after FULL chain: got %v, want JoinRight "+
			"(unchanged — R27/2/K29, same rule)", got)
	}
}

// ---- M0129-S9.3: LEFT→ANTI demotion tests ----

func TestReduceOuterJoinsLeftToAntiBasic(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y WHERE b.y IS NULL
	// → WHERE b.y IS NULL: accumulatedFN = {b}
	// → ON a.x = b.y: localNN = {a, b}  (strict comparison)
	// → LEFT JOIN: rightName = b, accumulatedFN[b]=true, localNN[b]=true
	// → ANTI (the ON can never be TRUE when WHERE passes → no matches).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		Negated: false, // IS NULL
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinAnti {
		t.Errorf("LEFT JOIN with IS NULL on nullable-side column in strict ON: got %v, want JoinAnti", got)
	}
}

func TestReduceOuterJoinsLeftToAntiFixedConstant(t *testing.T) {
	// a LEFT JOIN b ON b.y = 5 WHERE b.y IS NULL
	// → ON b.y = 5: localNN = {b}  (b in strict comparison with constant)
	// → WHERE b.y IS NULL: accumulatedFN = {b}
	// → ANTI.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "y"},
					Right: &parser.IntegerConst{Value: 5},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		Negated: false,
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinAnti {
		t.Errorf("LEFT JOIN with constant-eq ON + IS NULL WHERE on nullable side: got %v, want JoinAnti", got)
	}
}

func TestReduceOuterJoinsLeftToAntiIsNullOnPreservedSideNoDemotion(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y WHERE a.x IS NULL
	// → WHERE a.x IS NULL: accumulatedFN = {a}
	// → ON a.x = b.y: localNN = {a, b}
	// → LEFT JOIN: rightName = b, accumulatedFN[b]=false
	// → stays LEFT: the IS NULL is on the preserved (left) side.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "a", Column: "x"},
		Negated: false,
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with IS NULL on preserved side: got %v, want JoinLeft (IS NULL on left, not right)", got)
	}
}

func TestReduceOuterJoinsLeftToAntiIsNullWithoutOnClause(t *testing.T) {
	// a LEFT JOIN b WHERE b.y IS NULL  (no ON clause)
	// → WHERE b.y IS NULL: accumulatedFN = {b}
	// → localNN from nil ON = {}
	// → accumulatedFN[b]=true but localNN[b]=false
	// → stays LEFT: no nonnullable vars in ON to intersect with.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		Negated: false,
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with IS NULL but no ON clause: got %v, want JoinLeft (no ON to intersect)", got)
	}
}

func TestReduceOuterJoinsInnerWinsOverAnti(t *testing.T) {
	// a LEFT JOIN b ON b.y = 5 WHERE b.y = 5 AND b.y IS NULL
	// → WHERE b.y = 5: upperNN = {b} (strict comparison)
	// → WHERE b.y IS NULL: upperFN = {b}
	// → LEFT→INNER check fires first (accumulatedNN[b]=true)
	// → becomes INNER, not ANTI.
	// INNER is the stronger demotion; inner trumps anti.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "y"},
					Right: &parser.IntegerConst{Value: 5},
				},
			},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpAnd,
		Left: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "b", Column: "y"},
			Right: &parser.IntegerConst{Value: 5},
		},
		Right: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "b", Column: "y"},
			Negated: false,
		},
	}

	reduceAll(from, where, nil)

	// INNER trumps ANTI because it's checked first.
	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with both INNER+ANTI conditions: got %v, want JoinInner (inner wins)", got)
	}
}

func TestReduceOuterJoinsIsNotNullDoesNotBecomeAnti(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y WHERE b.y IS NOT NULL
	// → WHERE b.y IS NOT NULL: upperNN = {b}, upperFN = {}
	// → accumulatedNN[b]=true → INNER demotion
	// → NOT ANTI (IS NOT NULL is not a forced-null condition).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		Negated: true, // IS NOT NULL
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN with IS NOT NULL WHERE on nullable side: got %v, want JoinInner (IS NOT NULL = nonnullable, not forced-null)", got)
	}
}

func TestReduceOuterJoinsForcedNullPropagationThroughInner(t *testing.T) {
	// a INNER JOIN b ON b.y IS NULL LEFT JOIN c ON c.z = b.w WHERE empty
	// → INNER ON b.y IS NULL: localFN = {b} → merged into accumulatedFN = {b}
	//   (IS NULL is not a strict op → localNN = {})
	// → LEFT JOIN (c): ON c.z = b.w: localNN = {b, c}
	// → rightName = c, accumulatedFN[c]=false → no ANTI.
	// → b is forced-null AND non-nullable... but b is on the preserved (left) side.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.IsNullExpr{
					Operand: &parser.ColumnRef{Table: "b", Column: "y"},
					Negated: false,
				},
			},
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "c", Column: "z"},
					Right: &parser.ColumnRef{Table: "b", Column: "w"},
				},
			},
		},
	}}

	reduceAll(from, nil, nil)

	// c is nullable side. accumulatedFN = {b}. c is not in accumulatedFN → no ANTI.
	if got := from[0].Joins[1].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN without forced-null on nullable side: got %v, want JoinLeft", got)
	}
}

func TestReduceOuterJoinsAntiInMultiJoinChain(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y LEFT JOIN c ON b.y = c.z WHERE c.z IS NULL
	// → WHERE c.z IS NULL: upperFN = {c}
	// → LEFT #1 (b): check accumulatedFN["b"] → false → not ANTI
	//   LEFT propagation: accumulatedFN = {c} (unchanged)
	// → LEFT #2 (c): check accumulatedFN["c"]=true, localNN[c]=true → ANTI!
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "y"},
					Right: &parser.ColumnRef{Table: "c", Column: "z"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "c", Column: "z"},
		Negated: false,
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("multi-join LEFT→ANTI: first LEFT (b): got %v, want JoinLeft (IS NULL not on b)", got)
	}
	if got := from[0].Joins[1].Type; got != parser.JoinAnti {
		t.Errorf("multi-join LEFT→ANTI: second LEFT (c): got %v, want JoinAnti (IS NULL on c and c in strict ON)", got)
	}
}

func TestReduceOuterJoinsForcedNullWithOrNoDemotion(t *testing.T) {
	// a LEFT JOIN b ON a.x = b.y WHERE b.y IS NULL OR b.z IS NULL
	// → OR is not examined for forced-null vars → upperFN = {}
	// → no ANTI demotion.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "y"},
				},
			},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpOr,
		Left: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "b", Column: "y"},
			Negated: false,
		},
		Right: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "b", Column: "z"},
			Negated: false,
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN with IS NULL in OR: got %v, want JoinLeft (OR not examined for forced-null)", got)
	}
}

// ---- S9.4: RIGHT→LEFT flip tests ----

func TestReduceOuterJoinsRightKeepsWrittenSides(t *testing.T) {
	// RIGHT JOIN at first position is examined as LEFT(B,A) and, if it is not
	// reduced, gets its sides back: merged columns and later links refer to them.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "b"}},
		},
	}}

	reduceAll(from, nil, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinRight {
		t.Errorf("RIGHT JOIN first position: got %v, want JoinRight", got)
	}
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("expected Base 'a', got %q", got)
	}
	if got := from[0].Joins[0].Right.Name; got != "b" {
		t.Errorf("expected Right 'b', got %q", got)
	}
}

func TestReduceOuterJoinsRightIsNotAnti(t *testing.T) {
	// PostgreSQL makes an anti join of b LEFT JOIN a here. An anti join of this
	// planner returns its left side, which is a.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "x"},
				}},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "a", Column: "x"},
		Negated: false,
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinRight {
		t.Errorf("got %v, want JoinRight", got)
	}
}

func TestReduceOuterJoinsRightFlipInnerWinsOverAnti(t *testing.T) {
	// RIGHT(A,B) flipped to LEFT(B,A). Both INNER and ANTI conditions are met;
	// INNER wins over ANTI (INNER is the stronger demotion).
	// WHERE a.x = 5 AND a.x IS NULL → accumulatedNN={a}, accumulatedFN={a}
	// ON a.x = b.x → localNN = {a, b}
	// LEFT→INNER fires first: accumulatedNN["a"]=true → INNER
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "x"},
				}},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpAnd,
		Left: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "a", Column: "x"},
			Right: &parser.IntegerConst{Value: 5},
		},
		Right: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "a", Column: "x"},
			Negated: false,
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("RIGHT flip, INNER wins over ANTI: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsRightFlipMultiJoinChain(t *testing.T) {
	// RIGHT JOIN in a multi-join chain. First RIGHT is flipped;
	// deeper RIGHT (pos 1) is not flipped (S9.4 ledger).
	// a INNER JOIN b RIGHT JOIN c WHERE a.x = 5
	// First join: INNER+ON a.x=b.x → localNN merges; accumulatedNN={a,b}
	// Second join: RIGHT at pos 1 → NOT flipped (needs nested AST).
	//   RIGHT→INNER: leftNames={a,b} overlaps accumulatedNN={a,b}? YES → INNER.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinInner, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "x"},
					Right: &parser.ColumnRef{Table: "b", Column: "x"},
				}},
			{Type: parser.JoinRight, Right: parser.RangeVar{Name: "c"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "y"},
					Right: &parser.ColumnRef{Table: "c", Column: "y"},
				}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "a", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	// First join: INNER stays INNER.
	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("first INNER in chain: got %v, want JoinInner", got)
	}
	// Second join: RIGHT at pos 1 → NOT flipped (S9.4 ledger).
	// RIGHT→INNER check: leftNames={a,b} overlap accumulatedNN={a,b}? YES → INNER.
	if got := from[0].Joins[1].Type; got != parser.JoinInner {
		t.Errorf("RIGHT at pos 1, right→inner: got %v, want JoinInner", got)
	}
}

// ---- S9.4: FULL→RIGHT→LEFT flip tests ----

func TestReduceOuterJoinsFullRightFlipFirstPosition(t *testing.T) {
	// FULL(A,B) with only right constrained → FULL→RIGHT→LEFT flip.
	// WHERE b.y = 10: accumulatedNN = {b} (right constrained only).
	// PG: FULL→RIGHT, then RIGHT→LEFT flip.
	// Result: LEFT(B,A). LEFT→INNER: accumulatedNN["a"]? No (only b). Stays LEFT.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "y"},
		Right: &parser.IntegerConst{Value: 10},
	}

	reduceAll(from, where, nil)

	// The sides as written.
	if got := from[0].Joins[0].Type; got != parser.JoinRight {
		t.Errorf("FULL→RIGHT: got %v, want JoinRight", got)
	}
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("expected Base 'a', got %q", got)
	}
}

func TestReduceOuterJoinsFullToLeftOnlyLeftConstrained(t *testing.T) {
	// FULL(A,B) with only left constrained → FULL→LEFT (no flip needed).
	// WHERE a.x = 5: accumulatedNN = {a} (left constrained only).
	// PG prepjointree.c:3325-3330: FULL→LEFT when left is nonnullable.
	// Result: LEFT(A,B). A is preserved, B is nullable.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "a", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("FULL→LEFT (only left constrained): got %v, want JoinLeft", got)
	}
	// No flip — Base stays as original left (A).
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("FULL→LEFT: expected Base 'a', got %q", got)
	}
}

func TestReduceOuterJoinsFullDemotionBothSidesStructural(t *testing.T) {
	// FULL(A,B) with both sides constrained → INNER.
	// No structural change needed. Verify Base stays A.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "b"}},
		},
	}}
	where := &parser.BinaryOp{
		Op: parser.OpAnd,
		Left: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "a", Column: "x"},
			Right: &parser.IntegerConst{Value: 5},
		},
		Right: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "b", Column: "y"},
			Right: &parser.IntegerConst{Value: 10},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("FULL JOIN both sides constrained: got %v, want JoinInner", got)
	}
	// No flip needed — both sides constrained → straight to INNER.
	if got := from[0].Base.Name; got != "a" {
		t.Errorf("FULL→INNER: expected Base 'a', got %q", got)
	}
}

// R40/K69 — reduceOuterJoins now transplants the LEFT->ANTI verdict onto the
// PLAN tree (previously only INNER was transplanted; see the function's own
// doc comment and TODO.md's K30/K69). No prior unit test exercised
// reduceOuterJoins's transplant loop directly (only reduceOuterJoins' analysis
// side, above); these are new, not extensions.

func TestDemotedForPlanTransplantsAntiAndReportsTable(t *testing.T) {
	// Same fixture as TestReduceOuterJoinsLeftToAntiFixedConstant:
	// a LEFT JOIN b ON b.y = 5 WHERE b.y IS NULL → ANTI.
	item := parser.FromExpr{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "b", Column: "y"},
					Right: &parser.IntegerConst{Value: 5},
				},
			},
		},
	}
	where := &parser.IsNullExpr{
		Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		Negated: false,
	}

	out, antiCols := reduceOuterJoins(item, where, nil)

	if got := out.Joins[0].Type; got != parser.JoinAnti {
		t.Errorf("reduceOuterJoins: got %v, want JoinAnti", got)
	}
	// COLUMN key, not table name: PG's ANTI rule is var-granular (R40/K69).
	if !antiCols[makeColKey("b", "y")] {
		t.Errorf("reduceOuterJoins: antiCols = %v, want the b.y key", antiCols)
	}
	// The source item is untouched (reduceOuterJoins returns a copy — same
	// contract as before this round, unchanged by it).
	if got := item.Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("reduceOuterJoins mutated its input: item.Joins[0].Type = %v, want unchanged JoinLeft", got)
	}
}

func TestDemotedForPlanStillTransplantsInner(t *testing.T) {
	// R27's original case, unaffected by the R40 ANTI addition:
	// a LEFT JOIN b WHERE b.x = 5 → INNER, no antiTables.
	item := parser.FromExpr{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"}},
		},
	}
	where := &parser.BinaryOp{
		Op:    parser.OpEq,
		Left:  &parser.ColumnRef{Table: "b", Column: "x"},
		Right: &parser.IntegerConst{Value: 5},
	}

	out, antiCols := reduceOuterJoins(item, where, nil)

	if got := out.Joins[0].Type; got != parser.JoinInner {
		t.Errorf("reduceOuterJoins: got %v, want JoinInner", got)
	}
	if len(antiCols) != 0 {
		t.Errorf("reduceOuterJoins: antiCols = %v, want empty", antiCols)
	}
}

// R40/K69 — stripForcingNullQuals drops only the specific top-level IS NULL
// conjunct(s) that reduceOuterJoins already certified as forcing an ANTI
// conversion, mirroring collectForcedNullColumnKeysWalk's top-level-AND-only descent
// exactly (PG's own rule: prepjointree.c, "must be removed to prevent bogus
// selectivity calculations").

func TestStripForcingNullQualsDropsOnlyTheForcingConjunct(t *testing.T) {
	// b.y IS NULL AND a.z = 7, antiTables={b} → only the sibling survives.
	where := &parser.BinaryOp{
		Op: parser.OpAnd,
		Left: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		},
		Right: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "a", Column: "z"},
			Right: &parser.IntegerConst{Value: 7},
		},
	}

	got := stripForcingNullQuals(where, map[string]bool{makeColKey("b", "y"): true}, nil, nil)

	bin, ok := got.(*parser.BinaryOp)
	if !ok {
		t.Fatalf("stripForcingNullQuals: got %T, want the surviving BinaryOp sibling", got)
	}
	col, ok := bin.Left.(*parser.ColumnRef)
	if !ok || col.Table != "a" || col.Column != "z" {
		t.Errorf("stripForcingNullQuals: surviving conjunct = %#v, want a.z = 7", got)
	}
}

func TestStripForcingNullQualsDropsEverythingToNil(t *testing.T) {
	// b.y IS NULL alone, antiTables={b} → nil (no residual predicate).
	where := &parser.IsNullExpr{Operand: &parser.ColumnRef{Table: "b", Column: "y"}}

	got := stripForcingNullQuals(where, map[string]bool{makeColKey("b", "y"): true}, nil, nil)

	if got != nil {
		t.Errorf("stripForcingNullQuals: got %#v, want nil", got)
	}
}

func TestStripForcingNullQualsLeavesOrNestedIsNullUntouched(t *testing.T) {
	// (b.y IS NULL OR a.z = 7) — collectForcedNullColumnKeysWalk never descends into
	// OR, so this conjunct was never certified as forcing anything, and
	// stripForcingNullQuals must not touch it even though b is in
	// antiTables (a stale/unrelated antiTables entry, or the OR made the
	// demotion fire for a different reason — either way, not this rule's
	// business).
	where := &parser.BinaryOp{
		Op: parser.OpOr,
		Left: &parser.IsNullExpr{
			Operand: &parser.ColumnRef{Table: "b", Column: "y"},
		},
		Right: &parser.BinaryOp{
			Op:    parser.OpEq,
			Left:  &parser.ColumnRef{Table: "a", Column: "z"},
			Right: &parser.IntegerConst{Value: 7},
		},
	}

	got := stripForcingNullQuals(where, map[string]bool{makeColKey("b", "y"): true}, nil, nil)

	if got != where {
		t.Errorf("stripForcingNullQuals: OR-nested IS NULL was touched, got %#v", got)
	}
}

func TestStripForcingNullQualsNoOpWhenAntiTablesEmpty(t *testing.T) {
	where := &parser.IsNullExpr{Operand: &parser.ColumnRef{Table: "b", Column: "y"}}
	if got := stripForcingNullQuals(where, nil, nil, nil); got != where {
		t.Errorf("stripForcingNullQuals: empty antiTables should no-op, got %#v", got)
	}
}

// R40/K69 — the S9.3 LEFT->ANTI rule is COLUMN-granular, matching PG's
// `mbms_overlap_sets(nonnullable_vars, forced_null_vars)`
// (prepjointree.c:3379-3403). goopg compared TABLE names until R40, which
// over-fired on the shape below.

func TestReduceOuterJoinsLeftToAntiRequiresTheSameColumn(t *testing.T) {
	// a LEFT JOIN b ON a.id = b.id WHERE b.y IS NULL
	// → ON is strict for b.id; WHERE forces b.y. DIFFERENT columns, so PG
	// keeps the LEFT join and applies the IS NULL as a filter. Verified on
	// the live PG 18.3 oracle: `Merge Left Join` + `Filter: (b.y IS NULL)`,
	// returning the null-extended row (id=3).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "id"},
					Right: &parser.ColumnRef{Table: "b", Column: "id"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{Operand: &parser.ColumnRef{Table: "b", Column: "y"}}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("ON strict for b.id + WHERE forcing b.y: got %v, want JoinLeft "+
			"(different columns — PG does not convert; oracle emits Merge Left Join + Filter)", got)
	}
}

func TestReduceOuterJoinsLeftToAntiSameColumnStillConverts(t *testing.T) {
	// Q78's real shape in miniature:
	// a LEFT JOIN b ON a.id = b.id WHERE b.id IS NULL
	// → ON strict for b.id AND WHERE forces b.id: SAME column → ANTI.
	// Oracle on the TPC-DS shape: `Merge Anti Join`, IS NULL qual dropped.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "a"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "b"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "a", Column: "id"},
					Right: &parser.ColumnRef{Table: "b", Column: "id"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{Operand: &parser.ColumnRef{Table: "b", Column: "id"}}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinAnti {
		t.Errorf("ON strict for b.id + WHERE forcing b.id: got %v, want JoinAnti", got)
	}
}

// M0146-0015j: `coalesce(d.c, e.c) IS NOT NULL` must NOT null-reject
// either side of a FULL JOIN — PG's find_nonnullable_vars has no
// CoalesceExpr walker case, so the operand contributes nothing. goopg
// collected every ColumnRef under the operand and demoted the join to
// inner, returning 10 rows where PG keeps 190.

func TestReduceOuterJoinsCoalesceIsNotNullKeepsFull(t *testing.T) {
	// d FULL JOIN e ON ... WHERE coalesce(d.u1, e.u1) IS NOT NULL
	// → stays FULL (PG emits Hash Full Join + Filter).
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "d"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinFull, Right: parser.RangeVar{Name: "e"}},
		},
	}}
	where := &parser.IsNullExpr{
		Negated: true,
		Operand: &parser.FuncCall{
			Name: parser.ObjectName{Name: "coalesce"},
			Args: []parser.Expr{
				&parser.ColumnRef{Table: "d", Column: "u1"},
				&parser.ColumnRef{Table: "e", Column: "u1"},
			},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinFull {
		t.Errorf("FULL JOIN under coalesce(d.u1,e.u1) IS NOT NULL: got %v, want JoinFull", got)
	}
}

func TestReduceOuterJoinsCoalesceConstIsNotNullKeepsLeft(t *testing.T) {
	// d LEFT JOIN e WHERE coalesce(e.u1, 0) IS NOT NULL — the qual can be
	// true on a null-extended row, so PG keeps the LEFT JOIN.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "d"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "e"}},
		},
	}}
	where := &parser.IsNullExpr{
		Negated: true,
		Operand: &parser.FuncCall{
			Name: parser.ObjectName{Name: "coalesce"},
			Args: []parser.Expr{
				&parser.ColumnRef{Table: "e", Column: "u1"},
				&parser.IntegerConst{Value: 0},
			},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN under coalesce(e.u1,0) IS NOT NULL: got %v, want JoinLeft", got)
	}
}

func TestReduceOuterJoinsStrictFuncIsNotNullStillDemotes(t *testing.T) {
	// abs(e.u1) IS NOT NULL — abs is a strict builtin (pg_proc
	// proisstrict), so PG DOES null-reject e and demotes to inner.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "d"},
		Joins: []parser.JoinExpr{
			{Type: parser.JoinLeft, Right: parser.RangeVar{Name: "e"}},
		},
	}}
	where := &parser.IsNullExpr{
		Negated: true,
		Operand: &parser.FuncCall{
			Name: parser.ObjectName{Name: "abs"},
			Args: []parser.Expr{
				&parser.ColumnRef{Table: "e", Column: "u1"},
			},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinInner {
		t.Errorf("LEFT JOIN under abs(e.u1) IS NOT NULL: got %v, want JoinInner", got)
	}
}

func TestReduceOuterJoinsCoalesceIsNullDoesNotForce(t *testing.T) {
	// d LEFT JOIN e ON e.u1 = d.u2 WHERE coalesce(d.u1, e.u1) IS NULL —
	// PG's find_forced_null_var accepts only a plain Var operand, so the
	// compound operand forces nothing: no LEFT->ANTI conversion even
	// though the ON qual is strict on e.u1.
	from := []parser.FromExpr{{
		Base: parser.RangeVar{Name: "d"},
		Joins: []parser.JoinExpr{
			{
				Type: parser.JoinLeft, Right: parser.RangeVar{Name: "e"},
				On: &parser.BinaryOp{
					Op:    parser.OpEq,
					Left:  &parser.ColumnRef{Table: "d", Column: "u2"},
					Right: &parser.ColumnRef{Table: "e", Column: "u1"},
				},
			},
		},
	}}
	where := &parser.IsNullExpr{
		Operand: &parser.FuncCall{
			Name: parser.ObjectName{Name: "coalesce"},
			Args: []parser.Expr{
				&parser.ColumnRef{Table: "d", Column: "u1"},
				&parser.ColumnRef{Table: "e", Column: "u1"},
			},
		},
	}

	reduceAll(from, where, nil)

	if got := from[0].Joins[0].Type; got != parser.JoinLeft {
		t.Errorf("LEFT JOIN under coalesce(d.u1,e.u1) IS NULL: got %v, want JoinLeft", got)
	}
}

// A comparison only rules out the missing row of an outer join through operands
// that are NULL for it.
func TestNonNullableTablesNeedStrictOperands(t *testing.T) {
	for cond, want := range map[string]bool{
		"b.x = 5":                                     true,
		"b.x + 1 = 5":                                 true,
		"(b.x * 2 + a.x) % 3 > 5":                     true,
		"coalesce(b.x, 3) = 3":                        false,
		"coalesce(b.x, 3) + 1 > a.x":                  false,
		"CASE WHEN b.x IS NULL THEN 1 END = 1":        false,
		"(b.x IS NULL) = true":                        false,
		"coalesce(b.x, 3) = 3 AND b.x < 5":            true,
		"a.x = 5 AND (coalesce(b.x, 0) + a.x) <> a.x": false,
	} {
		stmts, err := parser.Parse("SELECT 1 FROM a LEFT JOIN b ON true WHERE " + cond)
		if err != nil {
			t.Fatal(cond, err)
		}
		if got := collectNonNullableTableNames(stmts[0].(*parser.SelectStmt).Where, nil, nil)["b"]; got != want {
			t.Errorf("%s: b cannot be missing: %v, want %v", cond, got, want)
		}
	}
}

// TestReduceOuterJoinsBelow: conditions reach the joins below, also those in
// parentheses, through the sides that a join does not make NULL.
func TestReduceOuterJoinsBelow(t *testing.T) {
	for _, c := range []struct{ from, where, want string }{
		{"a LEFT JOIN b ON a.x=b.x JOIN c ON b.x=c.x", "", "a INNER b INNER c"},
		{"a LEFT JOIN b ON a.x=b.x LEFT JOIN c ON b.x=c.x", "c.x=1", "a INNER b INNER c"},
		{"a LEFT JOIN b ON a.x=b.x LEFT JOIN c ON b.x=c.x", "", "a LEFT b LEFT c"},
		{"a JOIN (b LEFT JOIN c ON b.x=c.x) ON a.x=c.x", "", "a INNER (b INNER c)"},
		{"a LEFT JOIN (b LEFT JOIN c ON b.x=c.x) ON a.x=c.x", "", "a LEFT (b INNER c)"},
		{"a LEFT JOIN (b LEFT JOIN c ON b.x=c.x) ON a.x=b.x", "", "a LEFT (b LEFT c)"},
		{"a LEFT JOIN (b LEFT JOIN c ON b.x=c.x) ON a.x=b.x", "c.x=1", "a INNER (b INNER c)"},
		{"a RIGHT JOIN (b LEFT JOIN c ON b.x=c.x) ON a.x=c.x", "", "a RIGHT (b LEFT c)"},
		{"a FULL JOIN (b FULL JOIN c ON b.x=c.x) ON a.x=c.x", "", "a FULL (b FULL c)"},
		{"a FULL JOIN (b FULL JOIN c ON b.x=c.x) ON a.x=c.x", "b.x=1", "a RIGHT (b LEFT c)"},
		{"a FULL JOIN (b FULL JOIN c ON b.x=c.x) ON a.x=c.x", "a.x=1", "a LEFT (b RIGHT c)"},
		{"a LEFT JOIN b ON a.x=b.x RIGHT JOIN c ON b.x=c.x", "", "a INNER b RIGHT c"},
		{"a FULL JOIN b USING (x) JOIN c ON c.x=a.x", "", "a LEFT b INNER c"},
		{"(a LEFT JOIN b ON a.x=b.x) JOIN c USING (x)", "b.x=1", "a INNER b INNER c"},
	} {
		sql := "SELECT 1 FROM " + c.from
		if c.where != "" {
			sql += " WHERE " + c.where
		}
		stmts, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		sel := stmts[0].(*parser.SelectStmt)
		got, _ := reduceOuterJoins(sel.FromExprs[0], sel.Where, scopedTestCatalog(t))
		if s := joinShape(got); s != c.want {
			t.Errorf("%s WHERE %s: %s, want %s", c.from, c.where, s, c.want)
		}
	}
}

func joinShape(it parser.FromExpr) string {
	s := it.Base.Name
	for _, j := range it.Joins {
		s += " " + map[parser.JoinType]string{parser.JoinInner: "INNER", parser.JoinLeft: "LEFT", parser.JoinRight: "RIGHT",
			parser.JoinFull: "FULL", parser.JoinAnti: "ANTI"}[j.Type] + " "
		if inner, ok := j.Right.GroupedJoin(); ok {
			s += "(" + joinShape(inner) + ")"
		} else {
			s += j.Right.Name
		}
	}
	return s
}
