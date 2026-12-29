package optimizer

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// minArraySizeForHashedSAOP is clauses.c's MIN_ARRAY_SIZE_FOR_HASHED_SAOP: an
// `x = ANY (list of constants)` of at least this many elements is evaluated
// through a hash table built at startup.
const minArraySizeForHashedSAOP = 9

// defaultArrayLength is estimate_array_length's answer when the array's size
// cannot be seen (selfuncs.c: "otherwise, make a guess" = 10).
const defaultArrayLength = 10

// qualEvalOps is cost_qual_eval (costsize.c) for one expression, in units of
// cpu_operator_cost: the startup part and the part paid on every evaluation.
//
// It ports cost_qual_eval_walker's charges for the node kinds goopg's
// expressions carry. Each operator and function call costs its procost, which
// is 1 for the built-ins goopg prices. AND, OR, NOT, CASE, NULL and boolean
// tests, column references and constants are free; their operands are still
// walked. An `x = ANY (list)` is a ScalarArrayOpExpr: half the list per
// evaluation when linear, or one hash plus one comparison per evaluation with
// the hash table built at startup once the list reaches
// MIN_ARRAY_SIZE_FOR_HASHED_SAOP constants. A sublink is priced by
// subPlanCostOps (cost_subplan) once its plan exists; an unplanned one costs 1.
//
// The walk is walkExprRefs' exhaustive one (sublink bodies are other scopes
// and are not entered); an expression type it does not know aborts the walk
// and the count gathered so far stands.
//
// A cast costs what castOps says.
func qualEvalOps(e Expr) (startup, perTuple float64) {
	return qualEvalOpsPriced(e, true)
}

// qualEvalOpsPriced is qualEvalOps with the sublinks' own plan costs left
// out when priceSublinks is false: the comparison an IN sublink performs
// still counts, but the SubPlan's per-call cost is the caller's to charge
// (joinQualPerTuple prices correlated SubPlans through subPlanJoinQualOps).
func qualEvalOpsPriced(e Expr, priceSublinks bool) (startup, perTuple float64) {
	walkExprRefs(e, scopeSignal, exprVisitor{Visit: func(x Expr) bool {
		switch n := x.(type) {
		case *BinaryOp:
			if n.Op != parser.OpAnd && n.Op != parser.OpOr {
				perTuple++
				perTuple += implicitNumericCoercionOps(n.Left, n.Right)
				if l, ok := n.Left.(*FuncCall); ok && l.Name == "row" && len(l.Args) > 1 {
					if r, ok := n.Right.(*FuncCall); ok && r.Name == "row" {
						perTuple += float64(len(l.Args) - 1) // a RowCompareExpr: one operator per pair
					}
				}
			}
		case *CastExpr:
			perTuple += castOps(n)
		case *UnaryOp:
			if n.Op != parser.OpNot {
				perTuple++
			}
		case *FuncCall:
			cost := 1.0
			if n.Op != nil {
				cost = n.Op.Cost
			} else if n.RoutineOID != 0 {
				cost = n.Cost
			} else if textSearchConversion(n.Name) {
				cost = 100
			} else {
				switch strings.ToLower(n.Name) {
				case "coalesce", "row", "array_construct", "array_subscript", "array_slice", HstoreFetchFunc, JSONBFetchFunc, FieldSelectFuncName:
					cost = 0 // no functions in PostgreSQL, so cost_qual_eval_walker has no charge
				}
			}
			perTuple += cost + argCastOps(n)
		case *ExtractExpr:
			perTuple++
		case *CaseExpr:
			if n.Operand != nil && !n.Tests {
				for _, w := range n.Whens { // CASE x WHEN v is x = v
					perTuple += 1 + implicitNumericCoercionOps(n.Operand, w.When)
				}
			}
		case *IsDistinctFromExpr:
			perTuple++
		case *InExpr:
			if n.Plan != nil {
				// The test expression's comparison, then the SubPlan.
				perTuple++
				if !priceSublinks {
					return true
				}
				// M0146-0019a: an uncorrelated hashable ANY is a hashed
				// SubPlan (build_subplan sets useHashTable): cost_subplan
				// charges the plan's total plus cpu_operator_cost per row
				// once, to load the table, and nothing per evaluation beyond
				// the comparison counted above.
				if inSubPlanHashed(n) {
					pc := legacyDisplayCostOf(n.Plan)
					startup += (pc.TotalCost + pgBootCPUOperatorCost*pc.PlanRows) / pgBootCPUOperatorCost
					return true
				}
				s, p := anySubPlanCostOps(n)
				startup += s
				perTuple += p
				return true
			}
			if n.Subquery != nil {
				perTuple++
				return true
			}
			length := len(estimatedElements(n))
			if length == 0 || runtimeArrayOperand(n) {
				length = defaultArrayLength
			}
			if length >= minArraySizeForHashedSAOP && allConstExprs(n.List) {
				startup += float64(length)
				perTuple += 2
				return true
			}
			perTuple += 0.5 * float64(length)
		case *SubqueryExpr:
			if priceSublinks {
				s, p := subPlanCostOps(n.Plan, sublinkExpr, len(n.ParParam) > 0)
				startup += s
				perTuple += p
			}
		case *ArraySubqueryExpr:
			if priceSublinks {
				s, p := subPlanCostOps(n.Plan, sublinkExpr, len(n.ParParam) > 0)
				startup += s
				perTuple += p
			}
		case *ExistsExpr:
			if priceSublinks {
				s, p := subPlanCostOps(n.Plan, sublinkExists, len(n.ParParam) > 0)
				startup += s
				perTuple += p
			}
		}
		return true
	}})
	return startup, perTuple
}

// conjunctsEvalOps sums qualEvalOps over a conjunct list.
func conjunctsEvalOps(conjuncts []Expr) (startup, perTuple float64) {
	for _, c := range conjuncts {
		s, p := qualEvalOps(c)
		startup += s
		perTuple += p
	}
	return startup, perTuple
}

// M0146-0228 slice 2: cost_qual_eval prices a coercion by the function
// that performs it. Among the numeric family (int2, int4, int8, float4,
// float8, numeric) every pg_cast entry is a function cast (castmethod 'f')
// whose function has procost 1: int4_numeric, i4tod, numeric_float8, int48,
// ... Constant operands are pre-coerced by eval_const_expressions and cost
// nothing at run time.

// numericFamily classifies a type for operator resolution: 1 integer,
// 2 float, 3 numeric, 0 anything else.
func numericFamily(t string) int {
	switch t {
	case "int2", "int4", "int8", "int", "smallint", "integer", "bigint":
		return 1
	case "float4", "float8", "real", "double precision":
		return 2
	case "numeric", "decimal":
		return 3
	}
	return 0
}

// implicitNumericCoercionOps is the implicit cast PG's operator resolution
// inserts for a binary operator over two numeric-family operands of
// different classes. Cross-type operators exist within the integers
// (int48mul, int24eq) and within the floats (float84mul), so those need no
// cast. Integer against numeric resolves to the numeric operator over
// int4_numeric(x); integer against float to the float8 operator over i4tod(x);
// numeric against float to the float8 operator over numeric_float8(x), since
// numeric→float8 is the implicit direction. One function call, procost 1, for
// a non-constant coerced operand.
func implicitNumericCoercionOps(l, r Expr) float64 {
	lt, lok := ExprResultType(l)
	rt, rok := ExprResultType(r)
	if !lok || !rok || lt.IsArray || rt.IsArray {
		return 0
	}
	lf, rf := numericFamily(lt.Name), numericFamily(rt.Name)
	if lf == 0 || rf == 0 || lf == rf {
		return 0
	}
	// The operand converted: the integer side against numeric or float, the
	// numeric side against float.
	coerced := l
	switch {
	case lf == 1:
		coerced = l
	case rf == 1:
		coerced = r
	case lf == 3:
		coerced = l
	default:
		coerced = r
	}
	if isPlanTimeConst(coerced) {
		return 0
	}
	return 1
}

// castOps prices a CastExpr by the way find_coercion_pathway takes: a function
// call costs 1, two for a cast that goes through the text of the value, and a
// relabelled value costs nothing, like a constant, which is folded.
func castOps(c *CastExpr) float64 {
	if c == nil || c.Operand == nil || isPlanTimeConst(c.Operand) {
		return 0
	}
	src := c.SourceType
	if src == "" || src == "unknown" {
		t, ok := ExprResultType(c.Operand)
		if !ok || t.IsArray {
			return 0
		}
		src = t.Name
	}
	path, _ := builtinTypes().FindCoercionPathway(catalog.TypeNameToOID(strings.ToLower(c.TargetType)),
		catalog.TypeNameToOID(strings.ToLower(src)), parsefunc.CoerceExplicit)
	switch path {
	case parsefunc.PathFunc:
		return 1
	case parsefunc.PathViaIO:
		return 2
	}
	return 0
}

// argCastTypes keeps what ImplicitArgTypes returns for a built-in function by its
// name and the OIDs of the types of the arguments.
var argCastTypes sync.Map

// argCastOps prices the casts that parse analysis puts around the arguments of a
// built-in function, which goopg's expressions do not have.
func argCastOps(f *FuncCall) (ops float64) {
	if f.RoutineOID != 0 || f.Op != nil || f.Cast != nil || f.Variadic || f.Math != nil && f.Math.Coercion {
		return 0
	}
	if !slices.ContainsFunc(f.Args, func(a Expr) bool { return !isPlanTimeConst(a) }) {
		return 0
	}
	name := strings.ToLower(f.Name)
	key := name
	for _, a := range f.Args {
		t := typeOrZero(builtinTypes(), a)
		if t == 0 || t >= parsefunc.FirstGenbkiObjectID {
			return 0
		}
		key += "," + strconv.FormatUint(uint64(t), 10)
	}
	types, ok := argCastTypes.Load(key)
	if !ok {
		types, _ = argCastTypes.LoadOrStore(key, ImplicitArgTypes(nil, name, f.Args, nil))
	}
	for i, typ := range types.([]string) {
		if typ != "" && !strings.HasSuffix(typ, "[]") {
			ops += castOps(&CastExpr{Operand: f.Args[i], TargetType: typ})
		}
	}
	return ops
}

var builtinTypes = sync.OnceValue(func() *parsefunc.Catalog { return parsefunc.NewCatalog(nil) })

// isPlanTimeConst reports whether eval_const_expressions folds e to a
// constant: no column, parameter or function call anywhere in it, and no
// sublink (scopeVeto). An expression the walker cannot enumerate aborts the
// walk and reads as not constant, so it is still priced.
func isPlanTimeConst(e Expr) bool {
	if e == nil {
		return true
	}
	constant := true
	walked := walkExprRefs(e, scopeVeto, exprVisitor{Visit: func(x Expr) bool {
		switch x.(type) {
		case *ColumnRef, *OuterColumnRef, *ParamRef, *FuncCall:
			constant = false
			return false
		}
		return true
	}})
	return walked && constant
}

// arrayOfUnknownLength reports an array that is made at run time.
func arrayOfUnknownLength(e Expr) bool {
	if _, ok := e.(*ArraySubqueryExpr); ok {
		return true
	}
	t, ok := ExprResultType(e)
	return ok && t.IsArray && !isPlanTimeConst(e)
}

func allConstExprs(es []Expr) bool {
	for _, e := range es {
		switch e.(type) {
		case *IntegerConst, *StringConst, *NumericConst, *BooleanConst, *NullConst, *TypedStringLit:
		default:
			return false
		}
	}
	return len(es) > 0
}

// indexClausesEvalOps is the qual cost of the restriction conjuncts an index
// path consumes as index quals: cost_index's qpquals are the baserestrictinfo
// minus these (costsize.c), so a scan's qual cost less theirs is what the heap
// tuples still pay.
func indexClausesEvalOps(clauses []indexPathClause) float64 {
	var ops float64
	for _, c := range clauses {
		tested := c.local
		if tested != nil {
			if tested = testedByIndex(tested); tested == nil {
				continue // the match is tested too
			}
		}
		_, p := qualEvalOps(tested)
		ops += p
		// M0148-0001c3a4 (i): the column quals merged into an array are
		// index quals too, not qpquals.
		for _, q := range c.saopColQuals {
			_, p := qualEvalOps(q.local)
			ops += p
		}
	}
	return ops
}

// indexQualCount is list_length(indexQuals) over clauses: one per clause,
// plus each column qual merged into a ScalarArrayOp (M0148-0001c3a4 (i)) —
// genericcostestimate's qual_op_cost charges every index qual on every
// index tuple.
func indexQualCount(clauses []indexPathClause) float64 {
	n := len(clauses)
	for _, c := range clauses {
		n += len(c.saopColQuals)
	}
	return float64(n)
}

// pgBootCPUOperatorCost is cpu_operator_cost's boot value (guc_tables.c),
// the unit subPlanCostOps converts a subplan's absolute costs into.
const pgBootCPUOperatorCost = 0.0025

// sublink kinds cost_subplan distinguishes.
const (
	sublinkExpr   = iota // EXPR / ARRAY: every output tuple is fetched
	sublinkExists        // EXISTS: one tuple is fetched
	sublinkAnyAll        // ANY / ALL: half the output, plus a comparison per row read
)

// subPlanCostOps is cost_subplan (costsize.c) for one planned sublink, as
// cost_qual_eval_walker adds it to the enclosing qual (M0146-0005di), in
// cpu_operator_cost units so it sums with qualEvalOps' operator counts:
//
//   - each evaluation pays the share of the run cost it reads
//     (EXPR all of it, EXISTS one tuple's, ANY/ALL half plus half the rows
//     at cpu_operator_cost), plus the plan's startup — once when the SubPlan
//     is uncorrelated (goopg caches the output, PG's ExecMaterializesOutput
//     case), on every evaluation when it is correlated;
//   - an uncorrelated EXPR / ARRAY / EXISTS sublink is an InitPlan upstream:
//     the qual reads its output Param, which costs nothing here (the
//     initplan's own cost is charged to the plan, not the qual);
//   - an unplanned sublink keeps the old 1-operator charge.
//
// A hashable uncorrelated IN is priced like any other uncorrelated ANY, not
// as the hashed SubPlan goopg executes (subplan_hash.go): make_subplan wraps
// the two forms in an AlternativeSubPlan listing the plain one first, and
// cost_qual_eval_walker "arbitrarily use[s] the first alternative plan for
// costing" — the choice is only made later, in setrefs.
//
// The plan's costs are its stamped path costs, or the legacy display
// estimate where the search did not produce it. Converting to operator units
// uses cpu_operator_cost's boot value; a session that changes the GUC prices
// the subplan part slightly off (ledgered).
//
// lowered reports the sublink already carries PARAM_EXEC params (a
// pre-lowered kept sublink, M0146-0015c / M0146-0012a): its plan reads them
// as ExecParamRefs, not OuterColumnRefs, and is just as correlated.
func subPlanCostOps(plan Node, kind int, lowered bool) (startup, perTuple float64) {
	if plan == nil {
		return 0, 1
	}
	correlated := lowered || planHasOuterRef(plan)
	if !correlated && kind != sublinkAnyAll {
		return 0, 0
	}
	pc := legacyDisplayCostOf(plan)
	const op = pgBootCPUOperatorCost
	run := pc.TotalCost - pc.StartupCost
	var per float64
	switch kind {
	case sublinkExists:
		per = run / clampRowEst(pc.PlanRows)
	case sublinkAnyAll:
		per = 0.5*run + 0.5*pc.PlanRows*op
	default:
		per = run
	}
	if correlated {
		per += pc.StartupCost
	} else {
		startup = pc.StartupCost
	}
	return startup / op, per / op
}

// orderQualClauses is order_qual_clauses (createplan.c): a stable sort of a
// qual list by cost_qual_eval's per-tuple cost (qualEvalOps), so cheaper
// clauses are evaluated first and ties keep their order. PG sorts by
// security_level first; goopg's quals carry none (every level is 0, PG's
// value for a query without security-barrier views or RLS — ledgered).
func orderQualClauses(clauses []Expr) []Expr {
	if len(clauses) < 2 {
		return clauses
	}
	out := append([]Expr(nil), clauses...)
	cost := make(map[Expr]float64, len(out))
	for _, c := range out {
		_, cost[c] = qualEvalOps(c)
	}
	sort.SliceStable(out, func(i, j int) bool { return cost[out[i]] < cost[out[j]] })
	return out
}

// orderQualRestrictInfos is orderQualClauses over a join's restrictInfo
// list, keyed on each clause.
func orderQualRestrictInfos(ris []*restrictInfo) []*restrictInfo {
	if len(ris) < 2 {
		return ris
	}
	out := append([]*restrictInfo(nil), ris...)
	cost := make(map[*restrictInfo]float64, len(out))
	for _, ri := range out {
		_, cost[ri] = qualEvalOps(ri.clause)
	}
	sort.SliceStable(out, func(i, j int) bool { return cost[out[i]] < cost[out[j]] })
	return out
}

// anySubPlanCostOps is subPlanCostOps for an ANY or ALL sublink that is not hashed.
func anySubPlanCostOps(x *InExpr) (startup, perTuple float64) {
	lowered := len(x.ParParam) > 0
	if m := x.keptRows(); m != nil {
		return subPlanCostOps(m, sublinkAnyAll, lowered)
	}
	return subPlanCostOps(x.Plan, sublinkAnyAll, lowered)
}

// inSubPlanHashed is subplan_is_hashable (subselect.c) plus build_subplan's
// other conditions for an ANY sublink: no correlation, equality (never ALL,
// never <>), and an estimated result — rows × (MAXALIGN(width) +
// MAXALIGN(SizeofHeapTupleHeader)) — within hash_mem.
func inSubPlanHashed(x *InExpr) bool {
	if x == nil || x.Plan == nil || x.AllOp || x.NotEqualAny || (x.AnyOp != 0 && x.AnyOp != parser.OpEq) ||
		len(x.ParParam) > 0 || planHasOuterRef(x.Plan) {
		return false
	}
	pc := legacyDisplayCostOf(x.Plan)
	maxAlign := func(n int) int { return (n + 7) &^ 7 }
	size := pc.PlanRows * float64(maxAlign(pc.PlanWidth)+maxAlign(23))
	return size <= float64(x.costs().workMem)
}

// SubPlanIsHashed reports that the executor keeps the rows of the subquery in a hash
// table, whatever their size turns out to be (SubPlan.useHashTable).
func SubPlanIsHashed(x *InExpr) bool { return x.IsNonCorrelated && inSubPlanHashed(x) }

func (x *InExpr) costs() costParams {
	if x.cp != nil {
		return *x.cp
	}
	return DefaultPlannerSettings().costParams()
}

func (ps PlannerSettings) subPlanCosts() *costParams {
	cp := ps.costParams()
	return &cp
}

// keptRows is the Materialize that build_subplan puts on a subquery without parameters
// that is not hashed, so that it runs once. nil: it gets none.
func (x *InExpr) keptRows() *Materialize {
	cp := x.costs()
	if x.Plan == nil || !cp.enableMaterial || nodeMaterializesOutput(PrintedNode(x.Plan)) ||
		len(x.ParParam) > 0 || planHasOuterRef(x.Plan) || inSubPlanHashed(x) {
		return nil
	}
	pc := legacyDisplayCostOf(x.Plan)
	cost := costMaterial(cp, Cost{Startup: pc.StartupCost, Total: pc.TotalCost}, pc.PlanRows, pc.PlanWidth)
	m := &Materialize{pos: x.Plan.Pos(), Child: x.Plan}
	m.PlanCost = PlanCost{StartupCost: cost.Startup, TotalCost: cost.Total, PlanRows: pc.PlanRows, PlanWidth: pc.PlanWidth, CostSet: true}
	return m
}

// keepSubPlanRows gives the ANY and ALL sublinks of the finished plan their Materialize.
func keepSubPlanRows(root Node, cp *costParams) {
	kept := map[Node]Node{} // by the subquery: copies of a sublink share it
	forEachPlanNodeDeep(root, func(n Node) {
		for _, e := range nodeOwnExprs(n) {
			if e == nil {
				continue
			}
			visitSublinks(e, func(sub Expr, plan Node) {
				in, ok := sub.(*InExpr)
				if !ok || !in.IsNonCorrelated {
					return
				}
				if in.cp == nil {
					in.cp = cp
				}
				m, seen := kept[plan]
				if !seen {
					if k := in.keptRows(); k != nil {
						m = k
					}
					kept[plan] = m
				}
				if m != nil {
					in.Plan = m
				}
			})
		}
	})
}

// saopDescents is btcostestimate's num_sa_scans for one ScalarArrayOp
// clause: the product of every array's length (selfuncs.c: `num_sa_scans *=
// alength` per ScalarArrayOpExpr index qual, when alength > 1), including
// the further arrays merged into it as column quals (M0148-0001c3a4 (i)).
func saopDescents(c indexPathClause) float64 {
	n := math.Max(float64(len(c.saop)), 1)
	if SAOPArrayKey(c.saop) {
		n = defaultArrayLength
	}
	for _, q := range c.saopColQuals {
		if l := float64(len(q.array)); l > 1 {
			n *= l
		}
	}
	return n
}
