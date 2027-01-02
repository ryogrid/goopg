package optimizer

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
)

// FoldConstants performs a bottom-up constant-folding pass on a resolved
// planner expression tree. It evaluates every sub-expression whose operands
// are all literals and replaces it with the resulting literal node.
//
// The function is pure (no side-effects, returns a new node when folding
// occurs) and safe to call on any resolved Expr, including those that
// contain non-literal sub-trees (ColumnRef, OuterColumnRef, etc.).
//
// Upstream reference: postgres/src/backend/optimizer/util/clauses.c —
// eval_const_expressions.
func FoldConstants(e Expr) Expr { return (&folder{}).fold(e) }

func (f *folder) fold(e Expr) Expr {
	if e == nil {
		return nil
	}
	if f.literals {
		f.readLiterals(e)
		return e
	}
	switch x := e.(type) {
	// ── Literals: return unchanged ─────────────────────────────────────
	case *IntegerConst, *StringConst, *NumericConst, *BooleanConst, *NullConst,
		*TypedStringLit, *IntervalLit, *ParamRef:
		return e

	// ── Binary operator ────────────────────────────────────────────────
	case *BinaryOp:
		l := f.fold(x.Left)
		// simplify_and_arguments / simplify_or_arguments stop at the arm that
		// decides the result, so `false AND 1/0 = 1` does not fail.
		if b, ok := l.(*BooleanConst); ok && (x.Op == parser.OpAnd && !b.Value || x.Op == parser.OpOr && b.Value) {
			f.readLiterals(x.Right)
			return l
		}
		r := f.fold(x.Right)
		out := &BinaryOp{pos: x.pos, Op: x.Op, Left: l, Right: r, ResultType: x.ResultType, NoMerge: x.NoMerge, NoHash: x.NoHash, Collation: x.Collation, Concat: x.Concat}
		if folded := tryFoldBinaryOp(x.pos, x.Op, l, r); folded != nil && x.Concat <= ConcatText {
			n, ok := folded.(*NullConst)
			if ok && (x.Op == parser.OpAnd || x.Op == parser.OpOr) {
				return &NullConst{pos: n.pos, Type: catalog.Type{Name: "bool"}}
			}
			if ok && n.Type.Name == "" {
				if v := f.simplify(out); v != nil {
					return v
				}
			}
			return folded
		}
		if v := f.simplify(out); v != nil {
			return v
		}
		return out

	// ── Cast expression ────────────────────────────────────────────────
	case *CastExpr:
		operand := f.fold(x.Operand)
		if x.Typmod == 0 && isConstOfType(operand, x.TargetType) {
			return operand
		}
		// varchar has the representation of text.
		if lit, ok := operand.(*TypedStringLit); ok && x.Typmod == 0 && lit.Type == "varchar" && x.TargetType == "text" {
			return &StringConst{pos: lit.pos, Value: lit.Value, Type: catalog.Type{Name: "text"}}
		}
		out := x.withOperand(operand)
		if v := f.simplify(out); v != nil {
			return v
		}
		if v := f.constantRow(out); v != nil {
			return v
		}
		return out

	// ── Unary operator ─────────────────────────────────────────────────
	case *UnaryOp:
		operand := f.fold(x.Operand)
		if !negationOverflows(x, operand) {
			if folded := tryFoldUnaryOp(x.pos, x.Op, operand); folded != nil {
				return folded
			}
		}
		if d, ok := operand.(*IsDistinctFromExpr); ok && x.Op == parser.OpNot {
			// PostgreSQL has NOT above a DistinctExpr in both cases.
			return &IsDistinctFromExpr{pos: x.pos, Left: d.Left, Right: d.Right, Negated: !d.Negated}
		}
		if x.Op == parser.OpNot {
			if n, isNot := negated(operand).(*UnaryOp); !isNot || n.Op != parser.OpNot || n.Operand != operand {
				return negated(operand)
			}
		}
		out := &UnaryOp{pos: x.pos, Op: x.Op, Operand: operand}
		if v := f.simplify(out); v != nil {
			return v
		}
		return out

	// ── CASE expression ────────────────────────────────────────────────
	case *CaseExpr:
		return f.foldCase(x)

	// ── NullTest / BooleanTest over a constant (M0146-0124) ───────────
	case *IsNullExpr:
		operand := f.fold(x.Operand)
		isNull, ok := constantNullness(operand)
		if !ok && !hasDomainCoercion(operand) { // '{a}'::text[] has no node of a literal
			isNull, ok = isConstForm(operand)
		}
		if ok && (isNull || f.cat == nil || !isRecordExpr(f.cat, operand)) {
			return &BooleanConst{pos: x.pos, Value: isNull != x.Negated}
		}
		return &IsNullExpr{pos: x.pos, Operand: operand, Negated: x.Negated}
	case *IsBoolExpr:
		operand := f.fold(x.Operand)
		if folded := foldBooleanTest(x, operand); folded != nil {
			return folded
		}
		return &IsBoolExpr{pos: x.pos, Operand: operand, TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}

	// ── Expressions with sub-expressions: recurse ──────────────────────
	case *ExtractExpr:
		out := &ExtractExpr{pos: x.pos, Field: x.Field, Source: f.fold(x.Source), SourceTypeName: x.SourceTypeName}
		if v := f.simplify(out); v != nil {
			return v
		}
		return out

	case *IsDistinctFromExpr:
		out := &IsDistinctFromExpr{pos: x.pos, Left: f.fold(x.Left), Right: f.fold(x.Right), Negated: x.Negated}
		if v := f.simplify(out); v != nil {
			return v
		}
		return out

	case *InExpr:
		folded := make([]Expr, len(x.List))
		for i, item := range x.List {
			folded[i] = f.fold(item)
		}
		if !x.Quantified && x.AnyOp == 0 && !x.NotEqualAny && characterTyped(x.Operand) {
			untypeInListTexts(folded)
		}
		// Subquery rides alongside Plan: this arm REBUILDS the node, so a
		// field it forgets is a field the rest of the planner never sees
		// (M0142-0008a-3i-route-a — the retention test caught exactly this).
		in := &InExpr{pos: x.pos, Operand: f.fold(x.Operand), Negated: x.Negated, NotEqualAny: x.NotEqualAny, AnyOp: x.AnyOp, Collation: x.Collation, AllOp: x.AllOp, Plan: x.Plan, Subquery: x.Subquery, List: folded, Quantified: x.Quantified, SplicedArray: x.SplicedArray, IsNonCorrelated: x.IsNonCorrelated, ParParam: x.ParParam, Args: x.Args, UnknownEqFalse: x.UnknownEqFalse, cp: x.cp}
		if v := f.simplify(in); v != nil {
			return v
		}
		return in

	case *FuncCall:
		foldedArgs := make([]Expr, len(x.Args))
		coalesce := x.Op == nil && strings.EqualFold(x.Name, "coalesce")
		for i, a := range x.Args {
			foldedArgs[i] = f.fold(a)
			if coalesce {
				// The arguments after a non-null constant are never reached:
				// folding them could raise an error that PostgreSQL does not.
				if isNull, ok := constantNullness(foldedArgs[i]); ok && !isNull {
					copy(foldedArgs[i+1:], x.Args[i+1:])
					for _, rest := range x.Args[i+1:] {
						f.readLiterals(rest)
					}
					break
				}
			}
		}
		// ReturnType is a plan-time type stamp (user-defined functions, and the
		// array_subscript element type resolveExpr computes) — a clone that drops
		// it silently re-types the node as unknown downstream. M0119-0006.
		// ArgWidth is likewise a plan-time overload-width stamp (to_hex's
		// int4/int8 dispatch) that a clone must preserve. M0134-0070.
		folded := x.withArgs(foldedArgs)
		if folded.Op != nil {
			if v := f.simplify(folded); v != nil {
				return v
			}
			return f.inlineOrKeep(folded)
		}
		if out := simplifyConditionalCall(folded); out != nil {
			return out
		}
		if lit := tryFoldFuncCall(folded); lit != nil {
			return lit
		}
		if v := f.simplify(folded); v != nil {
			return v
		}
		return f.inlineOrKeep(folded)

	// ── Non-foldable: return unchanged ─────────────────────────────────
	default:
		return e
	}
}

// untypeInListTexts gives the text constants of an IN list the common type the
// list is compared in. transformAExprIn brings the operand and two or more
// items without Vars to one type, which for a character operand is the
// operand's own (select_common_type), so `bpchar_col IN ('a'||' ', 'b'||' ')`
// compares as bpchar like the literals would. An item left alone is compared
// by itself and keeps text. Beside any other operand the items keep text too:
// there PostgreSQL finds no operator.
func untypeInListTexts(items []Expr) {
	n := 0
	for _, it := range items {
		if !exprContainsColumnRef(it) {
			n++
		}
	}
	if n < 2 {
		return
	}
	for i, it := range items {
		if sc, ok := it.(*StringConst); ok && !sc.IsUntyped() && !sc.BitString {
			c := *sc
			c.Type = unknownType()
			items[i] = &c
		}
	}
}

func characterTyped(e Expr) bool {
	t := exprType(e)
	switch t.Name {
	case "text", "varchar", "character varying", "bpchar", "char", "character":
		return !t.IsArray
	}
	return false
}

// foldEvalPanic is the panic payload used to propagate a constant-fold
// evaluation error (e.g. integer division by zero) out of FoldConstants and
// up to foldPlanConstants, which converts it into a *PlanError.
// This matches PostgreSQL's behaviour of not suppressing constant-folding of
// potentially-reachable sub-expressions (see case.sql commentary).
type foldEvalPanic struct{ err error }

// foldPlanConstants applies FoldConstants to every expression embedded in a
// plan tree, mutating the tree in-place. Called at the end of planSelect and
// other plan-building functions to collapse constant sub-expressions.
// Returns a non-nil *PlanError when a constant sub-expression raises an
// evaluation error (e.g. division by zero) that PostgreSQL would also raise at
// planning time. M0097-0047.
func foldPlanConstants(node Node, cat catalog.Catalog) (retErr error) {
	defer func() {
		if r := recover(); r != nil {
			if fe, ok := r.(foldEvalPanic); ok {
				retErr = fe.err
			} else {
				panic(r) // re-panic for unexpected panics
			}
		}
	}()
	if planStateOf(cat).schemaOnlyPlan() {
		if p, ok := node.(*Project); ok {
			for _, t := range p.Targets {
				(&folder{cat: cat}).readLiterals(t)
			}
		}
		return nil
	}
	newFolder(cat).foldPlan(node)
	return nil
}

// foldQualConstants applies FoldConstants to ONE resolved qual, at the point
// PG's `preprocess_expression` runs `eval_const_expressions` — i.e. BEFORE the
// clause reaches the estimator — and converts a folding evaluation error into
// a `*PlanError` exactly as `foldPlanConstants` does. R44/K83.
//
// Why a separate entry point rather than moving `foldPlanConstants`' call
// site: that pass walks a finished plan TREE and also folds target lists and
// projections, which is not this round's scope and would change EXPLAIN output
// far beyond the quals. This folds one expression, at the qual sites, and
// leaves the late tree pass exactly as it was.
//
// Why the estimator needs this at all (measured, TPC-H): a restriction written
// `l_shipdate < DATE '1995-09-01' + INTERVAL '1 month'` estimates at
// selectivity 1.0 — `isConstExpr` (selectivity.go) sees a `*BinaryOp`, not a
// literal, so the clause contributes NOTHING — while the equivalent
// `< DATE '1995-10-01'` estimates correctly. PG never has this problem because
// it folds first. Note the same applies to plain numeric arithmetic such as
// TPC-H Q6's `l_discount BETWEEN 0.05 - 0.01 AND 0.05 + 0.01`, which is why
// this step moves estimates even before temporal literals are foldable
// (R44/K85: this is step A, and it is separately measurable from step B).
func foldQualConstants(e Expr, cat catalog.Catalog) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	out, err := foldValue(e, cat)
	if err != nil {
		return nil, err
	}
	return reduceQualConstArms(out), nil
}

// FoldConstantsIn is eval_const_expressions with the functions of cat.
func FoldConstantsIn(cat catalog.Catalog, e Expr) (Expr, error) { return foldValue(e, cat) }

// IsConst tells whether e is a constant for the planner.
func IsConst(e Expr) bool {
	_, ok := isConstForm(e)
	return ok
}

// checkLiterals reads the literals of an expression that is not planned: an invalid one is
// an error of the statement all the same.
func checkLiterals(e Expr, cat catalog.Catalog) (retErr error) {
	if e == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			fe, ok := r.(foldEvalPanic)
			if !ok {
				panic(r)
			}
			retErr = fe.err
		}
	}()
	(&folder{cat: cat}).readLiterals(e)
	return nil
}

// foldValue is foldQualConstants for an expression that is no condition.
func foldValue(e Expr, cat catalog.Catalog) (out Expr, retErr error) {
	defer func() {
		if r := recover(); r != nil {
			if fe, ok := r.(foldEvalPanic); ok {
				out, retErr = nil, fe.err
			} else {
				panic(r) // re-panic for unexpected panics
			}
		}
	}()
	if planStateOf(cat).schemaOnlyPlan() {
		(&folder{cat: cat}).readLiterals(e)
		return e, nil
	}
	return newFolder(cat).fold(e), nil
}

// reduceQualConstArms is the constant-input handling of PG's
// find_duplicate_ors in a WHERE qual (is_check = false; prepqual.c), which
// canonicalize_qual applies after eval_const_expressions. In a qual NULL acts
// as FALSE, so an OR drops its FALSE and NULL arms (a TRUE arm makes it
// TRUE, no arm left makes it FALSE) and an AND drops its TRUE arms (a FALSE
// or NULL arm makes it FALSE), at every AND / OR level from the top. Only the
// qual's own truth value is used — NOT and other operators are not entered —
// so the reduction cannot change which rows pass: `WHERE hundred = 3 OR
// NULL` is `WHERE hundred = 3`, and the index can serve it as PG's does
// (M0148-0001c3a2). An expression with nothing to reduce is returned as is.
func reduceQualConstArms(e Expr) Expr {
	b, ok := e.(*BinaryOp)
	if !ok || (b.Op != parser.OpAnd && b.Op != parser.OpOr) {
		return e
	}
	var arms []Expr
	var walk func(x Expr)
	walk = func(x Expr) {
		if xb, ok := x.(*BinaryOp); ok && xb.Op == b.Op {
			walk(xb.Left)
			walk(xb.Right)
			return
		}
		arms = append(arms, x)
	}
	walk(b)
	changed := false
	keep := make([]Expr, 0, len(arms))
	for _, arm := range arms {
		r := reduceQualConstArms(arm)
		if r != arm {
			changed = true
		}
		isNull, _ := constantNullness(r)
		bc, isBool := r.(*BooleanConst)
		switch {
		case b.Op == parser.OpOr && (isNull || (isBool && !bc.Value)):
			changed = true
			continue
		case b.Op == parser.OpOr && isBool && bc.Value:
			return r
		case b.Op == parser.OpAnd && isBool && bc.Value:
			changed = true
			continue
		case b.Op == parser.OpAnd && (isNull || isBool):
			return &BooleanConst{pos: b.pos, Value: false}
		}
		keep = append(keep, r)
	}
	if !changed {
		return e
	}
	if len(keep) == 0 {
		return &BooleanConst{pos: b.pos, Value: b.Op == parser.OpAnd}
	}
	out := keep[0]
	for _, k := range keep[1:] {
		out = &BinaryOp{pos: out.Pos(), Op: b.Op, Left: out, Right: k}
	}
	return out
}

func (f *folder) foldPlan(node Node) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *Filter:
		if n.Predicate != nil {
			if v := singleRowValues(n.Child); v != nil { // pull_up_simple_values, M0150-0147
				n.Predicate = pullUpValuesRow(n.Predicate, f.valuesRowLiterals(v), v.Output())
			}
			n.Predicate = f.fold(n.Predicate)
		}
		f.foldPlan(n.Child)
	case *Project:
		if v := singleRowValues(n.Child); v != nil { // pull_up_simple_values, M0150-0147
			lits, out := f.valuesRowLiterals(v), v.Output()
			for i := range n.orderBy {
				n.orderBy[i].Expr = pullUpValuesRow(n.orderBy[i].Expr, lits, out)
			}
			for i, t := range n.Targets {
				n.Targets[i] = pullUpValuesRow(t, lits, out)
			}
		}
		for i := range n.orderBy {
			n.orderBy[i].Expr = f.fold(n.orderBy[i].Expr)
		}
		for i, t := range n.Targets {
			n.Targets[i] = f.fold(t)
		}
		f.foldPlan(n.Child)
	case *Sort:
		for i, k := range n.Keys {
			n.Keys[i].Expr = f.fold(k.Expr)
		}
		f.foldPlan(n.Child)
	case *Limit:
		if n.Limit != nil {
			n.Limit = f.fold(n.Limit)
		}
		if n.Offset != nil {
			n.Offset = f.fold(n.Offset)
		}
		f.foldPlan(n.Child)
	case *Aggregate:
		// HAVING predicate is modelled as a Filter node wrapping Aggregate;
		// it will be folded when foldPlanConstantsInner visits that Filter node.
		for i, g := range n.GroupExprs {
			n.GroupExprs[i] = f.fold(g)
		}
		for i := range n.Written {
			n.Written[i].Expr = f.fold(n.Written[i].Expr)
		}
		for i, a := range n.Aggs {
			if f.literals {
				for _, e := range append(aggregateArgExprs(&a), a.Filter) {
					f.readLiterals(e)
				}
				continue
			}
			if a.Arg != nil {
				n.Aggs[i].Arg = f.fold(a.Arg)
			}
			if a.Arg2 != nil {
				n.Aggs[i].Arg2 = f.fold(a.Arg2)
			}
		}
		f.foldPlan(n.Child)
	case *Join:
		if n.LeftKey != nil {
			n.LeftKey = f.fold(n.LeftKey)
		}
		if n.RightKey != nil {
			n.RightKey = f.fold(n.RightKey)
		}
		if n.Predicate != nil {
			n.Predicate = f.fold(n.Predicate)
		}
		f.foldPlan(n.Left)
		f.foldPlan(n.Right)
	case *WindowAgg:
		f.foldPlan(n.Child)
	case *Gather:
		// C-19g's upper-rel-resident half: a Gather can be in the tree by the
		// time this pass runs, because the GROUP_AGG upper rel now chooses a
		// `Finalize -> Gather -> Partial` PATH during planning rather than
		// having one stamped on afterwards by `MaybeAddGather`. Without these
		// arms the fold stops at the Gather and the partial subtree keeps an
		// unfolded predicate — which is not merely cosmetic: EXPLAIN's `rows=`
		// is recomputed from the predicate, so TPC-H Q6 read `rows=53603`
		// against the folded plan's 2412 for the identical scan.
		f.foldPlan(n.Child)
	case *GatherMerge:
		f.foldPlan(n.Child)
	case *Distinct:
		f.foldPlan(n.Child)
	case *SeqScan, *IndexScan, *IndexOnlyScan, *Values, *WorkTableScan:
		// leaf nodes: nothing to fold
	case *ForeignScan:
		// FdwExprs belong to a decision the wrapper made already.
	case *GenerateSubscripts:
		n.ArrExpr = f.fold(n.ArrExpr)
		n.Dim = f.fold(n.Dim)
		if n.Reversed != nil {
			n.Reversed = f.fold(n.Reversed)
		}
	case *GenerateSeries:
		n.Start = f.fold(n.Start)
		n.Stop = f.fold(n.Stop)
		if n.Step != nil {
			n.Step = f.fold(n.Step)
		}
		if n.Zone != nil {
			n.Zone = f.fold(n.Zone)
		}
	case *FromUnnest:
		n.ArrExpr = f.fold(n.ArrExpr)
	case *PgInputErrorInfo:
		n.Value = f.fold(n.Value)
		n.Type = f.fold(n.Type)
	case *PgGetPublicationTables:
		for i := range n.Args {
			n.Args[i] = f.fold(n.Args[i])
		}
	case *PgAvailableWalSummaries:
		// no sub-expressions to fold
	case *PgGetSequenceData:
		for i := range n.Args {
			n.Args[i] = f.fold(n.Args[i])
		}
	case *PgWalSummaryContents:
		for i := range n.Args {
			n.Args[i] = f.fold(n.Args[i])
		}
	case *PgOptionsToTable:
		if n.Arg != nil {
			n.Arg = f.fold(n.Arg)
		}
	case *PgPartitionTree:
		if n.Arg != nil {
			n.Arg = f.fold(n.Arg)
		}
	case *VerifyHeapam:
		if n.Arg != nil {
			n.Arg = f.fold(n.Arg)
		}
		if n.CheckToast != nil {
			n.CheckToast = f.fold(n.CheckToast)
		}
		if n.StartBlock != nil {
			n.StartBlock = f.fold(n.StartBlock)
		}
		if n.EndBlock != nil {
			n.EndBlock = f.fold(n.EndBlock)
		}
	}
}

// ── Internal helpers ─────────────────────────────────────────────────────────

// tryFoldBinaryOp attempts to evaluate a binary operation whose operands have
// already been folded. Returns nil when the fold cannot be performed (e.g.,
// one operand is a non-literal ColumnRef).
// pgEpochUnix is 2000-01-01T00:00:00Z in Unix seconds — the origin
// `datetime.FormatTimestamp` counts micros from (postgresEpochJDate).
const pgEpochUnix int64 = 946684800

// tryFoldDateIntegerOp folds the date day-count operators over literals
// (M0146-0040): `date ± integer` (date_pli / date_mii) and `integer + date`
// (integer_pl_date) to a date literal, `date - date` (date_mi) to the integer
// day count — all four `provolatile = 'i'` on the PG 18.3 oracle, and folded
// by its eval_const_expressions (`'2001-07-15'::date + 30` renders
// `'2001-08-14'::date`). Same day arithmetic as the executor's
// addDateTimeInt / subDateDate. Infinite, BC or unparseable dates decline
// and stay for the executor.
func tryFoldDateIntegerOp(pos int, op parser.OpCode, l, r Expr) Expr {
	dateLit := func(e Expr) (time.Time, bool) {
		tl, ok := e.(*TypedStringLit)
		if !ok || strings.TrimSpace(tl.Type) != "date" {
			return time.Time{}, false
		}
		t, ok := parseTemporalLiteral(tl.Value)
		if !ok || t.Year() < 1 || t.Year() > 9999 {
			return time.Time{}, false
		}
		return t, true
	}
	asDate := func(t time.Time) Expr {
		if t.Year() < 1 || t.Year() > 9999 {
			return nil
		}
		return &TypedStringLit{pos: pos, Type: "date", Value: t.Format("2006-01-02")}
	}
	if t, ok := dateLit(l); ok {
		if n, isInt := r.(*IntegerConst); isInt {
			days := int(n.Value)
			if op == parser.OpSub {
				days = -days
			}
			return asDate(t.AddDate(0, 0, days))
		}
		if t2, ok2 := dateLit(r); ok2 && op == parser.OpSub {
			// Whole seconds: time.Time.Sub saturates at 292 years.
			return &IntegerConst{pos: pos, Value: (t.Unix() - t2.Unix()) / 86400}
		}
		return nil
	}
	if n, isInt := l.(*IntegerConst); isInt && op == parser.OpAdd {
		if t, ok := dateLit(r); ok {
			return asDate(t.AddDate(0, 0, int(n.Value)))
		}
	}
	return nil
}

// tryFoldTemporalBinaryOp folds `<date|timestamp literal> ± <interval literal>`
// into a single timestamp literal — R44/K83 step B.
//
// Why this is needed at all, measured on TPC-H at SF=1: writing a restriction
// as `l_shipdate < DATE '1995-09-01' + INTERVAL '1 month'` instead of the
// equivalent `< DATE '1995-10-01'` took the `lineitem` estimate from 78,680
// rows to 938,645 — exactly the parallel-divided full table, i.e. the clause
// contributed NOTHING, because `isConstExpr` (selectivity.go) sees a
// `*BinaryOp` rather than a literal. An 11.9x error from one missing fold.
// PG never has it: `eval_const_expressions` folds this in
// `preprocess_expression`, which is why PG's Q14 plan already renders
// `'1995-10-01 00:00:00'::timestamp`.
//
// SCOPE, and why there is no volatility lookup here. PG gates folding on
// `provolatile`, and goopg has NO `provolatile` index reachable from the
// optimizer (`IsStrictProc`'s generated map carries no volatility column, and
// `initdb`'s seed data cannot be imported — initdb -> executor -> optimizer
// would cycle). Rather than fold on an unverified guess, this handles ONE
// operator family whose immutability was checked directly against the live
// PG 18.3 oracle: `date + interval` is `date_pl_interval`, `provolatile='i'`.
// Both operands are literals, so no volatility can enter. **Broadening this
// beyond the temporal literals below REQUIRES generating a real
// `pgProcVolatileByOID` map first** — that is R44 §5a.1 and it is not done.
//
// Semantics follow the executor's `addTimeInterval` (`executor/expr.go`) so
// the planner and the executor cannot disagree about what the expression
// means: months and days go through `time.AddDate`, which carries year/month
// overflow the way `timestamp_pl_interval` does, then micros are added. That
// agreement is load-bearing — a divergence here would change ANSWERS, not
// just estimates (R44/K88).
//
// The result is spelled as a `timestamp`, matching PG's own rendering. The
// companion change is in `numericValue` (selectivity.go), whose `date` arm
// accepted ONLY "2006-01-02"; without widening it the folded literal would
// fail to parse against a `date` column's histogram and `bucketFraction`
// would fall back to a flat 0.5 — the fold would land the estimate within
// half a bucket instead of on it.
func tryFoldTemporalBinaryOp(pos int, op parser.OpCode, l, r Expr) Expr {
	if op != parser.OpAdd && op != parser.OpSub {
		return nil
	}
	if folded := tryFoldDateIntegerOp(pos, op, l, r); folded != nil {
		return folded
	}
	base, ok := l.(*TypedStringLit)
	if !ok {
		return nil
	}
	switch strings.TrimSpace(base.Type) {
	case "date", "timestamp", "timestamp without time zone":
	default:
		return nil
	}
	iv, ok := r.(*IntervalLit)
	if !ok {
		return nil
	}
	t, ok := parseTemporalLiteral(base.Value)
	if !ok {
		return nil
	}
	months, days, micros, ok := intervalComponents(iv)
	if !ok {
		return nil
	}
	if op == parser.OpSub {
		months, days, micros = -months, -days, -micros
	}
	res := t.AddDate(0, int(months), int(days)).Add(time.Duration(micros) * time.Microsecond)
	usec := (res.Unix()-pgEpochUnix)*1000000 + int64(res.Nanosecond())/1000
	return &TypedStringLit{pos: pos, Type: "timestamp", Value: datetime.FormatTimestamp(usec)}
}

// parseTemporalLiteral reads the spellings a `date`/`timestamp` literal can
// carry, in the same order `numericValue` accepts them.
func parseTemporalLiteral(s string) (time.Time, bool) {
	s = padISODateLiteral(s)
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// intervalComponents resolves an IntervalLit to (months, days, micros).
// Multi-field bodies are already decoded by the parser (`PreComputed`);
// the single-unit form goes back through the same parser entry point the
// analyzer used, so no interval grammar is duplicated here.
func intervalComponents(iv *IntervalLit) (months, days int32, micros int64, ok bool) {
	if iv.PreComputed {
		if intervalIsInfinite(iv.PreMonths, iv.PreDays, iv.PreMicros) {
			return 0, 0, 0, false
		}
		return iv.PreMonths, iv.PreDays, iv.PreMicros, true
	}
	if iv.Qualified || iv.HasPrec {
		// Trailing-qualifier / SECOND(p) forms truncate or round in ways
		// `evalIntervalLit` owns; declining keeps the planner from
		// disagreeing with the executor about the value.
		return 0, 0, 0, false
	}
	unit := iv.Unit
	if unit == "" {
		unit = "second"
	}
	mo, d, mu, parsed := parser.ParseIntervalBodyWithDefault(iv.Value, unit)
	if !parsed || intervalIsInfinite(mo, d, mu) {
		return 0, 0, 0, false
	}
	return mo, d, mu, true
}

// intervalIsInfinite reports the ±infinity sentinels, which the parser encodes
// as extreme component values (`parser.IntervalNoEnd*` / `IntervalNoBegin*`).
//
// These MUST decline. The executor implements them as sentinels
// (`addTimeInterval`'s IsIntervalNoBegin/NoEnd arms): the result is the
// same-signed infinite timestamp, and "infinity − infinity" is an ERROR.
// Folding them arithmetically instead yields a finite value — the first
// attempt at this fold produced `119521-07-18 06:23:01.689343` for
// `timestamp '2020-01-01' + interval 'infinity'`, i.e. a wrong ANSWER, not
// merely a wrong estimate. That is precisely the planner-vs-executor
// divergence R44/K88 predicted, and it was caught by
// TestTimestampIntervalInfinity / TestIsFiniteInfinity /
// TestTimestampSubInfinity rather than by review.
func intervalIsInfinite(months, days int32, micros int64) bool {
	return months == parser.IntervalNoEndMonths || months == parser.IntervalNoBeginMonths ||
		days == parser.IntervalNoEndDays || days == parser.IntervalNoBeginDays ||
		micros == parser.IntervalNoEndMicros || micros == parser.IntervalNoBeginMicros
}

func tryFoldBinaryOp(pos int, op parser.OpCode, l, r Expr) Expr {
	if folded := tryFoldTemporalBinaryOp(pos, op, l, r); folded != nil {
		return folded
	}
	if folded := simplifyBooleanEquality(pos, op, l, r); folded != nil {
		return folded
	}
	// Boolean short-circuit for AND/OR regardless of the other operand's type.
	switch op {
	case parser.OpAnd:
		if lb, ok := l.(*BooleanConst); ok {
			if !lb.Value {
				return &BooleanConst{pos: pos, Value: false} // FALSE AND x → FALSE
			}
			return r // TRUE AND x → x
		}
		if rb, ok := r.(*BooleanConst); ok {
			if !rb.Value {
				return &BooleanConst{pos: pos, Value: false} // x AND FALSE → FALSE
			}
			return l // x AND TRUE → x
		}
		// NULL AND FALSE → FALSE
		if _, ok := l.(*NullConst); ok {
			if rb, ok := r.(*BooleanConst); ok && !rb.Value {
				return &BooleanConst{pos: pos, Value: false}
			}
		}
		if _, ok := r.(*NullConst); ok {
			if lb, ok := l.(*BooleanConst); ok && !lb.Value {
				return &BooleanConst{pos: pos, Value: false}
			}
		}
	case parser.OpOr:
		if lb, ok := l.(*BooleanConst); ok {
			if lb.Value {
				return &BooleanConst{pos: pos, Value: true} // TRUE OR x → TRUE
			}
			return r // FALSE OR x → x
		}
		if rb, ok := r.(*BooleanConst); ok {
			if rb.Value {
				return &BooleanConst{pos: pos, Value: true} // x OR TRUE → TRUE
			}
			return l // x OR FALSE → x
		}
		// NULL OR TRUE → TRUE
		if _, ok := l.(*NullConst); ok {
			if rb, ok := r.(*BooleanConst); ok && rb.Value {
				return &BooleanConst{pos: pos, Value: true}
			}
		}
		if _, ok := r.(*NullConst); ok {
			if lb, ok := l.(*BooleanConst); ok && lb.Value {
				return &BooleanConst{pos: pos, Value: true}
			}
		}
	}
	// A NULL beside a non-constant arm of AND / OR does not decide the
	// result: `x OR NULL` is TRUE wherever x is, `x AND NULL` FALSE wherever
	// x is (three-valued logic; PG's simplify_or_arguments /
	// simplify_and_arguments keep the NULL arm). Only the strict-operator
	// propagation below may turn a NULL operand into a NULL result, and it
	// used to catch these too — `WHERE hundred = 3 OR NULL` folded to
	// `One-Time Filter: false` and returned no rows (M0148-0001c3a2).
	if op == parser.OpAnd || op == parser.OpOr {
		lNull, rNull := isNullConstExpr(l), isNullConstExpr(r)
		if lNull != rNull {
			return nil
		}
		if lNull {
			return &NullConst{pos: pos, Type: catalog.Type{Name: "bool"}}
		}
	}

	// `||` with an array operand is array_cat / array_append /
	// array_prepend, which are not strict: a NULL operand acts as an empty
	// array or a NULL element (M0146-0125). Leave it to the executor.
	if op == parser.OpConcat && (exprIsArrayTyped(l) || exprIsArrayTyped(r)) {
		return nil
	}
	// If either side is NULL and it's not AND/OR, the result is NULL.
	_, lNull := l.(*NullConst)
	_, rNull := r.(*NullConst)
	if lNull || rNull {
		return &NullConst{pos: pos, Type: foldedNullType(&BinaryOp{pos: pos, Op: op, Left: l, Right: r})}
	}

	// Both sides must be literals to fold.
	lv, lok := toLiteralValue(l)
	rv, rok := toLiteralValue(r)
	if !lok || !rok {
		return nil
	}
	result, err := evalLiteralBinary(pos, op, lv, rv)
	if err != nil {
		// Division by zero and integer overflow in constant expressions must
		// propagate to the planner immediately — matches PostgreSQL's behaviour of
		// not suppressing folding of potentially-reachable subexpressions (case.sql).
		// Other errors (type mismatch, unsupported op) are silently ignored and
		// the expression is left unfolded. M0097-0047.
		if err.Error() == "division by zero" {
			panic(foldEvalPanic{err: &PlanError{Code: "22012", Message: "division by zero"}})
		}
		if pe, ok := err.(*PlanError); ok && pe.Code == "22003" {
			panic(foldEvalPanic{err: pe})
		}
		return nil // silently skip: leave expression unfolded on type mismatch
	}
	return result
}

// negationOverflows reports the smallest number of int4 or int8 as the operand of a
// minus that no literal contains: doNegate reads `- -2147483648` as an int8.
func negationOverflows(x *UnaryOp, operand Expr) bool {
	ic, ok := operand.(*IntegerConst)
	if !ok || x.Op != parser.OpUnaryNeg || ic.Value != math.MinInt64 && (ic.Value != math.MinInt32 || ic.Wide) {
		return false
	}
	_, minus := x.Operand.(*UnaryOp)
	_, number := x.Operand.(*IntegerConst)
	return !minus && !number || ic.Value == math.MinInt64
}

// tryFoldUnaryOp attempts to evaluate a unary operation on a literal.
func tryFoldUnaryOp(pos int, op parser.OpCode, operand Expr) Expr {
	if _, ok := operand.(*NullConst); ok {
		return &NullConst{pos: pos, Type: foldedNullType(&UnaryOp{pos: pos, Op: op, Operand: operand})}
	}
	switch op {
	case parser.OpNot:
		if bc, ok := operand.(*BooleanConst); ok {
			return &BooleanConst{pos: pos, Value: !bc.Value}
		}
		// negate_clause (eval_const_expressions' NOT arm): NOT (NOT x) is x
		// in three-valued logic too; reached once simplifyBooleanEquality
		// turns `NOT a = false` into NOT (NOT a) (M0148-0001c3a5 (d)).
		if inner, ok := operand.(*UnaryOp); ok && inner.Op == parser.OpNot {
			return inner.Operand
		}
	case parser.OpUnaryNeg:
		if ic, ok := operand.(*IntegerConst); ok {
			// A literal operand is negated in place and typed by its new
			// value (gram.y doNegate, then make_const): `-2147483648` and
			// even `-(2147483648)` are int4. Only a constant folded from int8
			// arithmetic keeps int8 (int8um) (M0146-0062).
			return &IntegerConst{pos: pos, Value: -ic.Value, Wide: ic.Wide}
		}
		if nc, ok := operand.(*NumericConst); ok {
			if len(nc.Value) > 0 && nc.Value[0] == '-' {
				return &NumericConst{pos: pos, Value: nc.Value[1:]}
			}
			return &NumericConst{pos: pos, Value: "-" + nc.Value}
		}
	case parser.OpUnaryPos:
		if _, ok := operand.(*IntegerConst); ok {
			return operand
		}
		if _, ok := operand.(*NumericConst); ok {
			return operand
		}
	}
	return nil
}

// isNullConstExpr reports whether an already-folded expression is the NULL
// constant, seeing through the casts a typed NULL literal (`NULL::int`) leaves
// behind. (review/260831-2 OP2-1)
// Written with type assertions rather than a type switch on purpose: this is
// not a traversal over Expr, so it is not a member of the RC-1a walker class
// exprwalk_inventory_test.go pins (same resolution the *ColumnRef filters in
// bushy.go took).
func isNullConstExpr(e Expr) bool {
	for {
		if _, ok := e.(*NullConst); ok {
			return true
		}
		cast, ok := e.(*CastExpr)
		if !ok {
			return false
		}
		e = cast.Operand
	}
}

// isTextOrUnknownConst reports whether e is a string or NULL constant whose
// recorded type is text or unknown.
func isTextOrUnknownConst(e Expr) bool {
	var t catalog.Type
	if sc, ok := e.(*StringConst); ok {
		t = sc.Type
	} else if nc, ok := e.(*NullConst); ok {
		t = nc.Type
	} else {
		return false
	}
	return !t.IsArray && (t.Name == "text" || t.Name == UnknownTypeName)
}

// foldCase folds a CASE expression.
// Constant WHEN conditions are evaluated at plan time:
//   - WHEN FALSE → branch and its THEN are dropped (THEN is NOT folded)
//   - WHEN TRUE  → branch taken; subsequent branches dropped
//
// Critically, dead branches are NOT folded — this matches PostgreSQL's
// simplify_case_when_conditions: an unreachable THEN expression like 1/0 does
// not throw, but a THEN under a non-constant WHEN (potentially reachable) IS
// folded and may throw if it contains a constant evaluation error. M0097-0047.
func (f *folder) foldCase(x *CaseExpr) Expr {
	for _, w := range x.Whens { // also those of the arms that go
		f.readLiterals(w.When)
		f.readLiterals(w.Then)
	}
	f.readLiterals(x.Else)
	e := f.reduceCase(x)
	if s, ok := e.(*StringConst); ok && s.IsUntyped() && !s.BitString {
		if t := foldedNullType(x); t.Name == "text" && !t.IsArray {
			c := *s
			c.Type = t
			return &c
		}
	}
	return e
}

func (f *folder) reduceCase(x *CaseExpr) Expr {
	if x.Tests {
		return f.reduceTestedCase(x)
	}
	operand := f.fold(x.Operand)
	var newWhens []CaseWhen
	for _, w := range x.Whens {
		cond := f.fold(w.When)

		// ── Searched CASE (no operand) ────────────────────────────────────────
		// Check dead/live BEFORE folding the THEN body.
		if operand == nil {
			if isNull, _ := constantNullness(cond); isNull {
				continue
			}
			if bc, ok := cond.(*BooleanConst); ok {
				if !bc.Value {
					// WHEN FALSE: dead branch — do NOT fold the THEN body.
					// An unreachable 1/0 here must not throw.
					continue
				}
				// WHEN TRUE: fold THEN (it is definitely reachable).
				then := f.fold(w.Then)
				if len(newWhens) == 0 {
					return then
				}
				return &CaseExpr{pos: x.pos, Operand: nil, Whens: newWhens, Else: then}
			}
		}

		// ── Simple CASE (with operand) ────────────────────────────────────────
		// If both the operand and the WHEN value are literals, compare them now
		// to skip dead branches without folding their THEN body.
		if operand != nil {
			// A NULL operand makes EVERY branch dead: `CASE NULL WHEN x` tests
			// `NULL = x`, which is NULL, never true, for any x (including
			// `WHEN NULL`). toLiteralValue does not cover *NullConst, so
			// without this arm the shortcut below was skipped and every THEN
			// was folded as "potentially reachable" — turning
			// `CASE NULL::int WHEN 1 THEN 1/0 ELSE 42 END` into a plan-time
			// 22012 where PG returns 42. PG reaches the same outcome from the
			// other side: eval_const_expressions_mutator only takes the
			// constant-CASE path for a non-null Const arg
			// (postgres/src/backend/optimizer/util/clauses.c) and otherwise
			// leaves the dead THEN unevaluated. (review/260831-2 OP2-1)
			if isNullConstExpr(operand) {
				continue
			}
			if opLit, opOk := toLiteralValue(operand); opOk {
				if whenLit, wOk := toLiteralValue(cond); wOk {
					cmp, cerr := litCompare(opLit, whenLit)
					if cerr == nil {
						if cmp != 0 {
							// Dead branch: operand != WHEN value — do NOT fold THEN.
							continue
						}
						// Matching branch: fold THEN and terminate.
						then := f.fold(w.Then)
						if len(newWhens) == 0 {
							return then
						}
						return &CaseExpr{pos: x.pos, Operand: operand, Whens: newWhens, Else: then}
					}
				}
			}
		}

		// Non-dead / non-constant branch: fold THEN (it is potentially reachable).
		then := f.fold(w.Then)
		newWhens = append(newWhens, CaseWhen{When: cond, Then: then})
	}
	elseExpr := f.fold(x.Else)
	if len(newWhens) == 0 {
		// All branches were dead; return the ELSE.
		if elseExpr != nil {
			return elseExpr
		}
		return &NullConst{pos: x.pos, Type: foldedNullType(x)}
	}
	return &CaseExpr{pos: x.pos, Operand: operand, Whens: newWhens, Else: elseExpr, PlaceHolder: x.PlaceHolder}
}

// foldedNullType is the type of the NULL that e folds to
// (makeNullConst(result_type) in evaluate_function), zero when e's own type is
// not known for certain.
func foldedNullType(e Expr) catalog.Type {
	if b, ok := e.(*BinaryOp); ok {
		switch b.Op {
		case parser.OpConcat:
			if isTextOrUnknownConst(b.Left) && isTextOrUnknownConst(b.Right) {
				// unknown || unknown and text || unknown are both textcat.
				return catalog.Type{Name: "text"}
			}
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			return catalog.Type{Name: "bool"}
		}
	}
	if t, ok := ExprResultType(e); ok {
		return t
	}
	return catalog.Type{}
}

// literalValue holds the Go-native value of a planner literal expression.
type literalValue struct {
	kind   string // "int", "str", "num", "bool"
	intV   int64
	int8   bool // an "int" typed int8 (IntegerConstIsInt8), else int4
	strV   string
	boolV  bool
	numStr string // raw decimal text for KindNumeric
}

// toLiteralValue extracts a Go-native value from a planner literal expression.
// Returns (lv, true) on success, (zero, false) when e is not a foldable literal.
func toLiteralValue(e Expr) (literalValue, bool) {
	switch x := e.(type) {
	case *IntegerConst:
		return literalValue{kind: "int", intV: x.Value, int8: IntegerConstIsInt8(x)}, true
	case *StringConst:
		return literalValue{kind: "str", strV: x.Value}, true
	case *NumericConst:
		return literalValue{kind: "num", numStr: x.Value}, true
	case *BooleanConst:
		return literalValue{kind: "bool", boolV: x.Value}, true
	}
	return literalValue{}, false
}

// evalLiteralBinary evaluates a binary operator over two literal values and
// returns the result as a planner literal expression. Returns an error when
// the types are incompatible with the operator.
func evalLiteralBinary(pos int, op parser.OpCode, l, r literalValue) (Expr, error) {
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		return evalArith(pos, op, l, r)
	case parser.OpConcat:
		if l.kind == "str" && r.kind == "str" {
			// textcat's result is text, not unknown: beside a bpchar column it
			// must keep its trailing blanks.
			return &StringConst{pos: pos, Value: l.strV + r.strV, Type: catalog.Type{Name: "text"}}, nil
		}
		return nil, fmt.Errorf("|| requires string operands")
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpGt, parser.OpLe, parser.OpGe:
		cmp, err := litCompare(l, r)
		if err != nil {
			return nil, err
		}
		return &BooleanConst{pos: pos, Value: cmpResult(op, cmp)}, nil
	case parser.OpAnd:
		if l.kind == "bool" && r.kind == "bool" {
			return &BooleanConst{pos: pos, Value: l.boolV && r.boolV}, nil
		}
		return nil, fmt.Errorf("AND requires boolean operands")
	case parser.OpOr:
		if l.kind == "bool" && r.kind == "bool" {
			return &BooleanConst{pos: pos, Value: l.boolV || r.boolV}, nil
		}
		return nil, fmt.Errorf("OR requires boolean operands")
	}
	return nil, fmt.Errorf("unsupported operator %s", op)
}

func evalArith(pos int, op parser.OpCode, l, r literalValue) (Expr, error) {
	// Promote both sides: int×int stays int; anything with num → numeric.
	if l.kind == "int" && r.kind == "int" {
		a, b := l.intV, r.intV
		// M0146-0062: int4 op int4 is int4 (int4pl, int4mul, ...), which
		// raises `integer out of range` past 32 bits; an int8 operand makes
		// it int8, and the folded constant keeps that type (Wide).
		wide := l.int8 || r.int8
		out, err := evalIntArith(pos, op, a, b)
		if err != nil || out == nil {
			return out, err
		}
		if ic, ok := out.(*IntegerConst); ok {
			if !wide && (ic.Value < -2147483648 || ic.Value > 2147483647) {
				return nil, &PlanError{Code: "22003", Message: "integer out of range"}
			}
			ic.Wide = wide
		}
		return out, nil
	}
	return evalArithNumeric(pos, op, l, r)
}

// evalIntArith is evalArith's int64 arithmetic: bigint range checks only.
func evalIntArith(pos int, op parser.OpCode, a, b int64) (Expr, error) {
	{
		switch op {
		case parser.OpAdd:
			r := a + b
			if (a^r)&(b^r) < 0 {
				return nil, &PlanError{Code: "22003", Message: "bigint out of range"}
			}
			return &IntegerConst{pos: pos, Value: r}, nil
		case parser.OpSub:
			r := a - b
			if (a^b)&(a^r) < 0 {
				return nil, &PlanError{Code: "22003", Message: "bigint out of range"}
			}
			return &IntegerConst{pos: pos, Value: r}, nil
		case parser.OpMul:
			r := a * b
			if a != 0 && b != 0 {
				if a == math.MinInt64 || b == math.MinInt64 {
					if a != 1 && b != 1 {
						return nil, &PlanError{Code: "22003", Message: "bigint out of range"}
					}
				} else if r/a != b {
					return nil, &PlanError{Code: "22003", Message: "bigint out of range"}
				}
			}
			return &IntegerConst{pos: pos, Value: r}, nil
		case parser.OpDiv:
			if b == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			if a == math.MinInt64 && b == -1 {
				return nil, &PlanError{Code: "22003", Message: "bigint out of range"}
			}
			return &IntegerConst{pos: pos, Value: a / b}, nil
		case parser.OpMod:
			if b == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			return &IntegerConst{pos: pos, Value: a % b}, nil
		}
	}
	return nil, nil
}

// evalArithNumeric folds arithmetic with at least one numeric operand.
func evalArithNumeric(pos int, op parser.OpCode, l, r literalValue) (Expr, error) {
	// At least one numeric: promote both to decimal strings and fold with
	// PG's numeric arithmetic (numeric_add/sub/mul/div: exact decimal, with
	// add_var's max scale, mul_var's summed scale and div_var's
	// select_div_scale). A float64 fold returned 0.1+0.2 as
	// 0.30000000000000004 and 1.0/3 as 0.3333333333333333 (M0146-0041).
	ls, rs, err := toDecimalStrings(l, r)
	if err != nil {
		return nil, err
	}
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
	default:
		return nil, fmt.Errorf("unsupported numeric op %s", op)
	}
	if NumericArith == nil {
		// No numeric implementation registered (an optimizer-only
		// binary or test): leave the expression for the executor.
		return nil, fmt.Errorf("numeric folding unavailable")
	}
	out, err := NumericArith(op, ls, rs)
	if err != nil {
		return nil, err
	}
	return &NumericConst{pos: pos, Value: out}, nil
}

// NumericArith evaluates `l op r` over two numeric literal texts with
// PostgreSQL's numeric semantics and returns the result's numeric_out text.
// The executor owns numeric arithmetic and registers it here at init (the
// optimizer cannot import the executor); a nil hook leaves numeric constant
// expressions unfolded. A division by zero must come back as an error whose
// text is "division by zero", which the fold caller raises as 22012.
var NumericArith func(op parser.OpCode, l, r string) (string, error)

func toDecimalStrings(l, r literalValue) (string, string, error) {
	toString := func(v literalValue) (string, error) {
		switch v.kind {
		case "int":
			return strconv.FormatInt(v.intV, 10), nil
		case "num":
			return v.numStr, nil
		}
		return "", fmt.Errorf("cannot promote %s to numeric", v.kind)
	}
	ls, err := toString(l)
	if err != nil {
		return "", "", err
	}
	rs, err := toString(r)
	if err != nil {
		return "", "", err
	}
	return ls, rs, nil
}

// litCompare compares two literal values. Returns -1 / 0 / +1.
func litCompare(l, r literalValue) (int, error) {
	// Same kind: direct comparison.
	switch l.kind {
	case "int":
		if r.kind == "int" {
			return cmpI64(l.intV, r.intV), nil
		}
		if r.kind == "num" {
			return cmpNumericText(strconv.FormatInt(l.intV, 10), r.numStr)
		}
	case "num":
		ls := l.numStr
		rs := r.numStr
		if r.kind == "int" {
			rs = strconv.FormatInt(r.intV, 10)
		}
		if r.kind != "num" && r.kind != "int" {
			return 0, fmt.Errorf("cannot compare numeric with %s", r.kind)
		}
		return cmpNumericText(ls, rs)
	case "str":
		if r.kind != "str" {
			return 0, fmt.Errorf("cannot compare string with %s", r.kind)
		}
		if l.strV < r.strV {
			return -1, nil
		} else if l.strV > r.strV {
			return 1, nil
		}
		return 0, nil
	case "bool":
		if r.kind != "bool" {
			return 0, fmt.Errorf("cannot compare bool with %s", r.kind)
		}
		if l.boolV == r.boolV {
			return 0, nil
		} else if !l.boolV {
			return -1, nil
		}
		return 1, nil
	}
	return 0, fmt.Errorf("cannot compare %s with %s", l.kind, r.kind)
}

// cmpNumericText compares two numeric literal texts by exact value (PG's
// cmp_numerics); a float64 comparison folded 1.00000000000000000001 > 1 to
// false (M0146-0041).
func cmpNumericText(a, b string) (int, error) {
	ar, ok := new(big.Rat).SetString(a)
	if !ok {
		return 0, fmt.Errorf("invalid numeric literal %q", a)
	}
	br, ok := new(big.Rat).SetString(b)
	if !ok {
		return 0, fmt.Errorf("invalid numeric literal %q", b)
	}
	return ar.Cmp(br), nil
}

func cmpI64(a, b int64) int {
	if a < b {
		return -1
	} else if a > b {
		return 1
	}
	return 0
}

func cmpResult(op parser.OpCode, cmp int) bool {
	switch op {
	case parser.OpEq:
		return cmp == 0
	case parser.OpNe:
		return cmp != 0
	case parser.OpLt:
		return cmp < 0
	case parser.OpGt:
		return cmp > 0
	case parser.OpLe:
		return cmp <= 0
	case parser.OpGe:
		return cmp >= 0
	}
	return false
}

// EvalConstFunc evaluates a built-in function call whose arguments are all
// literals and returns the result's output text under resultType, or false
// when it cannot (an evaluation error, a NULL result, a Datum that does not
// round-trip as resultType's literal). The executor owns function evaluation
// and registers it at init (the optimizer cannot import the executor); a nil
// hook leaves every call unfolded. M0146-0123.
var EvalConstFunc func(fc *FuncCall, resultType string) (string, bool)

// tryFoldFuncCall is the evaluate_function half of eval_const_expressions'
// simplify_function (clauses.c): a call of an IMMUTABLE, non-set-returning
// plain function whose arguments are all non-null constants is replaced by a
// Const holding its result — `abs(-1)` plans as `1`, `upper('x')` as
// `'X'::text`, `length('abc') = 3` as `true`. The overload is the one the
// arguments' exact types select from the PG 18.3 pg_proc seed
// (LookupProcForNode), and its own provolatile / proretset / prokind decide
// (ProcIsFoldable) — `length(text)` folds although `length(bytea, name)` is
// stable.
//
// Bounds of this slice (deferral ledger M0146-0123): the result must be an
// integer, numeric, bool or text type — the types whose goopg Datum
// round-trips exactly through the literal node, so folding cannot change a
// query's result; an evaluation error or a NULL result leaves the call for
// run time (PG raises the error at plan time and folds a strict call over a
// NULL argument to a NULL Const).
func tryFoldFuncCall(x *FuncCall) Expr {
	if EvalConstFunc == nil || x.Op != nil || x.Star || x.Variadic || x.Distinct || x.ReturnType != "" ||
		strings.Contains(x.Name, ".") || x.Name == FieldSelectFuncName || x.Name == TupleHeaderFuncName {
		return nil
	}
	argOIDs := make([]uint32, 0, len(x.Args))
	for _, a := range x.Args {
		if _, param := a.(*ParamRef); param || !isPlainConstantBound(a) {
			return nil
		}
		at, ok := ExprResultType(a)
		if !ok {
			return nil
		}
		oid, ok := exactTypeOID(at)
		if !ok {
			return nil
		}
		argOIDs = append(argOIDs, oid)
	}
	funcid, ok := catalog.LookupProcForNode(strings.ToLower(x.Name), argOIDs)
	if !ok || !catalog.ProcIsFoldable(funcid) {
		return nil
	}
	retOID, ok := catalog.ProcResultType(funcid)
	if !ok {
		return nil
	}
	ret := builtinTypeName(retOID)
	switch ret {
	case "int2", "int4", "int8", "numeric", "bool", "text", "varchar":
	default:
		return nil
	}
	text, ok := EvalConstFunc(x, ret)
	if !ok {
		return nil
	}
	switch ret {
	case "int4", "int8":
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil
		}
		return &IntegerConst{pos: x.pos, Value: n, Wide: ret == "int8"}
	case "numeric":
		return &NumericConst{pos: x.pos, Value: text}
	case "bool":
		return &BooleanConst{pos: x.pos, Value: text == "true"}
	}
	return &TypedStringLit{pos: x.pos, Type: ret, Value: text}
}

// constantNullness reports whether e is a constant and, if so, whether it is
// NULL. A typed NULL (`NULL::int`, a CastExpr over NullConst) is a NULL
// Const in PG too; a ParamRef is not a constant at plan time.
func constantNullness(e Expr) (isNull, ok bool) {
	// eval_const_expressions never folds a CoerceToDomain with constraints:
	// the value's CHECK / NOT NULL must still run (M0150-0161).
	if hasDomainCoercion(e) {
		return false, false
	}
	if isNullConstExpr(e) {
		return true, true
	}
	if c, cast := e.(*CastExpr); cast && isNullConstExpr(c.Operand) {
		return true, true
	}
	if _, param := e.(*ParamRef); param || !isPlainConstantBound(e) {
		return false, false
	}
	return false, true
}

// foldBooleanTest is eval_const_expressions' T_BooleanTest arm (clauses.c): a
// BooleanTest over a Const evaluates to a bool Const (`true IS NOT TRUE` is
// false, `NULL::bool IS UNKNOWN` true). Same truth table as the executor's
// IsBoolExpr arm.
func foldBooleanTest(x *IsBoolExpr, operand Expr) Expr {
	isNull, ok := constantNullness(operand)
	if !ok {
		return nil
	}
	var v bool
	if !isNull {
		b, isBool := operand.(*BooleanConst)
		if !isBool {
			return nil
		}
		v = b.Value
	}
	var result bool
	switch {
	case x.TestTrue:
		result = !isNull && v
	case x.TestFalse:
		result = !isNull && !v
	default:
		result = isNull
	}
	if x.Negated {
		result = !result
	}
	return &BooleanConst{pos: x.pos, Value: result}
}

// simplifyConditionalCall is eval_const_expressions' CoalesceExpr,
// NullIfExpr and MinMaxExpr arms (clauses.c) for goopg's FuncCall spelling of
// COALESCE / NULLIF / GREATEST / LEAST (M0146-0124), over already-folded
// arguments:
//
//   - COALESCE drops NULL constants; a non-null constant ends the list — it
//     IS the result when nothing precedes it, otherwise the later arguments
//     are unreachable and dropped. `COALESCE(NULL, b, NULL, 7)` plans as
//     `COALESCE(b, 7)`, `COALESCE(4, b)` as `4`.
//   - NULLIF over two constants that differ is its first argument.
//   - GREATEST / LEAST over constants is the extreme non-null one.
//
// PG's arguments were coerced to the expression's common type by parse
// analysis; goopg's are not, so every arm declines unless all non-null
// arguments carry the same exact type (no untyped string literal) — then the
// kept argument already has the result type and folding cannot change a
// value or a column type. Returns nil when nothing changes.
func simplifyConditionalCall(x *FuncCall) Expr {
	name := strings.ToLower(x.Name)
	switch name {
	case "coalesce", "nullif", "greatest", "least":
	default:
		return nil
	}
	if x.Star || x.Variadic || x.Distinct || len(x.Args) == 0 || !conditionalArgsShareType(x.Args) {
		return nil
	}
	switch name {
	case "coalesce":
		var kept []Expr
		for _, a := range x.Args {
			isNull, isConst := constantNullness(a)
			if isConst && isNull {
				continue
			}
			if isConst {
				if len(kept) == 0 {
					return a
				}
				kept = append(kept, a)
				break
			}
			kept = append(kept, a)
		}
		// All-NULL folds to a NULL Const of the COALESCE's type, which
		// goopg's untyped NullConst cannot carry (ledgered).
		if len(kept) == 0 || len(kept) == len(x.Args) {
			return nil
		}
		return x.withArgs(kept)
	case "nullif":
		if len(x.Args) != 2 {
			return nil
		}
		// An untyped NULL first argument has no type to keep.
		if _, bare := x.Args[0].(*NullConst); bare {
			return nil
		}
		allConst := true
		for _, a := range x.Args {
			isNull, isConst := constantNullness(a)
			if isConst && isNull {
				// "If either argument is NULL they can't be equal."
				return x.Args[0]
			}
			allConst = allConst && isConst
		}
		if !allConst {
			return nil
		}
		eq, ok := tryFoldBinaryOp(x.pos, parser.OpEq, x.Args[0], x.Args[1]).(*BooleanConst)
		if !ok {
			return nil
		}
		if !eq.Value {
			return x.Args[0]
		}
		// Equal: a NULL of the first argument's type. A non-explicit cast
		// over NULL is goopg's typed NULL Const.
		t, ok := ExprResultType(x.Args[0])
		if !ok || t.IsArray {
			return nil
		}
		return &CastExpr{pos: x.pos, Operand: &NullConst{pos: x.pos, Type: unknownType()}, TargetType: t.Name}
	}
	op := parser.OpGt
	if name == "least" {
		op = parser.OpLt
	}
	var best Expr
	for _, a := range x.Args {
		isNull, isConst := constantNullness(a)
		if !isConst {
			return nil
		}
		if isNull {
			continue
		}
		if best == nil {
			best = a
			continue
		}
		better, ok := tryFoldBinaryOp(x.pos, op, a, best).(*BooleanConst)
		if !ok {
			return nil
		}
		if better.Value {
			best = a
		}
	}
	return best
}

// conditionalArgsShareType reports whether every argument that is not a NULL
// constant has one exact resolved type and none is an untyped string
// literal.
func conditionalArgsShareType(args []Expr) bool {
	var want catalog.Type
	seen := false
	for _, a := range args {
		if isNull, isConst := constantNullness(a); isConst && isNull {
			continue
		}
		if _, untyped := a.(*StringConst); untyped {
			return false
		}
		t, ok := ExprResultType(a)
		if !ok {
			return false
		}
		if !seen {
			want, seen = t, true
			continue
		}
		if t.Name != want.Name || t.IsArray != want.IsArray {
			return false
		}
	}
	return seen
}

// exprIsArrayTyped reports an operand whose resolved type is an array.
func exprIsArrayTyped(e Expr) bool {
	t, ok := ExprResultType(e)
	if !ok {
		return false
	}
	name := t.Name
	return t.IsArray || strings.HasSuffix(name, "]") || strings.HasPrefix(name, "_")
}

// simplifyBooleanEquality is eval_const_expressions'
// simplify_boolean_equality (clauses.c) over a boolean column: `b = true`
// and `b <> false` become `b`, `b = false` and `b <> true` become `NOT b`
// (either operand order). The forms agree on every input, NULL included.
// PG prints the simplified clause (`Filter: b`) and prices it with
// boolvarsel (M0148-0001c3a5 (d)). Only a bare boolean column is taken:
// that is the shape whose type is known here without type inference.
func simplifyBooleanEquality(pos int, op parser.OpCode, l, r Expr) Expr {
	if op != parser.OpEq && op != parser.OpNe {
		return nil
	}
	isBoolCol := func(e Expr) bool {
		cr, ok := e.(*ColumnRef)
		return ok && !cr.Type.IsArray && (cr.Type.Name == "bool" || cr.Type.Name == "boolean")
	}
	var col Expr
	var val bool
	if c, ok := r.(*BooleanConst); ok && isBoolCol(l) {
		col, val = l, c.Value
	} else if c, ok := l.(*BooleanConst); ok && isBoolCol(r) {
		col, val = r, c.Value
	} else {
		return nil
	}
	if (op == parser.OpEq) == val {
		return col
	}
	return &UnaryOp{pos: pos, Op: parser.OpNot, Operand: col}
}


// hasDomainCoercion reports a cast to a domain anywhere in e (CastExpr with
// DomainBase set): its value must be computed for the domain's constraints.
func hasDomainCoercion(e Expr) bool {
	found := false
	walkExprTree(e, func(x Expr) {
		if c, ok := x.(*CastExpr); ok && c.DomainBase != "" {
			found = true
		}
	})
	return found
}
