package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// M0146-0049b/c — a parameterised Append over a flattened UNION ALL leaf.
//
// PG plans each UNION ALL member as a child rel of the appendrel, gives every
// child its own parameterised index paths, and add_paths_to_append_rel
// (allpaths.c:1321) builds one Append per child parameterisation from
// get_cheapest_parameterized_child_path (allpaths.c:2048). A nested loop then
// binds the parameter into the whole Append (create_nestloop_plan's
// NestLoopParams, createplan.c:4341), and ExecReScanAppend
// (nodeAppend.c:421) hands it to every child. TPC-DS Q54 drives `item` into
// Append(Bitmap Heap catalog_sales, Index Scan web_sales_pkey) that way.
//
// goopg's appendrel is a hoist over finished member nodes (M0145-0004): the
// members are not rels of the search. Each member that is a plain scan of one
// table — `[Project →] [Filter →] SeqScan` — gets a synthetic member rel
// whose baseLeaf is that scan, so the base-rel producer
// (addOneParameterizedIndexPath) prices its probe exactly as it prices any
// base rel's; the leaf's join clauses are translated onto the member by
// output position through the member's projection. When every member has a
// path for a parameterisation, the leaf gains a PathParamAppend over them,
// costed as cost_append's unordered arm (costsize.c:2255): the first child's
// startup, the sum of the children's totals and rows, plus
// cpu_tuple_cost * APPEND_CPU_COST_MULTIPLIER per row.
//
// The plan is R25's NLI contract with an Append on the inside: a lateral
// Join whose right child is the leaf's own UNION ALL with every member scan
// replaced by its probe, keys bound as level-1 OuterColumnRefs.

// Partitions, inheritance children and foreign tables are such members too, and
// one without a usable index is scanned with the join clause as a filter
// (reparameterize_path).

// paramAppendInfo is a PathParamAppend's carrier: the leaf's UNION ALL node
// and, per member in Children order, the member's projection (nil for a bare
// scan).
type paramAppendInfo struct {
	carrier  *SetOp
	projects []*Project
}

// paramAppendMember resolves one member root into the scan the synthetic rel
// wraps and the base column each leaf output position reads. ok is false when
// the member is not `[Project →] [Filter →] scan` with plain-column targets.
func paramAppendMember(m Node, width int) (base Node, proj *Project, cols []string, ok bool) {
	base = m
	if p, isProj := m.(*Project); isProj {
		proj, base = p, p.Child
		if _, more := base.(*Project); more {
			var am *appendMember
			if base, am = splitAppendMember(m); am == nil {
				return nil, nil, nil, false
			}
			proj = &Project{pos: p.pos, Targets: am.targets, schema: am.schema}
		}
	}
	id, _, leafOK := scanLeafFor(base)
	if !leafOK || id == nil || id.table == nil {
		return nil, nil, nil, false
	}
	if _, _, absorbable := absorbableLeafCond(base); !absorbable {
		return nil, nil, nil, false
	}
	baseOut := base.Output()
	cols = make([]string, width)
	for j := 0; j < width; j++ {
		var cr *ColumnRef
		if proj != nil {
			if j >= len(proj.Targets) {
				return nil, nil, nil, false
			}
			c, isCol := proj.Targets[j].(*ColumnRef)
			if !isCol {
				continue // an expression column: not probeable, but harmless
			}
			cr = c
		} else {
			if j >= len(baseOut) {
				return nil, nil, nil, false
			}
			cols[j] = baseOut[j].Name
			continue
		}
		if cr.Index < 0 || cr.Index >= len(baseOut) {
			return nil, nil, nil, false
		}
		cols[j] = baseOut[cr.Index].Name
	}
	return base, proj, cols, true
}

// addParameterizedAppendPaths files a PathParamAppend on every flattened
// UNION ALL leaf whose members can all be probed under a parameterisation.
// Runs after addParameterizedIndexPaths (the same clause list, the same
// considered parameterisations).
func (s *searchCtx) addParameterizedAppendPaths(cat catalog.Catalog) {
	if s == nil || cat == nil || s.clauses == nil || len(s.clauses.all) == 0 {
		return
	}
	totalPages := s.totalTablePages()
	for i, rel := range s.levelRels(1) {
		if i >= len(s.relInfos) {
			break
		}
		so, f := appendRelLeaf(rel)
		if so == nil || s.relInfos[i].lateral != 0 {
			continue
		}
		if !s.relInfos[i].appendrel && (s.cp.keepAppendRelsWhole || !isInheritanceAppendRel(so)) {
			continue
		}
		// The serial appendrel shape only (orderedappend.go's predicate:
		// plain UNION ALL links, no merge, no parallel-aware link, no
		// type-coerced branch).
		members, _ := childMembers(so)
		if len(members) < 2 || slices.ContainsFunc(members, isForeignMember) {
			continue // foreign members: addAppendRelChildPaths
		}
		// M0146-0098: a member PG cannot pull into the appendrel (a join, any
		// WHERE — is_safe_append_member, stamped by the set-op fold) stays a
		// subquery RTE, whose paths are parameterised only by its own LATERAL
		// references (set_subquery_pathlist), never by a join clause. Its
		// get_cheapest_parameterized_child_path is NULL, which abandons the
		// parameterisation for the whole appendrel.
		if unionAllHasSubqueryMember(so) {
			continue
		}
		if s.addParamAppends(rel, so, restrictMembers(members, f, so.Output()), nil, cat, totalPages) {
			setCheapest(rel)
		}
	}
}

// addParamAppends files an Append for each set of relations that can supply
// parameters. foreign has the paths of the foreign members, by member.
func (s *searchCtx) addParamAppends(rel *RelOptInfo, so *SetOp, members []Node, foreign []*RelOptInfo, cat catalog.Catalog, totalPages float64) bool {
	if s.clauses == nil {
		return false
	}
	// A clause is taken if some member has an index for it.
	cands := indexableJoinClausesFor(rel.Relids, s.clauses.all, func(e Expr) *exprKey {
		for _, m := range members {
			if base, _, cols, ok := paramAppendMember(m, len(so.Output())); ok {
				if k := memberExprKey(base, e, so.Output(), cols); k != nil {
					return k
				}
			}
		}
		return nil
	})
	reqs := consideredParameterizations(cands)
	for _, f := range foreign {
		if f == nil {
			continue
		}
		for _, p := range f.Pathlist {
			if p.RequiredOuter != 0 && !slices.Contains(reqs, p.RequiredOuter) {
				reqs = append(reqs, p.RequiredOuter)
			}
		}
	}
	added := false
	for _, req := range reqs {
		if p := s.paramAppendPathFor(rel, so, members, foreign, so.Output(), cands, req, cat, totalPages); p != nil {
			addPath(rel, p, "param-append")
			added = true
		}
	}
	return added
}

// restrictMembers gives every member its copy of the appendrel's condition.
func restrictMembers(members []Node, f *Filter, out Schema) []Node {
	if f == nil || f.Predicate == nil {
		return members
	}
	own := make([]Node, len(members))
	for i, m := range members {
		own[i] = restrictMember(m, f, out)
	}
	return own
}

// unionAllHasSubqueryMember reports whether any link of the appendrel's
// UNION ALL chain stamped a member that stays a subquery RTE in PG
// (SetOp.appendMemberLeft/Right, M0146-0093).
func unionAllHasSubqueryMember(so *SetOp) bool {
	if so == nil {
		return false
	}
	if so.appendMemberLeft > 0 || so.appendMemberRight > 0 {
		return true
	}
	for _, k := range []Node{so.Left, so.Right} {
		if c, ok := k.(*SetOp); ok && c.All && c.Op == so.Op && unionAllHasSubqueryMember(c) {
			return true
		}
	}
	return false
}

// paramAppendPathFor builds the Append for one parameterisation, or nil when
// some member has no parameterised path under it (PG's
// get_cheapest_parameterized_child_path returning NULL abandons that
// parameterisation for the whole appendrel).
func (s *searchCtx) paramAppendPathFor(rel *RelOptInfo, so *SetOp, members []Node, foreign []*RelOptInfo, leafOut Schema, cands []paramIndexClause, req RelSet, cat catalog.Catalog, totalPages float64) *Path {
	info := &paramAppendInfo{carrier: so}
	children := make([]*Path, 0, len(members))
	probes := 0
	for i, m := range members {
		if i < len(foreign) && foreign[i] != nil {
			var best *Path
			for _, p := range foreign[i].Pathlist {
				if p.RequiredOuter == req && (best == nil || p.Cost.Total < best.Cost.Total) {
					best = p
				}
			}
			if best == nil {
				return nil
			}
			am := best.member
			children = append(children, best.Children[0])
			info.projects = append(info.projects, &Project{pos: m.Pos(), Targets: am.targets, schema: am.schema})
			probes++
			continue
		}
		base, proj, cols, ok := paramAppendMember(m, len(leafOut))
		if !ok {
			return nil
		}
		// The leaf's clauses, re-read onto this member's column of the same
		// output position. The restrictInfo is kept, so the probe enforces
		// THAT clause (probeEnforcedClauses) and the join drops it.
		var mcands []paramIndexClause
		for _, c := range cands {
			lc, isCol := c.innerKey.(*ColumnRef)
			if !isCol {
				if k := memberExprKey(base, c.innerKey, leafOut, cols); k != nil {
					mc := c
					mc.innerCol = k.name
					mcands = append(mcands, mc)
				}
				continue
			}
			pos := outputNamed(leafOut, lc.Name)
			if pos < 0 {
				continue
			}
			if cols[pos] == "" { // computed by the member
				if keyOf := leafExprKeyOf(base); keyOf != nil {
					if k := keyOf(proj.Targets[pos]); k != nil && sameBtreeFamily(k.typ, lc.Type) {
						mc := c
						mc.innerCol = k.name
						mc.innerKey = proj.Targets[pos]
						mcands = append(mcands, mc)
					}
				}
				continue
			}
			mc := c
			mc.innerCol = cols[pos]
			mc.innerKey = &ColumnRef{Name: cols[pos], Type: lc.Type}
			mcands = append(mcands, mc)
		}
		if len(mcands) == 0 {
			return nil
		}
		id, _, _ := scanLeafFor(base)
		tbl := id.table
		scanNode := base
		for {
			f, isF := scanNode.(*Filter)
			if !isF {
				break
			}
			scanNode = f.Child
		}
		relTuples := float64(EstimateRows(scanNode))
		if relTuples < 1 {
			relTuples = 1
		}
		member := newRelOptInfo(rel.Relids, float64(EstimateRows(base)), rel.Width)
		member.baseLeaf = base
		// An appendrel child gets its own set_rel_consider_parallel
		// (allpaths.c:589), bounded by the parent's: the member probes are
		// then parallel-safe exactly when PG's would be (M0146-0049e).
		member.ConsiderParallel = rel.ConsiderParallel && relConsiderParallel(base, tbl, cat)
		saved, savedKnown := s.neededCols, s.neededColsKnown
		s.neededCols, s.neededColsKnown = s.memberNeededNames(so, base, proj, cols, leafOut)
		relPages := baseRelPages(tbl, relTuples)
		s.addOneParameterizedIndexPath(member, tbl, cat, mcands, req, relPages, relTuples, totalPages)
		s.neededCols, s.neededColsKnown = saved, savedKnown
		// And the parameterised bitmap heap path, as create_index_paths
		// builds both for a child rel (PG's Q54 probes catalog_sales by
		// bitmap): the base-rel bitmap producer's per-index builder.
		T := float64(relPages)
		if T < 1 {
			T = 1
		}
		maxEntries := bitmapMaxEntries(s.cp.workMem)
		seenTbl, idxs := probeIndexes(cat, tbl, base, mcands)
		for _, idx := range idxs {
			// A catalog-only index (gist/spgist/gin/brin) has nothing to scan (M0146-0069).
			if !idx.of.HasStorage() {
				continue
			}
			if pth := s.buildOneParameterizedBitmapPath(member, seenTbl, idx.seen, idx.of, mcands, req,
				relPages, relTuples, T, totalPages, maxEntries); pth != nil {
				addPath(member, pth, "param-append.bitmap")
			}
		}
		var best *Path
		for _, p := range member.Pathlist {
			if p == nil || p.RequiredOuter != req || (p.Kind != PathIndexScan && p.Kind != PathBitmapHeapScan) {
				continue
			}
			if best == nil || p.Cost.Total < best.Cost.Total {
				best = p
			}
		}
		if best != nil {
			probes++
		}
		if p := s.filteredMemberPath(member, tbl, mcands, req); p != nil && (best == nil || p.DisabledNodes <= best.DisabledNodes && p.Cost.Total < best.Cost.Total) {
			best = p
		}
		if best == nil {
			return nil
		}
		if best.IndexOnly {
			proj = projectCovered(proj, base, best.IndexOnlyCovered)
		}
		children = append(children, best)
		info.projects = append(info.projects, proj)
	}
	if probes == 0 {
		return nil
	}
	p := &Path{
		Kind:          PathParamAppend,
		Rel:           rel,
		Children:      children,
		RequiredOuter: req,
		paramAppend:   info,
		// create_append_path (pathnode.c:1339, :1380): parallel-safe when the rel
		// considers parallelism and every subpath is parallel-safe. Left
		// false, the partial nested loop refused this inner (V7), so PG's
		// Q54 Gather → NL(Parallel Seq Scan item, Append(probes)) could not
		// form (M0146-0049e).
		ParallelSafe: parallelSafeWith(rel, children...),
	}
	p.Cost.Startup = children[0].Cost.Startup
	for _, c := range children {
		p.Rows += c.Rows
		p.Cost.Total += c.Cost.Total
	}
	p.Cost.Total += s.cp.cpuTupleCost * appendCPUCostMultiplier * p.Rows
	return p
}

// memberNeededNames is check_index_only's attrs_used for a member: the columns of its
// table behind the columns of the appendrel that the statement reads. Not known: the
// statement's are not, or a computed column reads something that has no name here.
func (s *searchCtx) memberNeededNames(so *SetOp, base Node, proj *Project, cols []string, leafOut Schema) (map[string]bool, bool) {
	if !s.neededColsKnown || !scanLeafIsBare(base) {
		return nil, false
	}
	qual := ""
	if setOpExpandsTableHierarchy(so) {
		qual = so.AppendRelName
	}
	names, known := map[string]bool{}, true
	for j, sc := range leafOut {
		if !neededColumnNamedFor(s.neededCols, qual, sc.Name) {
			continue
		}
		if cols[j] != "" {
			names[cols[j]] = true
			continue
		}
		if _, isConst := isConstForm(proj.Targets[j]); !isConst {
			known = false
		}
	}
	for _, sys := range heapSystemColumnNames {
		if neededColumnNamedFor(s.neededCols, qual, sys) {
			names[sys] = true // of no index
		}
	}
	return names, known
}

// projectCovered puts proj, or the bare output of the scan base, over an index-only scan,
// which has the covered columns only. The others are not read.
func projectCovered(proj *Project, base Node, covered []catalog.Column) *Project {
	out := base.Output()
	p := &Project{pos: base.Pos(), schema: out}
	if proj != nil {
		cp := *proj
		cp.Targets = slices.Clone(proj.Targets)
		p = &cp
	} else {
		for i, sc := range out {
			p.Targets = append(p.Targets, &ColumnRef{Index: i, Name: sc.Name, Type: sc.Type, SourceTableIdx: sc.SourceTableIdx})
		}
	}
	for j, t := range p.Targets {
		if _, isConst := isConstForm(t); isConst {
			continue
		}
		c, isCol := t.(*ColumnRef)
		at := -1
		if isCol {
			at = slices.IndexFunc(covered, func(k catalog.Column) bool { return k.Name == out[c.Index].Name })
		}
		if at < 0 {
			p.Targets[j] = &NullConst{pos: t.Pos()}
			continue
		}
		cp := *c
		cp.Index = at
		p.Targets[j] = &cp
	}
	return p
}

// outputNamed is the position of the only column of out with the name, or below 0.
func outputNamed(out Schema, name string) int {
	pos := -1
	for j, sc := range out {
		if sc.Name == name {
			if pos >= 0 {
				return -2
			}
			pos = j
		}
	}
	return pos
}

// memberExprKey finds the key of an index of the member that base scans which e, an
// expression over the output of the appendrel, is. cols are the member's columns
// behind that output.
func memberExprKey(base Node, e Expr, out Schema, cols []string) *exprKey {
	leaf := belowFilters(base)
	keys := scanExprKeys(leaf)
	if len(keys) == 0 {
		return nil
	}
	return findExprKey(keys, withoutRelabel(BelowComparedCast(e)), scanTable(leaf), func(cr *ColumnRef) string {
		if pos := outputNamed(out, cr.Name); pos >= 0 {
			return cols[pos]
		}
		return ""
	})
}

// filteredMemberPath is reparameterize_path for a member no index path of which
// takes the parameters: a sequential scan that checks the clauses.
func (s *searchCtx) filteredMemberPath(member *RelOptInfo, tbl *catalog.Table, cands []paramIndexClause, req RelSet) *Path {
	scan, ok := leafBaseScan(member.baseLeaf).(*SeqScan)
	if !ok {
		return nil
	}
	p := &Path{Kind: PathPrebuilt, Rel: member, node: member.baseLeaf, RequiredOuter: req, Rows: member.Rows}
	for _, c := range cands {
		if !relsSubset(c.outerRels, req) {
			continue
		}
		at := slices.IndexFunc(scan.Output(), func(sc SchemaColumn) bool { return sc.Name == c.innerCol })
		if at < 0 {
			return nil
		}
		// The equality of a class is written by the first who needs it: an index
		// of the member with the member first, else the join with the outer side
		// first (create_join_clause). Any other clause stays as it is.
		first := c.ri.leftRelids == member.Relids
		if c.ri.ecID != noEquivClass {
			first = slices.ContainsFunc(plannerIndexes(s.cat, tbl), func(idx *catalog.Index) bool {
				return slices.ContainsFunc(idx.Columns, func(col string) bool { return col == c.innerCol })
			})
		}
		p.IndexClauses = append(p.IndexClauses, indexPathClause{ri: c.ri, indexCol: at, key: c.outerKey, memberFirst: first})
		p.Rows *= s.joinClauseSelectivity(c.ri)
	}
	if len(p.IndexClauses) == 0 {
		return nil
	}
	p.Rows = clampRowEst(p.Rows)
	_, qualOps := conjunctsEvalOps(splitConjuncts(memberLocalFilter(member.baseLeaf), nil))
	pages, tuples := memberSeqScanSize(member.baseLeaf, tbl, s.hasInheritors(tbl))
	p.Cost = costSeqscan(s.cp, pages, tuples, qualOps+float64(len(p.IndexClauses)))
	p.DisabledNodes = prebuiltLeafDisabledNodes(s.cp, member.baseLeaf)
	return p
}

// createParamAppendNode is the plan for a PathParamAppend: the leaf's UNION
// ALL with every member scan replaced by its probe, under the member's own
// projection. The probe keys are left in binding coordinates; the nested-loop
// arm that binds them (createNestLoopParamAppendPlan) re-roots them.
func createParamAppendNode(p *Path) Node {
	info := p.paramAppend
	if info == nil || len(info.projects) != len(p.Children) {
		panic("createPlan: PathParamAppend without its member carrier")
	}
	members := make([]Node, len(p.Children))
	for i, child := range p.Children {
		var probe Node
		switch child.Kind {
		case PathBitmapHeapScan:
			n, err := createBitmapHeapScanPlan(child)
			if err != nil {
				panic("createPlan: PathParamAppend bitmap member: " + err.Error())
			}
			probe = n
		case PathForeign:
			probe = createForeignScanPlan(child)
		case PathPrebuilt:
			f := &Filter{pos: child.node.Pos(), Child: child.node, LeafLocal: true}
			if own, ok := child.node.(*Filter); ok {
				f.Child, f.Predicate = own.Child, own.Predicate
			}
			probe = f
		default:
			probe = createIndexScanPlan(child)
		}
		stampPlanCost(probe, child)
		var memberRoot Node = probe
		if pr := info.projects[i]; pr != nil {
			cp := *pr
			cp.Child = probe
			memberRoot = &cp
		}
		members[i] = memberRoot
	}
	return appendWithMembers(info.carrier, members)
}

// appendWithMembers copies the UNION ALL chain with other members, which are
// more if members of the chain were appendrels (flatAppendMembers).
func appendWithMembers(so *SetOp, members []Node) *SetOp {
	if len(unionAllMembers(so)) == len(members) {
		next := 0
		var walk func(so *SetOp) *SetOp
		side := func(n Node) Node {
			if inner, ok := n.(*SetOp); ok {
				return walk(inner)
			}
			next++
			return members[next-1]
		}
		walk = func(so *SetOp) *SetOp {
			cp := *so
			cp.PlanCost = PlanCost{}
			cp.InitPlanCharge = InitPlanCharge{}
			cp.Left = side(so.Left)
			cp.Right = side(so.Right)
			return &cp
		}
		return walk(so)
	}
	chain := members[0]
	for _, m := range members[1:] {
		chain = &SetOp{pos: so.pos, Left: chain, Right: m, Op: so.Op, All: true, appendRel: so.appendRel}
	}
	return chain.(*SetOp)
}

// paramAppendProbes returns the member probes of a createParamAppendNode
// tree, in member order.
func paramAppendProbes(n Node) []Node {
	var out []Node
	var walk func(n Node)
	walk = func(n Node) {
		switch x := n.(type) {
		case *SetOp:
			walk(x.Left)
			walk(x.Right)
		case *Project:
			walk(x.Child)
		case *Filter:
			switch x.Child.(type) {
			case *ForeignScan, *SeqScan:
				out = append(out, x) // has parameters itself
			default:
				walk(x.Child)
			}
		default:
			out = append(out, n)
		}
	}
	walk(n)
	return out
}

// createNestLoopParamAppendPlan binds a PathParamAppend's parameter: R25's
// lateral Join over the Append, every member probe keyed by level-1
// OuterColumnRefs re-rooted from the outer layout (outerParamKey).
func createNestLoopParamAppendPlan(p *Path, innerPath *Path) (Node, outputLayout) {
	const kind = "PathNestLoop(param-append)"
	outerPath := p.Children[0]
	if outerPath == nil || outerPath.Rel == nil {
		panic("createPlan: param-append nested loop over an outer with no RelOptInfo")
	}
	if unsupplied := innerPath.RequiredOuter &^ outerPath.Rel.Relids; unsupplied != 0 {
		panic(fmt.Sprintf("createPlan: param-append inner is parameterised by %#08x, which the outer relset %#08x does not supply",
			uint32(unsupplied), uint32(outerPath.Rel.Relids)))
	}
	in := joinInputsFor(p, kind, outerPath, innerPath)
	jt := planJoinTypeFor(p, kind)
	if jt == JoinTypeRight {
		panic("createPlan: param-append nested loop with jointype RIGHT; the preserved side is the probe (R64)")
	}
	outerLay := in.lay[:len(in.outer.Output())]
	outerIndex := outerLay.bindingIndex()
	probes := paramAppendProbes(in.inner)
	if len(probes) != len(innerPath.Children) {
		panic(fmt.Sprintf("createPlan: param-append built %d probes for %d member paths", len(probes), len(innerPath.Children)))
	}
	for i, child := range innerPath.Children {
		switch child.Kind {
		case PathForeign:
			bindForeignParams(probes[i], child.Rel, outerLay, nestLoopParamLevel)
			continue
		case PathPrebuilt:
			f := probes[i].(*Filter)
			out := f.Child.Output()
			conds := []Expr{}
			if f.Predicate != nil {
				conds = append(conds, f.Predicate)
			}
			for _, c := range child.IndexClauses {
				col := out[c.indexCol]
				eq := &BinaryOp{pos: f.pos, Op: parser.OpEq,
					Left:  outerParamKey("param-append filter", c.key, outerLay, outerIndex),
					Right: &ColumnRef{Index: c.indexCol, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}}
				if c.memberFirst {
					eq.Left, eq.Right = eq.Right, eq.Left
				}
				eq.Left, eq.Right = coerceMixedOperands(eq.Left, eq.Right) // key is below the column's cast
				conds = append(conds, eq)
			}
			f.Predicate = combineAnd(conds)
			continue
		}
		idxPath := child
		if child.Kind == PathBitmapHeapScan {
			if len(child.Children) != 1 || child.Children[0] == nil {
				panic("createPlan: param-append bitmap member without its index path")
			}
			idxPath = child.Children[0]
		}
		bindParamProbe("param-append", probes[i], idxPath, outerLay, outerIndex)
	}
	j := &Join{
		pos:         in.outer.Pos(),
		Type:        jt,
		Algo:        JoinAlgoNestedLoop,
		Lateral:     true,
		Left:        in.outer,
		Right:       moveBelowParamLoop(kind, in.inner),
		Predicate:   in.joinPredicate(kind, nil, p.Residual, p.Jointype),
		InnerUnique: p.InnerUnique,
		NoMatch:     p.noMatch(),
		schema:      in.publishedSchema(jt),
	}
	return j, in.publishedLayout(jt)
}
