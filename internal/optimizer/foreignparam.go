package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Parameterized paths of foreign relations: a nested loop runs the scan once
// for each row of its outer side, whose values are parameters of the scan.

// FdwJoinClause is a RestrictInfo between a foreign relation and others. Its
// expressions are in the coordinates of the join search.
type FdwJoinClause struct {
	Expr Expr
	// Outer are the other relations of the clause.
	Outer RelSet
	// Implied says that the clause is an equality of an EquivalenceClass.
	Implied bool

	ri    *restrictInfo
	class int // identifies the EquivalenceClass
}

// FdwParamInfo is ParamPathInfo.
type FdwParamInfo struct {
	Outer   RelSet
	Clauses []FdwJoinClause
}

// FdwOuterRel is a table that can supply parameters.
type FdwOuterRel struct {
	Table  *catalog.Table
	Offset int // of its columns in the coordinates of the join search
}

// OuterRels returns the other tables of the join search.
func (c *FdwRelContext) OuterRels() []FdwOuterRel {
	var out []FdwOuterRel
	if c.search == nil {
		return nil
	}
	for i := range c.search.relInfos {
		rel := c.search.findRel(RelSet(1) << uint(i))
		if rel != nil && rel != c.Rel && c.search.relInfos[i].table != nil {
			out = append(out, FdwOuterRel{c.search.relInfos[i].table, rel.baseOffset})
		}
	}
	return out
}

// joinClauses returns the clauses that join_clause_is_movable_to lets move to
// the relation: joininfo first, then those of equivalence classes.
func (c *FdwRelContext) joinClauses() []FdwJoinClause {
	s := c.search
	if s == nil || s.clauses == nil || !c.canBindOuter() {
		return nil
	}
	nullable := false
	// The conditions of an outer or anti join make no equivalence class, and
	// they cannot move into the side whose rows it keeps.
	var outerJoined, kept RelSet
	for _, sj := range s.joinInfoList {
		if sj.Jointype == parser.JoinSemi {
			continue
		}
		outerJoined |= sj.SynRighthand
		if relsSubset(c.Rel.Relids, sj.SynLefthand) {
			kept |= sj.SynRighthand
		}
		if sj.Jointype == parser.JoinFull {
			nullable, kept = true, kept|sj.SynLefthand|sj.SynRighthand
			outerJoined |= sj.SynLefthand
		} else if sj.Jointype != parser.JoinAnti && relsSubset(c.Rel.Relids, sj.SynRighthand) {
			nullable = true
		}
	}
	var plain, implied []FdwJoinClause
	for i, ri := range s.clauses.all {
		if ri == nil || ri.ojHeld || ri.pushedDown || ri.subplanKey || !relsOverlap(ri.relids, c.Rel.Relids) ||
			ri.relids == c.Rel.Relids || relsOverlap(ri.relids&^c.Rel.Relids, kept) || exprHasSublinkPlan(ri.clause) {
			continue
		}
		// Below an outer join that can replace the row by NULLs, only a
		// condition no such row fulfils may move down.
		if nullable && c.keyOf(ri) == nil {
			continue
		}
		jc := FdwJoinClause{Expr: ri.clause, Outer: ri.relids &^ c.Rel.Relids,
			Implied: ri.isEquijoin && !relsOverlap(ri.relids, outerJoined), ri: ri, class: ri.ecID}
		if ri.ecID == noEquivClass {
			jc.class = -2 - i // goopg makes no class if the types' names differ
		}
		if key := c.keyOf(ri); key != nil && jc.Implied && c.isConstant(key.Index-c.Offset) {
			continue // so are the other members of the class
		}
		if jc.Implied {
			implied = append(implied, jc)
		} else {
			plain = append(plain, jc)
		}
	}
	return append(plain, implied...)
}

// canBindOuter reports whether the scan's own expressions still mean the same
// below one more level of outer rows (raiseOuterRefs).
func (c *FdwRelContext) canBindOuter() bool {
	for _, q := range c.Restrict {
		if exprHasSublinkPlan(q) {
			return false
		}
	}
	return true
}

// isConstant reports whether a restriction sets the column to a constant.
func (c *FdwRelContext) isConstant(column int) bool {
	for _, q := range c.Restrict {
		eq, ok := q.(*BinaryOp)
		if !ok || eq.Op != parser.OpEq {
			continue
		}
		for _, side := range [][2]Expr{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
			vars := false
			known := WalkExprHostScope(side[1], func(e Expr) {
				if _, ok := e.(*ColumnRef); ok {
					vars = true
				}
			})
			if cr, ok := side[0].(*ColumnRef); ok && cr.Index == column && known && !vars {
				return true
			}
		}
	}
	return false
}

// keyOf is the operand of an equality that is a column of the relation.
func (c *FdwRelContext) keyOf(ri *restrictInfo) *ColumnRef {
	if !ri.isEquijoin {
		return nil
	}
	var key Expr
	if ri.leftRelids == c.Rel.Relids {
		key = ri.leftKey
	} else if ri.rightRelids == c.Rel.Relids {
		key = ri.rightKey
	}
	cr, _ := key.(*ColumnRef)
	return cr
}

// ParamInfos returns a ParamPathInfo for each set of relations that supplies
// the other side of a useful clause (the loops of postgresGetForeignPaths).
func (c *FdwRelContext) ParamInfos(useful func(FdwJoinClause) bool) []*FdwParamInfo {
	clauses := c.joinClauses()
	var out []*FdwParamInfo
	add := func(jc FdwJoinClause) {
		for _, info := range out {
			if info.Outer == jc.Outer {
				return
			}
		}
		if useful(jc) {
			out = append(out, c.paramInfo(jc.Outer, clauses))
		}
	}
	for i := range clauses {
		if clauses[i].Implied {
			// generate_implied_equalities_for_column writes the relation
			// first, in all clauses about the same column.
			for j := i; j < len(clauses); j++ {
				if clauses[j].class == clauses[i].class {
					c.derive(&clauses[j], true)
				}
			}
		}
		add(clauses[i])
	}
	return out
}

// paramInfo is get_baserel_parampathinfo: the clauses a scan has to check if
// the relations outer supply parameters. Of an equivalence class that is one.
func (c *FdwRelContext) paramInfo(outer RelSet, clauses []FdwJoinClause) *FdwParamInfo {
	info := &FdwParamInfo{Outer: outer}
	seen := map[int]bool{}
	for _, jc := range clauses {
		if !relsSubset(jc.Outer, outer) || jc.Implied && seen[jc.class] {
			continue
		}
		if jc.Implied {
			seen[jc.class] = true
			// generate_join_implied_equalities writes the outer side first.
			c.derive(&jc, false)
		}
		info.Clauses = append(info.Clauses, jc)
	}
	return info
}

// derive is create_join_clause: the first to need an equality of a class
// decides which side is on the left. Only the text sent to the server shows it.
func (c *FdwRelContext) derive(jc *FdwJoinClause, ownFirst bool) {
	s, ri := c.search, jc.ri
	first := c.Rel.Relids
	if left, ok := s.fdwDerived[ri]; ok {
		first = left
	} else {
		// Index paths of the relations before this one come first too.
		if !ownFirst || jc.Outer < first && s.indexedKey(ri, jc.Outer) {
			first = jc.Outer
		}
		if s.fdwDerived == nil {
			s.fdwDerived = map[*restrictInfo]RelSet{}
		}
		s.fdwDerived[ri] = first
	}
	left, right := ri.leftKey, ri.rightKey
	if ri.leftRelids != first {
		left, right = right, left
	}
	jc.Expr = &BinaryOp{pos: ri.clause.Pos(), Op: parser.OpEq, Left: left, Right: right}
}

// indexedKey reports whether ri compares an indexed column of rel.
func (s *searchCtx) indexedKey(ri *restrictInfo, rel RelSet) bool {
	key := ri.leftKey
	if ri.leftRelids != rel {
		key = ri.rightKey
	}
	cr, ok := key.(*ColumnRef)
	if !ok {
		return false
	}
	for i := range s.relInfos {
		tbl := s.relInfos[i].table
		if RelSet(1)<<uint(i) != rel || tbl == nil {
			continue
		}
		for _, idx := range plannerIndexes(s.cat, tbl) {
			for _, col := range idx.Columns {
				if strings.EqualFold(col, cr.Name) {
					return true
				}
			}
		}
	}
	return false
}

// pathkeysFor is fdwPathkeys with the members that the relations relids have in the
// equivalence classes of the keys (find_em_for_rel).
func (s *searchCtx) pathkeysFor(relids RelSet) []PathKey {
	if s.clauses == nil {
		return s.fdwPathkeys
	}
	// An outer join does not make the two sides of its condition equal.
	equal := func(ri *restrictInfo) bool {
		return ri != nil && ri.isEquijoin && ri.ecID != noEquivClass && !slices.ContainsFunc(s.joinInfoList, func(sj *SpecialJoinInfo) bool {
			return sj.Jointype != parser.JoinSemi && relsOverlap(ri.relids, sj.SynRighthand) && !relsSubset(ri.relids, sj.SynRighthand)
		})
	}
	out := slices.Clone(s.fdwPathkeys)
	for i := range out {
		class := noEquivClass
		for _, ri := range s.clauses.all {
			if equal(ri) {
				if l := exprEqual(ri.leftKey, out[i].Expr); l || exprEqual(ri.rightKey, out[i].Expr) {
					if relsSubset(ri.leftRelids, relids) && l || relsSubset(ri.rightRelids, relids) && !l {
						class = noEquivClass // the key itself
						break
					}
					class = ri.ecID
				}
			}
		}
		if class == noEquivClass {
			continue
		}
		for _, ri := range s.clauses.all {
			if !equal(ri) || ri.ecID != class {
				continue
			}
			if relsSubset(ri.leftRelids, relids) {
				out[i].Expr = ri.leftKey
				break
			} else if relsSubset(ri.rightRelids, relids) {
				out[i].Expr = ri.rightKey
				break
			}
		}
	}
	return out
}

// MergeKeys returns the ascending orders by one key that a merge join of the
// relation could use (get_useful_ecs_for_relation), except the one the query
// asks for.
func (c *FdwRelContext) MergeKeys() []PathKey {
	s := c.search
	if s == nil || s.clauses == nil {
		return nil
	}
	var out []PathKey
	classes := map[int]bool{}
	known := func(e Expr) bool {
		for _, k := range out {
			if exprEqual(k.Expr, e) {
				return true
			}
		}
		return false
	}
	if len(c.QueryPathkeys) == 1 {
		for _, ri := range s.clauses.all {
			if ri != nil && ri.isEquijoin && ri.ecID != noEquivClass &&
				(exprEqual(ri.leftKey, c.QueryPathkeys[0].Expr) || exprEqual(ri.rightKey, c.QueryPathkeys[0].Expr)) {
				classes[ri.ecID] = true
			}
		}
	}
	for _, ri := range s.clauses.all {
		if ri == nil || !ri.isEquijoin || ri.subplanKey || ri.ecID != noEquivClass && classes[ri.ecID] {
			continue
		}
		key := ri.leftKey
		if !relsSubset(ri.leftRelids, c.Rel.Relids) || relsOverlap(ri.rightRelids, c.Rel.Relids) {
			key = ri.rightKey
			if !relsSubset(ri.rightRelids, c.Rel.Relids) || relsOverlap(ri.leftRelids, c.Rel.Relids) {
				continue
			}
		}
		if ri.ecID != noEquivClass {
			classes[ri.ecID] = true
		}
		if !known(key) && !(len(c.QueryPathkeys) == 1 && exprEqual(key, c.QueryPathkeys[0].Expr)) {
			out = append(out, PathKey{Expr: key, SortAsc: true})
		}
	}
	return out
}

// JoinSelectivity is clauselist_selectivity for join clauses.
func (c *FdwRelContext) JoinSelectivity(clauses []FdwJoinClause) float64 {
	sel := 1.0
	for _, jc := range clauses {
		sel *= c.search.joinClauseSelectivity(jc.ri)
	}
	return sel
}

// NewParamPath is NewPath for a scan that checks the clauses of info. Its rows
// and costs are those of one execution. GetForeignPlan returns those clauses it
// leaves to goopg as LocalJoinQuals.
func (c *FdwRelContext) NewParamPath(info *FdwParamInfo, rows, startup, total float64, private any) *Path {
	p := c.NewPath(rows, startup, total, nil, private)
	p.RequiredOuter = info.Outer
	p.fdwParam = info
	return p
}

// createNestLoopForeignPlan binds the parameters of a foreign scan: a lateral
// join, in whose inner side the columns of the outer row are OuterColumnRefs.
func createNestLoopForeignPlan(p *Path, innerPath *Path) (Node, outputLayout) {
	const kind = "PathNestLoop(foreign)"
	outerPath := p.Children[0]
	if outerPath == nil || outerPath.Rel == nil || innerPath.RequiredOuter&^outerPath.Rel.Relids != 0 {
		panic("createPlan: the outer side of a nested loop does not supply the parameters of a foreign scan")
	}
	jt := planJoinTypeFor(p, kind)
	if jt == JoinTypeRight {
		panic("createPlan: nested loop over a parameterized foreign scan with jointype RIGHT")
	}
	in := joinInputsFor(p, kind, outerPath, innerPath)
	outerLay := in.lay[:len(in.outer.Output())]
	bindForeignParams(in.inner, innerPath.Rel, outerLay, 1)
	return &Join{
		pos:         in.outer.Pos(),
		Type:        jt,
		Algo:        JoinAlgoNestedLoop,
		Lateral:     true,
		Left:        in.outer,
		Right:       in.inner,
		Predicate:   in.joinPredicate(kind, nil, p.Residual, p.ecClausesLast()),
		InnerUnique: p.InnerUnique,
		schema:      in.publishedSchema(jt),
		SJInfo:      p.SJInfo,
	}, in.publishedLayout(jt)
}

// bindForeignParams rewrites the expressions of a parameterized scan that
// createForeignScanPlan just built. In them the columns of the join search are
// still the original ones, and those of the relation in LocalQuals are the
// scan's. level is 1, or nestLoopParamLevel for a scan that moveBelowParamLoop
// still has to see.
func bindForeignParams(n Node, rel *RelOptInfo, outerLay outputLayout, level int) {
	if pr, isProject := n.(*Project); isProject { // createAppendMemberPlan
		n = pr.Child
	}
	scan, ok := n.(*ForeignScan)
	if f, isFilter := n.(*Filter); isFilter {
		scan, ok = f.Child.(*ForeignScan)
		if ok {
			f.Predicate = bindOuterRow(f.Predicate, len(scan.schema), outerLay, level)
		}
	}
	if !ok {
		panic(fmt.Sprintf("createPlan: a parameterized foreign scan was built as %T", n))
	}
	// FdwExprs are values for the remote server: no column of the relation.
	exprs := make([]Expr, len(scan.FdwExprs))
	for i, e := range scan.FdwExprs {
		exprs[i] = bindOuterRow(e, 0, outerLay, level)
	}
	scan.FdwExprs = exprs
	recheck := make([]Expr, len(scan.recheck))
	for i, e := range scan.recheck {
		recheck[i] = bindOuterRow(e, len(scan.schema), outerLay, level)
	}
	scan.recheck = recheck
}

// bindOuterRow makes the columns from index own on, which are own more than
// their coordinate in the join search, references to the outer row, and moves
// the outer references that are there already one level out.
func bindOuterRow(e Expr, own int, outerLay outputLayout, level int) Expr {
	index := outerLay.bindingIndex()
	out, ok := e, true
	if level == 1 {
		out, ok = raiseOuterRefs(e)
	}
	if ok {
		out, ok = cloneExprRefs(out, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
			cr, isCol := n.(*ColumnRef)
			if !isCol || cr.Index < own {
				return n
			}
			at, found := index[cr.Index-own]
			if !found {
				panic(fmt.Sprintf("createPlan: column %s is not in the outer row of a foreign scan", cr.Name))
			}
			return &OuterColumnRef{pos: cr.Pos(), Level: level, Index: at,
				Name: cr.Name, Type: cr.Type, SourceTableIdx: cr.SourceTableIdx}
		}})
	}
	if !ok {
		panic("createPlan: an expression of a parameterized foreign scan cannot be bound to the outer row")
	}
	return out
}

// localJoinQual moves a clause from the coordinates of the join search to those
// bindForeignParams expects.
func (c *FdwRelContext) localJoinQual(e Expr) (Expr, error) {
	own := len(c.Scan.schema)
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		cr, isCol := n.(*ColumnRef)
		if !isCol {
			return n
		}
		cp := *cr
		if i := cr.Index - c.Offset; i >= 0 && i < own {
			cp.Index = i
		} else {
			cp.Index += own
		}
		return &cp
	}})
	if !ok {
		return nil, &PlanError{Code: "XX000", Message: "a join clause of a foreign table cannot be rewritten"}
	}
	return out, nil
}
