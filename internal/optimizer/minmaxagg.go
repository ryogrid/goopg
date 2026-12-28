package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// minmaxGrouping is the MinMaxAggPath of preprocess_minmax_aggregates (planagg.c)
// for the aggregation agg of s: a Result with the columns of the Aggregate, each
// the InitPlan "SELECT arg FROM .. WHERE arg IS NOT NULL ORDER BY arg LIMIT 1",
// and HAVING as its one-time filter. What is above the Aggregate can stand above
// it as well. It is nil unless all aggregates are min or max of an expression that
// can be read in order. rtes are the relations that its plans have added.
func minmaxGrouping(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog, agg *aggregateSurface, having Expr) (plan Node, rtes int32) {
	a := agg.node
	if b, ok := having.(*BooleanConst); ok && b.Value {
		having = nil
	}
	if s.With != nil || having != nil && isConstantExpr(having) || len(s.GroupBy) > 0 || len(a.GroupExprs) > 0 ||
		s.GroupingSets != nil && len(s.GroupingSets.Sets) > 1 || len(a.schema) != len(a.Aggs) || len(a.Aggs) == 0 || needsWindowStage(s) || !readsOneRelation(s, a.Child) {
		return nil, 0
	}
	for i := range a.Aggs {
		if !minmaxCall(&a.Aggs[i], cat) {
			return nil, 0
		}
	}
	calls, groupings, err := ownAggCalls(s, ctx, cat)
	if err != nil || len(groupings) > 0 {
		return nil, 0
	}
	args := make([]parser.Expr, len(a.Aggs)) // as written
	for _, fc := range calls {
		if fc.Over != nil || len(fc.Args) != 1 {
			return nil, 0
		}
		k := aggregateCallKey(fc)
		b, ok := agg.aggregateByKey[k]
		if agg.aggregateAmbiguous[k] {
			b, ok = agg.aggregateByKeyQual[qualifiedAggregateCallKey(fc)]
		}
		if !ok || b.index >= len(args) {
			return nil, 0
		}
		if args[b.index] == nil {
			args[b.index] = fc.Args[0]
		}
	}
	if slices.Contains(args, nil) {
		return nil, 0
	}
	scope := rtableScopeFrom(ctx)
	first := scope.nextRTID()
	inits := make([]Expr, len(args))
	for i, arg := range args {
		plan := minmaxInitPlan(s, ctx, cat, a.Child, &a.Aggs[i], arg)
		if plan == nil {
			dropRTEs(cat, scope.nextRTID()-first)
			return nil, 0
		}
		correlated := planHasOuterRef(plan)
		inits[i] = &SubqueryExpr{pos: s.Pos(), Plan: plan, IsNonCorrelated: !correlated, ParamInitPlan: correlated}
	}
	res := &Result{pos: s.Pos(), Targets: inits, schema: slices.Clone(a.schema)}
	chargeMinMaxResult(res, inits)
	plan = res
	if having != nil {
		plan = &Filter{pos: s.Having.Pos(), Child: res, Predicate: having}
		startup, perTuple := conjunctsEvalOps(splitPlannerAnd(having))
		res.setInitPlanCharge(res.InitPlanChargeCost() + (startup+perTuple)*ctx.settings.costParams().cpuOperatorCost)
	}
	return plan, scope.nextRTID() - first
}

// minmaxCall is can_minmax_aggs for one aggregate.
func minmaxCall(a *AggregateCall, cat catalog.Catalog) bool {
	if a.Name != "min" && a.Name != "max" || a.UserAgg != nil || a.Arg == nil || a.Star || len(a.ExtraArgs) > 0 ||
		a.Filter != nil || len(a.OrderBy) > 0 || a.WithinGroup {
		return false
	}
	if a.InputType.Name == "name" && !a.InputType.IsArray {
		return false // converted to text, whose operator is not in the name_ops of an index
	}
	if im := inMemoryCat(cat); im != nil && !a.InputType.IsArray && !isBuiltinKeyTypeName(a.InputType.Name) &&
		len(im.LookupCompositeTypeFields(a.InputType.Name)) > 0 {
		return false // IS NOT NULL would have weird semantics
	}
	return !targetIsVolatile(a.Arg, cat)
}

// readsOneRelation reports whether child, the input of an aggregation, reads one
// table or the members of one: a jointree with a single RangeTblRef.
func readsOneRelation(s *parser.SelectStmt, child Node) bool {
	if len(s.From) != 1 {
		return false
	}
	for {
		switch x := child.(type) {
		case *Project:
			child = x.Child
		case *Filter:
			child = x.Child
		case *Sort:
			child = x.Child
		case *Gather:
			child = x.Child
		case *GatherMerge:
			child = x.Child
		case *Result:
			child = x.Child // a condition that is false
		case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan:
			return true
		case *ForeignScan:
			return x.Rels == nil
		case *SetOp:
			return x.All && !x.TlistTypesDiffer // an appendrel
		default:
			return false
		}
	}
}

// minmaxInitPlan is the plan of build_minmax_path for the aggregate a, whose
// argument is written as arg.
func minmaxInitPlan(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog, child Node, a *AggregateCall, arg parser.Expr) Node {
	if isConstantExpr(a.Arg) {
		return minmaxOfConstant(s, ctx, cat, child, a)
	}
	if _, isColumn := a.Arg.(*ColumnRef); !isColumn {
		// An index on it is what gives the order.
		indexed := false
		forEachPlanNode(child, func(n Node) bool {
			if table := scanTable(n); table != nil {
				indexed = indexed || slices.ContainsFunc(plannerIndexes(cat, table), func(idx *catalog.Index) bool {
					return slices.Contains(idx.Columns, "")
				})
			}
			return !indexed
		})
		if !indexed {
			return nil
		}
	}
	plan, ok := planPresortedMinMaxSubquery(s, ctx, cat, arg, a.Name == "max")
	if !ok {
		return nil
	}
	return plan
}

// minmaxOfConstant is it for a constant: "arg IS NOT NULL" is the one-time filter
// of a Result above the first row of the table, which any path gives.
func minmaxOfConstant(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog, child Node, a *AggregateCall) Node {
	typ, ok := ExprResultType(a.Arg)
	if pr, isProject := child.(*Project); isProject && len(NodeSublinks(pr)) == 0 {
		child = pr.Child // a constant reads no column
	}
	scan := child
	if f, isFilter := child.(*Filter); isFilter {
		scan = f.Child
	}
	table := scanTable(scan)
	if !ok || table == nil || table.ForeignServerName != "" {
		return nil
	}
	pos := s.Pos()
	col := SchemaColumn{Name: a.Name, Type: typ, SourceTableIdx: 1}
	if _, whole := scan.(*IndexOnlyScan); whole && s.Where == nil && ctx.settings.EnableSeqScan {
		seq := &SeqScan{pos: pos, Table: table, schema: tableSchemaWithSource(table, 1)} // gives the first row sooner
		stampMinMaxSeqScanCost(seq, cat, ctx.settings.costParams(), table, nil, 1, TupleWidth(Schema{col}))
		child = seq
	} else if planHasOuterRef(child) || len(NodeSublinks(child)) > 0 || len(NodeSublinks(scan)) > 0 {
		return nil // the plan of the aggregation is one query level further out
	}
	res := &Result{pos: pos, Targets: []Expr{a.Arg}, OneTimeFilter: &IsNullExpr{pos: pos, Operand: a.Arg, Negated: true},
		Child: child, schema: Schema{col}}
	return &Limit{pos: pos, Child: res, Limit: &IntegerConst{pos: pos, Value: 1}}
}

// ComputesMinMax reports whether r is the plan of minmaxGrouping: its targets are
// the InitPlans, and a Filter on it is HAVING.
func (r *Result) ComputesMinMax() bool { return r.minmaxCharged && r.Child == nil }
