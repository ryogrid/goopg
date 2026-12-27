package optimizer

import (
	"errors"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// Grouping partition by partition, with enable_partitionwise_aggregate:
// create_partitionwise_grouping_paths (planner.c). If GROUP BY has the partition
// keys, a group is in one partition only, and the grouped partitions are
// appended. Otherwise each partition is aggregated partially, and a Finalize
// Aggregate stands above their Append.

// partGrouping is the grouping of one partition: its input, and the paths of the
// result as finished plans in the columns of the aggregate.
type partGrouping struct {
	spec *Aggregate
	rel  *RelOptInfo
}

// partitionedInput is the partitioned relation that is all of the input n of an
// aggregate.
func partitionedInput(n Node) *RelOptInfo {
	for {
		if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
			if rel := s.searchedRel(); rel != nil && rel.part != nil {
				return rel
			}
			return nil
		}
		p, ok := n.(*Project)
		if !ok {
			return nil
		}
		n = p.Child
	}
}

// addPartitionwiseGroupingPaths adds to grouped the paths that group the
// partitions of the input of agg, and gives the best path then. It is nil if there are
// no such paths. With filtered its groups have been through HAVING.
func addPartitionwiseGroupingPaths(grouped *RelOptInfo, agg *Aggregate, having Expr, cat catalog.Catalog, cp costParams, ps PlannerSettings, tupleFraction float64) (best *Path, filtered bool, err error) {
	if !ps.EnablePartitionwiseAggregate || agg.GroupingSets != nil || len(agg.GroupingMasks) > 0 {
		return nil, false, nil
	}
	having, copied := copyColumns(having)
	if !copied {
		return nil, false, nil
	}
	parent, full, err := groupPartitions(agg, having, grouped, cat, cp, ps, tupleFraction)
	if parent == nil || err != nil {
		return nil, false, err
	}
	var without [][2]*Path
	if full {
		// These come first in PostgreSQL, and so win a tie.
		others := grouped.Pathlist
		grouped.Pathlist = nil
		for _, p := range parent.Pathlist {
			p.mergeKeys, p.Pathkeys = p.Pathkeys, inputGroupKeys(agg, p.Pathkeys)
			addPath(grouped, p, "partitionwise-grouping")
		}
		// The groups of the partitions have been through HAVING.
		var quals []Expr
		if having != nil {
			quals = splitAnd(having)
		}
		for _, p := range others {
			priced := *p
			applyHavingQualsToOffer(&priced, quals, agg, cp)
			addPath(grouped, &priced, "grouping")
			without = append(without, [2]*Path{&priced, p})
		}
	} else {
		addFinalGroupingPaths(grouped, parent, agg, cp, ps)
	}
	setCheapest(grouped)
	best = getCheapestFractionalPath(grouped, tupleFraction)
	filtered = full
	for _, p := range without {
		filtered = filtered && best != p[0]
		*p[0] = *p[1] // the caller has HAVING above it
	}
	return best, filtered, nil
}

// errNoGroupPaths ends groupPartitions without paths.
var errNoGroupPaths = errors.New("no paths for the groups of a partition")

// groupPartitions is create_partitionwise_grouping_paths: the appends of the
// grouped partitions of the input of agg, in the columns of agg. The groups are
// partial ones if full is false. The relation is nil if there are none.
func groupPartitions(agg *Aggregate, having Expr, grouped *RelOptInfo, cat catalog.Catalog, cp costParams, ps PlannerSettings, tupleFraction float64) (parent *RelOptInfo, full bool, err error) {
	input := partitionedInput(agg.Child)
	if input == nil {
		return nil, false, nil
	}
	live, below := 0, false // below: of a member with paths of its own
	for _, m := range input.part.members {
		if m != nil {
			live++
			below = m.rel.part != nil || m.foreign != nil
		}
	}
	if live < 2 && !below {
		return nil, false, nil // nothing is gained: the Append would not be there
	}
	partial := agg.Mode == AggModePartial
	full = !partial && groupedByPartition(agg, input.part)
	split := !full && (partial || aggregateSplitIsSafe(agg) || len(agg.Aggs) == 0)
	if !full && !split {
		return nil, false, nil
	}
	parent = newRelOptInfo(0, 0, grouped.Width)
	parent.NCols, parent.AvgVarBytes = grouped.NCols, grouped.AvgVarBytes
	parent.ConsiderStartup = tupleFraction > 0
	parent.baseLeaf = agg // the columns of the paths
	var members []*relMember
	var keys []any
	nested := false
	for _, m := range input.part.members {
		if m != nil {
			members, keys = append(members, m), append(keys, nil)
			nested = nested || m.rel.part != nil
			if !split && m.foreign != nil {
				keys[len(keys)-1] = m.foreign.rel.foreign.waitsFor()
			}
		}
	}
	if nested {
		clear(keys) // the partitions below have their own loops
	}
	rels := make([]*RelOptInfo, len(members))
	err = planStateOf(cat).overlappedErr(keys, func(i int) error {
		g := newPartGrouping(agg, input, members[i], split)
		if g == nil {
			return errNoGroupPaths
		}
		g.rel.ConsiderStartup = parent.ConsiderStartup
		if err := g.addPaths(members[i], having, cat, cp, ps, tupleFraction); err != nil {
			return err
		}
		if len(g.rel.Pathlist) == 0 {
			return errNoGroupPaths
		}
		setCheapest(g.rel)
		rels[i] = g.rel
		return nil
	})
	if err == errNoGroupPaths {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	for _, r := range rels {
		parent.Rows += r.CheapestTotal.Rows
	}
	s := &searchCtx{nrels: 2, cp: cp, cat: cat, tupleFraction: tupleFraction}
	s.addMemberAppends(parent, nil, rels, nil)
	if ps := input.part.parents; len(ps) > 0 && ps[0].subpartRTIDs[ps[0].partitioned.root.OID] != 0 {
		for _, p := range parent.Pathlist {
			p.pwLevel = ps[0]
		}
	}
	setCheapest(parent)
	return parent, full, nil
}

// groupedByPartition is group_by_has_partkey.
func groupedByPartition(agg *Aggregate, part *relPartition) bool {
	keys := slices.Clone(agg.GroupExprs)
	schema := agg.Child.Output()
	for _, i := range agg.PrunedGroupInputs {
		if i >= 0 && i < len(schema) {
			c := schema[i]
			keys = append(keys, &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
		}
	}
	for n := agg.Child; ; {
		p, ok := n.(*Project)
		if !ok || p.isFromJoinSearch() {
			break
		}
		for i := range keys {
			if keys[i] != nil {
				if keys[i], ok = replaceColumns(keys[i], p.Targets); !ok {
					keys[i] = nil
				}
			}
		}
		n = p.Child
	}
	for k, list := range part.keys {
		if !part.ps.groupsByCollation(k) || !slices.ContainsFunc(keys, func(e Expr) bool { return e != nil && hasKeyExpr(list, e) }) {
			return false
		}
	}
	return true
}

// groupsByCollation reports that values which are equal by the collation of key k
// itself, which a GROUP BY uses, are in one partition.
func (ps *partScheme) groupsByCollation(k int) bool {
	named := sliceAt(ps.parent.PartitionKeyCollations, k)
	return named == "" || ps.keyPos[k] >= 0 && sameCollation(named, ps.parent.Columns[ps.keyPos[k]].Collation)
}

// newPartGrouping is the grouping of the partition m of input, which is all of
// the input of agg; nil if its rows cannot be shown in the columns of agg.Child.
func newPartGrouping(agg *Aggregate, input *RelOptInfo, m *relMember, partial bool) *partGrouping {
	rel := *input
	rel.part, rel.foreign, rel.PartialPathlist = m.rel.part, nil, nil
	rel.Rows, rel.Pathlist, rel.memberForeign = m.rel.Rows, nil, m.foreign
	parents := input.part.parents
	if m.rel.part != nil {
		parents = m.rel.part.parents
	}
	for _, p := range m.rel.Pathlist {
		if p == nil || p.RequiredOuter != 0 {
			continue
		}
		w := newPartitionwiseAppendPath(&rel, []*Path{p}, costParams{})
		w.pwParents, w.pwFills = parents, []map[int]Expr{m.fill}
		w.Cost, w.Pathkeys, w.ParallelSafe = p.Cost, p.Pathkeys, p.ParallelSafe
		rel.Pathlist = append(rel.Pathlist, w)
	}
	if len(rel.Pathlist) == 0 {
		return nil
	}
	setCheapest(&rel)
	child := searchedCandidateInput(agg.Child, rel.CheapestTotal)
	if child == nil {
		return nil
	}
	spec, ok := agg.copyOver(child)
	if !ok {
		return nil
	}
	if partial {
		spec.Mode, spec.PartialEmit = AggModePartial, true
	}
	out := newRelOptInfo(0, 0, 0)
	sizeGroupingRelFromAgg(out, spec)
	out.baseLeaf = spec
	return &partGrouping{spec: spec, rel: out}
}

// copyColumns is e with column references of its own. It fails for a subquery
// that reads the row: its plan cannot be in several places.
func copyColumns(e Expr) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	if !onlyInitPlans(e) {
		return nil, false
	}
	return cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if c, ok := x.(*ColumnRef); ok {
			cp := *c
			return &cp
		}
		return x
	}})
}

// copyOver is the same aggregate over another input with the same columns.
func (n *Aggregate) copyOver(child Node) (*Aggregate, bool) {
	out := *n
	out.Child = child
	good := true
	move := func(e Expr) Expr {
		c, ok := copyColumns(e)
		good = good && ok
		return c
	}
	list := func(in []Expr) []Expr {
		in = slices.Clone(in)
		for i := range in {
			in[i] = move(in[i])
		}
		return in
	}
	keys := func(in []SortKey) []SortKey {
		in = slices.Clone(in)
		for i := range in {
			in[i].Expr = move(in[i].Expr)
		}
		return in
	}
	out.GroupExprs, out.Passthrough = list(n.GroupExprs), list(n.Passthrough)
	out.Aggs = slices.Clone(n.Aggs)
	for i := range out.Aggs {
		a := &out.Aggs[i]
		a.Arg, a.Arg2, a.Filter, a.ExtraArgs = move(a.Arg), move(a.Arg2), move(a.Filter), list(a.ExtraArgs)
		a.OrderBy, a.WithinGroupOrderBy = keys(a.OrderBy), keys(a.WithinGroupOrderBy)
	}
	return &out, good
}

// addPaths is create_ordinary_grouping_paths for the partition.
func (g *partGrouping) addPaths(m *relMember, having Expr, cat catalog.Catalog, cp costParams, ps PlannerSettings, tupleFraction float64) error {
	rel := newRelOptInfo(0, g.rel.Rows, g.rel.Width)
	rel.NCols, rel.AvgVarBytes, rel.ConsiderStartup = g.rel.NCols, g.rel.AvgVarBytes, g.rel.ConsiderStartup
	input := searchedJoinInputRelOf(g.spec.Child)
	seed := newPrebuiltPath(rel, g.spec.Child)
	seed.Rows, seed.Cost = input.Rows, input.CheapestTotal.Cost
	seed.DisabledNodes, seed.disabledBelow = input.CheapestTotal.DisabledNodes, true
	addGroupingPaths(rel, seed, g.spec, g.spec.Child, cat, cp, ps)
	partial := g.spec.Mode == AggModePartial
	if m.rel.part != nil {
		below, full, err := groupPartitions(g.spec, having, rel, cat, cp, ps, tupleFraction)
		if err != nil {
			return err
		}
		if below != nil && !partial && !full {
			addFinalGroupingPaths(rel, below, g.spec, cp, ps)
		} else if below != nil {
			for _, p := range below.Pathlist {
				addPath(g.rel, p, "partition-grouping")
			}
		}
	}
	var quals []Expr
	if having != nil && !partial {
		quals = splitAnd(having)
	}
	for _, p := range rel.Pathlist {
		keys := groupingEmissionPathkeys(g.spec, p)
		built, _ := createPlanNode(p)
		agg, ok := built.(*Aggregate)
		if !ok {
			continue
		}
		stampAggregateInputTarget(agg, nil)
		var n Node = agg
		w := *p
		if len(quals) > 0 {
			applyHavingQualsToOffer(&w, quals, agg, cp)
			own, _ := copyColumns(having)
			n = &Filter{pos: having.Pos(), Child: agg, Predicate: own}
		}
		g.add(n, w.Rows, w.Cost, keys, p.DisabledNodes)
	}
	if partial || m.foreign == nil || len(g.rel.Pathlist) == 0 {
		return nil
	}
	setCheapest(g.rel)
	best := g.rel.CheapestTotal
	n, c, err := foreignGrouping(g.spec, quals, nil, PlanCost{StartupCost: best.Cost.Startup, TotalCost: best.Cost.Total, PlanRows: best.Rows}, cat)
	if n == nil || err != nil {
		return err
	}
	p := c.foreignPath()
	g.add(n, p.Rows, p.Cost, nil, p.DisabledNodes)
	return nil
}

func (g *partGrouping) add(n Node, rows float64, cost Cost, keys []PathKey, disabled int) {
	addPath(g.rel, &Path{Kind: PathPrebuilt, Rel: g.rel, node: n, Rows: rows, Cost: cost, Pathkeys: keys,
		DisabledNodes: disabled, disabledBelow: true}, "partition-grouping")
}

// inputGroupKeys are keys, which are in the columns of the result of agg, in
// those of its input, as the other paths of the grouping have them.
func inputGroupKeys(agg *Aggregate, keys []PathKey) []PathKey {
	out := slices.Clone(keys)
	for i := range out {
		c, ok := out[i].Expr.(*ColumnRef)
		if !ok || c.Index < 0 || c.Index >= len(agg.GroupExprs) {
			return nil
		}
		out[i].Expr = agg.GroupExprs[c.Index]
	}
	return out
}

// finalOverPartitions reports that the partial groups which agg finishes are of
// partitions, not of workers.
func finalOverPartitions(agg *Aggregate) bool {
	n := agg.Child
	for {
		switch x := n.(type) {
		case *Sort:
			n = x.Child
		case *IncrementalSort:
			n = x.Child
		case *SetOp:
			return true
		default:
			return false
		}
	}
}

// addFinalGroupingPaths adds the paths that finish the partial groups of the
// partitions, which are the rows of partial.
func addFinalGroupingPaths(grouped, partial *RelOptInfo, agg *Aggregate, cp costParams, ps PlannerSettings) {
	add := func(in *Path, strategy AggStrategy, keys []PathKey, disabled int) {
		serial, final := *agg, *agg
		final.Mode, final.PartialEmit, final.PartialSource = AggModeFinal, true, &serial
		final.InputTarget, final.InputTargetKnown = nil, false
		width := partialGroupPGWidth(agg.Child, agg)
		addPath(grouped, &Path{Kind: PathAgg, AggStrategy: strategy, Agg: &final, Rel: grouped, Rows: grouped.Rows,
			Cost: costAggClause(cp, strategy, in.Rows, in.Cost.Startup, in.Cost.Total, len(agg.GroupExprs), grouped.Rows,
				len(agg.Aggs), width, aggClauseCosts(cp, agg, aggSplitFinalDeserial)),
			Pathkeys: keys, DisabledNodes: disabled, Children: []*Path{in}}, "partitionwise-finalize")
	}
	best := partial.CheapestTotal
	if len(agg.GroupExprs) == 0 {
		add(best, AggStrategyHashed, nil, best.DisabledNodes)
		return
	}
	if keys, ok := transportGroupSortKeys(agg); ok {
		order := pathkeysForSortKeys(keys)
		for _, p := range partial.Pathlist {
			if !pathkeysContainedIn(p.Pathkeys, order) {
				if p != best {
					continue
				}
				p = sortPathForBounded(p, order, cp, -1)
			}
			add(p, AggStrategySorted, finalizeGroupPathkeys(agg), p.DisabledNodes)
		}
	}
	add(best, AggStrategyHashed, nil, best.DisabledNodes+disabledNodesFor(!ps.EnableHashAgg))
}
