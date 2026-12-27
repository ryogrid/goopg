package optimizer

import "slices"

// onlyMember finds the foreign scan of a simple UNION ALL member that is left alone
// (onlySetOpMember). It also returns the columns of leaf as columns of the scan's search,
// and a function that puts another scan in its place.
func onlyMember(leaf Node) (*ForeignScan, []Expr, func(Node) Node) {
	switch x := leaf.(type) {
	case *ForeignScan:
		if !x.onlyMember || !x.Planned || x.ctx == nil || x.ctx.Join != nil || x.ctx.Upper != nil || x.limited || x.path == nil || x.path.RequiredOuter != 0 {
			return nil, nil, nil
		}
		var cols []Expr
		for i := range x.schema {
			col, ok := shiftColumns(x.ctx.OutputRef(i), x.ctx.Offset)
			if !ok {
				return nil, nil, nil
			}
			cols = append(cols, col)
		}
		return x, cols, func(n Node) Node { return n }
	case *Filter:
		below, belowCols, rebuildBelow := onlyMember(x.Child)
		if below == nil {
			return nil, nil, nil
		}
		return below, belowCols, func(n Node) Node {
			cp := *x
			cp.Child, cp.PlanCost, cp.searchedTree = rebuildBelow(n), PlanCost{}, searchedTree{}
			if scan, ok := n.(*ForeignScan); ok && x.LeafLocal && scan.path != nil {
				stampPlanCost(&cp, scan.path) // it has the cost of the conditions checked here
			}
			return &cp
		}
	case *Project:
		below, belowCols, rebuildBelow := onlyMember(x.Child)
		if below == nil || !isColumnProject(x) {
			return nil, nil, nil
		}
		var cols []Expr
		for _, t := range x.Targets {
			cr, ok := t.(*ColumnRef)
			if !ok || cr.Index < 0 || cr.Index >= len(belowCols) {
				return nil, nil, nil
			}
			cols = append(cols, belowCols[cr.Index])
		}
		return below, cols, func(n Node) Node {
			cp := *x
			cp.Child, cp.searchedTree = rebuildBelow(n), searchedTree{}
			return &cp
		}
	}
	return nil, nil, nil
}

// addOnlyMemberPaths gives the relation of such a member the paths in the order of the
// query. It is a child of the UNION ALL upstream, where set_append_rel_pathlist passes
// the query's pathkeys on and the Append over one child goes away. The member was
// planned here before the order was known.
func (s *searchCtx) addOnlyMemberPaths() error {
	for i, rel := range s.levelRels(1) {
		if rel.baseLeaf == nil || i < len(s.relInfos) && s.relInfos[i].lateral != 0 {
			continue
		}
		scan, cols, rebuild := onlyMember(rel.baseLeaf)
		keys := s.queryPathkeysIn(rel)
		if scan == nil || len(keys) == 0 {
			continue
		}
		// The keys in the columns of the member, and under the names of the leaf.
		wanted, own := slices.Clone(keys), slices.Clone(keys)
		var names []Expr
		for i, c := range rel.baseLeaf.Output() {
			names = append(names, &ColumnRef{Index: rel.baseOffset + i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
		}
		for i, k := range keys {
			e, ok := shiftColumns(k.Expr, -rel.baseOffset)
			if ok {
				own[i].Expr, ok = replaceColumns(e, names)
			}
			if ok {
				wanted[i].Expr, ok = replaceColumns(e, cols)
			}
			if !ok {
				wanted = nil
				break
			}
		}
		if wanted == nil || pathkeysContainedIn(scan.path.Pathkeys, wanted) {
			continue
		}
		member := *scan.ctx.Scan
		again := scan.ctx.anew(&member)
		again.QueryPathkeys = wanted
		if err := again.setForeignSize(); err != nil {
			return noteFdwError(s.cat, err)
		}
		if err := again.setForeignPathlist(); err != nil {
			return noteFdwError(s.cat, err)
		}
		for _, p := range again.Rel.Pathlist {
			if p.RequiredOuter != 0 || !pathkeysContainedIn(p.Pathkeys, wanted) {
				continue
			}
			sorted, _, err := again.plan(p)
			if err != nil {
				return noteFdwError(s.cat, err)
			}
			stampPlanCost(sorted, p)
			leaf := rebuild(sorted)
			pp := newPrebuiltPath(rel, leaf)
			pp.Cost, pp.Pathkeys, pp.DisabledNodes = costSubproblemLeaf(leaf), own, p.DisabledNodes
			addPath(rel, pp, "joinsearch.prebuilt.onlymember")
		}
		setCheapest(rel)
	}
	return nil
}
