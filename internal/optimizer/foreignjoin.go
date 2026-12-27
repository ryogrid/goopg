package optimizer

import (
	"maps"
	"math/bits"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Joins of foreign tables of one server that the server computes. In a plan
// such a join is a ForeignScan too, with the joined tables in Rels and a Table
// that only describes the output, as PostgreSQL's node with scanrelid 0.

// FdwJoinRoutine is implemented by a wrapper that can join on the server.
type FdwJoinRoutine interface {
	FdwPlanRoutine
	// GetForeignJoinPaths can add paths for the join c with c.AddPath. It is
	// called once for a set of relations, for the pair the join search tried
	// first. The rows and the width it sets in c.Rel replace goopg's estimates.
	GetForeignJoinPaths(c *FdwRelContext) error
}

// FdwJoin describes the join of an FdwRelContext. Its expressions are in the
// coordinates of the join search.
type FdwJoin struct {
	// Type is JoinInner, JoinLeft, JoinFull or JoinSemi. A semi join returns
	// columns of the outer side only.
	Type         parser.JoinType
	Outer, Inner *FdwRelContext
	// On are the conditions of an outer join, which decide whether a row has a
	// partner. Filters are those that a row of the result has to meet: all
	// conditions of an inner or semi join, and those of WHERE above an outer
	// join.
	On, Filters []Expr
	// OnSel is the selectivity of On.
	OnSel float64
	// FilterImplied tells which Filters come from an equivalence class.
	FilterImplied []bool
}

// foreignRelCol is a column of a relation under a join, as an output column.
type foreignRelCol struct {
	rel *ForeignScan
	col int
}

// BaseRels are the tables a scan reads: itself, or those of a join.
func (n *ForeignScan) BaseRels() []*ForeignScan {
	if n.Rels != nil {
		return n.Rels
	}
	return []*ForeignScan{n}
}

// RelColumn is the table and the column that output column i of a join shows,
// or nil if it is computed.
func (n *ForeignScan) RelColumn(i int) (*ForeignScan, int) {
	if n.Rels == nil {
		return n, i
	}
	if i < 0 || i >= len(n.relCols) {
		return nil, 0
	}
	return n.relCols[i].rel, n.relCols[i].col
}

// BaseContexts are the contexts of the tables of c.
func (c *FdwRelContext) BaseContexts() []*FdwRelContext {
	switch {
	case c.Join != nil:
		return append(slices.Clone(c.Join.Outer.BaseContexts()), c.Join.Inner.BaseContexts()...)
	case c.Upper != nil:
		return c.Upper.Input.BaseContexts()
	}
	return []*FdwRelContext{c}
}

// column is the coordinate of an output column.
func (c *FdwRelContext) column(i int) int {
	if c.columns != nil {
		return c.columns[i]
	}
	return c.Offset + i
}

// OutputColumn is the output column with a coordinate of the join search, or -1.
func (c *FdwRelContext) OutputColumn(coord int) int {
	if c.columns != nil {
		return slices.Index(c.columns, coord)
	}
	if i := coord - c.Offset; i >= 0 && i < len(c.Scan.schema) {
		return i
	}
	return -1
}

// userOID is the role that accesses the relation.
func (c *FdwRelContext) userOID() uint32 {
	s := c.Scan
	return c.Env.Session.FdwUserOID(s.PrivilegeCheckRole, s.PrivilegeCheckRoleSet)
}

// sameForeignServer is the test of set_foreign_rel_properties: one server, and
// one user there.
func sameForeignServer(a, b *FdwRelContext) bool {
	return a != nil && b != nil && a.Scan.Server != nil && b.Scan.Server != nil &&
		a.Scan.Server.OID == b.Scan.Server.OID && a.userOID() == b.userOID()
}

// addForeignJoinPaths is the last step of add_paths_to_joinrel. Upstream takes
// it for each pair and both directions, but a wrapper looks at the first only.
func (s *searchCtx) addForeignJoinPaths(joinrel, outer, inner *RelOptInfo, clauses []*restrictInfo, sj *SpecialJoinInfo) error {
	if joinrel.foreign != nil || !sameForeignServer(outer.foreign, inner.foreign) {
		return nil
	}
	j := &FdwJoin{Type: parser.JoinInner, Outer: outer.foreign, Inner: inner.foreign, OnSel: 1}
	// A remote query has no place for a value that is computed below its join.
	usable := !slices.ContainsFunc(s.holders, func(at RelSet) bool {
		return relsSubset(at, joinrel.Relids) && at != joinrel.Relids
	})
	if sj != nil {
		j.Type = sj.Jointype
		usable = usable && (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinFull || sj.Jointype == parser.JoinSemi) && !sj.NullAware &&
			relsSubset(sj.MinLefthand, outer.Relids) && relsSubset(sj.MinRighthand, inner.Relids)
		if j.Type == parser.JoinSemi && s.classReadAbove(inner.Relids, joinrel.Relids) {
			usable = false
		}
	}
	var plain, implied, onEqual []Expr
	for _, ri := range clauses {
		if ri == nil {
			continue
		}
		if !ri.pushedDown && (!relsOverlap(ri.relids, outer.Relids) || !relsOverlap(ri.relids, inner.Relids)) {
			continue // the input checked it
		}
		if !onlyInitPlans(ri.clause) {
			usable = false
		}
		switch {
		case ri.pushedDown:
			plain = append(plain, ri.clause)
		case j.Type == parser.JoinLeft || j.Type == parser.JoinFull:
			j.OnSel *= s.joinClauseSelectivity(ri)
			// distribute_qual_to_rels puts the clauses that can be merged aside.
			if ri.isEquijoin && !ri.ojHeld {
				onEqual = append(onEqual, ri.clause)
			} else {
				j.On = append(j.On, ri.clause)
			}
		case ri.isEquijoin && !ri.ojHeld && ri.ecID != noEquivClass:
			implied = append(implied, s.derivedEquality(ri, outer.Relids))
		default:
			plain = append(plain, ri.clause)
		}
	}
	if j.Type == parser.JoinSemi {
		j.OnSel = s.semiAntiJoinFactorsFor(outer, inner, j.Type, clauses).outerMatchFrac
	}
	slices.SortStableFunc(j.On, func(a, b Expr) int { return a.Pos() - b.Pos() })
	j.On = append(j.On, onEqual...)
	// build_joinrel_restrictlist appends the clauses of equivalence classes.
	j.Filters = append(plain, implied...)
	j.FilterImplied = make([]bool, len(j.Filters))
	for i := range implied {
		j.FilterImplied[len(plain)+i] = true
	}

	c := newForeignJoinContext(outer.foreign.Env, joinrel, j)
	c.search = s
	if !s.foreignPathkeys {
		c.QueryPathkeys = s.queryPathkeysIn(joinrel)
	} else if !s.queryPathkeysCut {
		c.QueryPathkeys = s.queryPathkeys
	}
	joinrel.foreign = c
	r, ok := c.Scan.Routine.(FdwJoinRoutine)
	if !ok || !usable || !c.joinable() {
		return nil
	}
	if len(c.rowCopies()) > 0 {
		if c.localPath = localJoinPath(joinrel); c.localPath == nil {
			return nil // GetExistingLocalJoinPath found none
		}
	}
	c.Needed = s.foreignJoinNeed(c, joinrel.Relids)
	joinrel.Width = c.NeededWidth()
	c.costing = true
	err := r.GetForeignJoinPaths(c)
	c.costing = false
	if err != nil {
		return noteFdwError(c.Env.Cat, err)
	}
	return nil
}

// classReadAbove is what semijoin_target_ok finds for equivalence classes: a join
// above joinrel can compare any member of a class, so a column of inner that is
// in one with a relation outside joinrel is in the reltarget of joinrel
// (generate_base_implied_equalities).
func (s *searchCtx) classReadAbove(inner, joinrel RelSet) bool {
	return len(s.classColumnsAbove(inner, joinrel)) > 0
}

// classColumnsAbove are the members of classes that have relations outside joinrel
// too, as far as they are columns of rels.
func (s *searchCtx) classColumnsAbove(rels, joinrel RelSet) []Expr {
	sides := func(yield func(id int, side RelSet, e Expr)) {
		for _, ri := range s.clauses.all {
			if ri == nil || !ri.isEquijoin || ri.ecID == noEquivClass {
				continue
			}
			yield(ri.ecID, ri.leftRelids, ri.leftKey)
			yield(ri.ecID, ri.rightRelids, ri.rightKey)
		}
	}
	classes, above := map[int]RelSet{}, map[int]bool{}
	sides(func(id int, side RelSet, _ Expr) {
		if relsSubset(side, rels) {
			classes[id] |= side
		}
	})
	sides(func(id int, side RelSet, _ Expr) {
		if in := classes[id]; in != 0 && !relsSubset(side, joinrel) {
			// The clause of an outer join makes its sides no members of one class.
			_, sameSide := s.nullableSidesOf(side | in)
			above[id] = above[id] || sameSide
		}
	})
	var out []Expr
	sides(func(id int, side RelSet, e Expr) {
		if above[id] && relsSubset(side, rels) {
			out = append(out, e)
		}
	})
	return out
}

// derivedEquality writes an equality of an equivalence class with the outer side
// on the left, unless it was written already (derive).
func (s *searchCtx) derivedEquality(ri *restrictInfo, outer RelSet) Expr {
	first, ok := s.fdwDerived[ri]
	if !ok {
		first = ri.leftRelids
		if !relsSubset(first, outer) {
			first = ri.rightRelids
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
	return &BinaryOp{pos: ri.clause.Pos(), Op: parser.OpEq, Left: left, Right: right}
}

// joinable rejects joins whose rows would need more than their columns.
func (c *FdwRelContext) joinable() bool {
	seen := map[int]bool{}
	for _, b := range c.BaseContexts() {
		if b.Scan.target && !c.joinsOfTargetOK() {
			return false
		}
		if b.Scan.NeedCtid && !b.Scan.CtidColumn || b.Scan.SkipIfVanished || b.Scan.RTIndex <= 0 || seen[b.Scan.RTIndex] {
			return false
		}
		seen[b.Scan.RTIndex] = true
	}
	return true
}

// onlyInitPlans reports whether every subquery of e is computed once for the
// statement, so that its value can be a parameter.
func onlyInitPlans(e Expr) bool {
	ok := true
	walkForeignExpr(e, func(x Expr) {
		if sq, isSub := x.(*SubqueryExpr); isSub && sq.IsNonCorrelated {
			return
		}
		_, isExists := x.(*ExistsExpr)
		_, isArray := x.(*ArraySubqueryExpr)
		if (isExists || isArray) && SublinkIsInitPlan(x) {
			return
		}
		if len(ExprSubplans(x)) > 0 {
			ok = false
		}
	})
	return ok
}

// newForeignJoinContext makes the context and the prototype of the scan. The
// output has the columns of the inputs by their coordinates.
func newForeignJoinContext(env *FdwEnv, rel *RelOptInfo, j *FdwJoin) *FdwRelContext {
	c := &FdwRelContext{Env: env, Rel: rel, Join: j}
	proto := *j.Outer.BaseContexts()[0].Scan
	scan := &proto
	scan.PlanCost, scan.searchedTree, scan.InitPlanCharge = PlanCost{}, searchedTree{}, InitPlanCharge{}
	scan.Alias, scan.RTIndex, scan.RTID, scan.RowMark = "", 0, 0, 0
	scan.CtidColumn, scan.NeedCtid, scan.MarkCtid, scan.TableoidColumn, scan.need = false, false, false, false, nil
	scan.marker, scan.Known = false, nil
	scan.rowCopies, scan.recheck, scan.localJoin, scan.localCols = nil, nil, nil, nil
	scan.LockParentOID, scan.InheritParentOID, scan.SkipIfVanished = 0, 0, false
	scan.schema, scan.relCols, scan.Rels = nil, nil, nil
	for _, b := range c.BaseContexts() {
		scan.Rels = append(scan.Rels, b.Scan)
	}
	scan.Table = &catalog.Table{ForeignServerName: proto.Table.ForeignServerName, DBOid: proto.Table.DBOid}

	inputs := []*FdwRelContext{j.Outer}
	if j.Type != parser.JoinSemi {
		inputs = append(inputs, j.Inner)
	}
	type column struct {
		coord int
		in    *FdwRelContext
		at    int
	}
	var cols []column
	for _, in := range inputs {
		for i := range in.Scan.schema {
			cols = append(cols, column{in.column(i), in, i})
		}
	}
	slices.SortStableFunc(cols, func(a, b column) int { return a.coord - b.coord })
	for i, col := range cols {
		base, at := col.in.Scan.RelColumn(col.at)
		stored := catalog.Column{Name: "ctid", Type: catalog.Type{Name: "tid"}}
		if at < len(base.Table.Columns) {
			stored = base.Table.Columns[at]
		} else if base.TableoidColumn && at == len(base.schema)-1 {
			stored = catalog.Column{Name: "tableoid", Type: catalog.Type{Name: "oid"}}
		}
		stored.Ordinal = i
		c.columns = append(c.columns, col.coord)
		scan.schema = append(scan.schema, col.in.Scan.schema[col.at])
		scan.relCols = append(scan.relCols, foreignRelCol{base, at})
		if base.marker && at == len(base.schema)-1 && !slices.ContainsFunc(c.nullable(), func(b *FdwRelContext) bool { return b.Scan == base }) {
			scan.Known = append(scan.Known, KnownColumn{i, base.Table.OID})
		}
		scan.Table.Columns = append(scan.Table.Columns, stored)
	}
	c.Scan = scan
	return c
}

// foreignJoinNeed is the reltarget of a join as output columns: what is read
// above it. A condition that the join takes care of does not count.
func (s *searchCtx) foreignJoinNeed(c *FdwRelContext, relids RelSet) []bool {
	done := map[int][]Expr{}
	var open []Expr
	for _, ri := range s.clauses.all {
		if ri == nil {
			continue
		}
		pos := ri.clause.Pos()
		if relsSubset(ri.relids, relids) {
			if _, isOpen := done[pos]; !isOpen || done[pos] != nil {
				done[pos] = append(done[pos], ri.clause)
			}
		} else {
			done[pos] = nil
			open = append(open, ri.clause)
		}
	}
	for _, sub := range c.subproblems() {
		for _, ri := range sub.clauses.all {
			if pos := ri.clause.Pos(); done[pos] != nil || !hasKey(done, pos) {
				done[pos] = append(done[pos], ri.clause)
			}
		}
	}
	var quals []Expr
	for _, list := range done {
		quals = append(quals, list...)
	}
	open = append(open, s.classColumnsAbove(relids, relids)...)
	return foreignNeedAbove(c, func(*foreignNeed) []Expr { return quals }, open)
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// subproblems are the searches that made the joins below c, other than its own.
func (c *FdwRelContext) subproblems() []*searchCtx {
	var out []*searchCtx
	if c.Join == nil {
		return nil
	}
	for _, in := range []*FdwRelContext{c.Join.Outer, c.Join.Inner} {
		if in.Join != nil && in.search != nil && in.search != c.search {
			out = append(out, in.search)
		}
		out = append(out, in.subproblems()...)
	}
	return out
}

// semiJoinRestrictions are the restrictions of the relations in c that a semi join
// checks.
func (c *FdwRelContext) semiJoinRestrictions() (out []Expr) {
	if c.Join == nil {
		return nil
	}
	if c.Join.Type == parser.JoinSemi {
		for _, b := range c.Join.Inner.BaseContexts() {
			out = append(out, b.Restrict...)
		}
	} else {
		out = c.Join.Inner.semiJoinRestrictions()
	}
	return append(out, c.Join.Outer.semiJoinRestrictions()...)
}

// foreignNeedAbove finds the output columns that something other than the
// conditions that are done reads, by the query they are in.
func foreignNeedAbove(c *FdwRelContext, done func(*foreignNeed) []Expr, open []Expr) []bool {
	out := make([]bool, len(c.Scan.schema))
	pulled := c.semiJoinRestrictions()
	var restrict []Expr // an EXISTS can have some of more than one relation
	for _, b := range c.BaseContexts() {
		restrict = append(restrict, b.Restrict...)
	}
	for _, b := range c.BaseContexts() {
		quals := append(slices.Clone(done(b.Scan.need)), restrict...)
		if b.Scan.need != nil {
			// Also those of a pulled-up sublink, which has a need of its own.
			var scans []*ForeignScan
			for _, o := range c.BaseContexts() {
				scans = append(scans, o.Scan)
			}
			quals = append(quals, b.Scan.need.impliedIn(scans...)...)
		}
		need := b.Scan.need
		if _, whole := need.rowValue(b.Scan); whole {
			need = need.withoutRow(b.Scan)
		}
		read := need.columnsAbove(b.Scan, quals, pulled)
		for i := range read {
			if at := c.OutputColumn(b.Offset + i); at >= 0 && read[i] {
				out[at] = true
			}
		}
	}
	for _, e := range open {
		walkForeignExpr(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok {
				if at := c.OutputColumn(cr.Index); at >= 0 {
					out[at] = true
				}
			}
		})
		if exprHasSublinkPlan(e) {
			for i := range out {
				out[i] = true
			}
		}
	}
	return out
}

// columnsAbove is columns for a relation under a join that checked quals. The
// planner's clause and the conjunct as written are only taken for the same if
// they name the same columns: a clause derived from others has the position of
// one of them. pulled are the restrictions of relations of sublinks: the conjunct
// that had such a sublink is done only if they are.
func (n *foreignNeed) columnsAbove(scan *ForeignScan, quals, pulled []Expr) []bool {
	if n == nil {
		return n.columns(scan, quals)
	}
	// A condition can also come back changed, or as several (an IN). It is done
	// if everything it reads is read by those of quals.
	covered := map[foreignRefPos]bool{}
	for _, q := range slices.Concat(quals, pulled) {
		walkForeignExpr(q, func(e Expr) {
			if x, ok := e.(*ColumnRef); ok {
				covered[foreignRefPos{x.Name, x.Pos()}] = true
			}
			if x, ok := e.(*OuterColumnRef); ok {
				covered[foreignRefPos{x.Name, x.Pos()}] = true
			}
		})
	}
	done := map[*foreignConjunct]bool{}
	for i := range n.conjuncts {
		c := &n.conjuncts[i]
		done[c] = !c.ambiguous && len(c.refs.at) > 0 && !slices.ContainsFunc(c.refs.at, func(r foreignRefPos) bool {
			return r.pos <= 0 || !covered[r]
		})
	}
	var same []Expr
	for _, q := range quals {
		names := map[string]bool{}
		walkForeignExpr(q, func(e Expr) {
			if cr, ok := e.(*ColumnRef); ok {
				names[cr.Name] = true
			}
		})
		for i := range n.conjuncts {
			c := &n.conjuncts[i]
			if c.pos != q.Pos() || len(c.refs.cols) != len(names) {
				continue
			}
			match := true
			for name := range names {
				match = match && c.refs.cols[name] != nil
			}
			if match {
				same = append(same, q)
				break
			}
		}
	}
	return n.columnsBut(scan, same, done)
}

// OutputRef is output column i in the coordinates of the relation's
// expressions.
func (c *FdwRelContext) OutputRef(i int) Expr {
	col := c.Scan.schema[i]
	at := i
	if c.Join != nil {
		at = c.columns[i]
	}
	return &ColumnRef{pos: c.Scan.pos, Index: at, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}
}

// ToOutput moves expressions to the columns of the relation's scan.
func (c *FdwRelContext) ToOutput(list []Expr) ([]Expr, error) {
	if c.Upper != nil {
		return c.Upper.toOutput(list)
	}
	if c.Join == nil {
		return list, nil
	}
	return c.allToOutput(list)
}

// Target is the reltarget: the needed output columns, for a query's last join in
// the order of its target list. -n stands for a copy of the row of the relation
// with RTIndex n.
func (c *FdwRelContext) Target() []int {
	return slices.DeleteFunc(c.target(), func(i int) bool {
		return slices.ContainsFunc(c.Scan.Known, func(k KnownColumn) bool { return k.Column == i })
	})
}

func (c *FdwRelContext) target() []int {
	var out []int
	if c.Join != nil && (c.costing || c.search == nil || !c.search.isWholeQuery(c.Rel.Relids)) {
		for _, in := range []*FdwRelContext{c.Join.Outer, c.Join.Inner} {
			for _, i := range in.target() {
				if i < 0 {
					if in == c.Join.Outer || c.Join.Type != parser.JoinSemi {
						out = append(out, i)
					}
				} else if at := c.OutputColumn(in.column(i)); at >= 0 && c.Needed[at] {
					out = append(out, at)
				}
			}
		}
		return out
	}
	rank := map[int]int{}
	var conds []int // the columns that only conditions read
	var returned []int
	needed := c.Needed
	if c.Join == nil && c.read != nil {
		needed = c.read // the copy of the row has the others
	}
	for _, b := range c.BaseContexts() {
		if at, whole := b.Scan.need.rowValue(b.Scan); whole {
			rank[-b.Scan.RTIndex] = at
			if inReturning := b.Scan.need.returned > 0 && at >= b.Scan.need.returned-1; !inReturning {
				out = append(out, -b.Scan.RTIndex)
			} else if !b.Scan.copiesRow() {
				returned = append(returned, -b.Scan.RTIndex)
			}
			if c.Join == nil {
				needed = c.Scan.need.withoutRow(c.Scan).columns(c.Scan, c.Restrict)
			}
		}
	}
	for i := range needed {
		if needed[i] {
			var inList bool
			if rank[i], inList = c.firstUse(i); inList {
				if rel, _ := c.Scan.RelColumn(i); rel != nil && rel.need != nil && rel.need.returned > 0 && rank[i] >= rel.need.returned-1 {
					returned = append(returned, i)
					continue
				}
				out = append(out, i)
			} else {
				conds = append(conds, i)
			}
		}
	}
	byRank := func(a, b int) int { return rank[a] - rank[b] }
	slices.SortStableFunc(out, byRank)
	slices.SortStableFunc(conds, byRank)
	slices.SortStableFunc(returned, byRank)
	copies := c.rowCopies()
	slices.SortStableFunc(copies, func(a, b *FdwRelContext) int { return a.Scan.markOrder() - b.Scan.markOrder() })
	for _, b := range copies {
		if !slices.Contains(out, -b.Scan.RTIndex) {
			out = append(out, -b.Scan.RTIndex)
		}
	}
	return slices.Concat(out, returned, conds)
}

// FdwRowRef is a relation in a join whose row is read as a value. It is NULL if
// an outer join put NULLs in place of the row, but not if the row has only
// NULLs. Columns are its output columns.
type FdwRowRef struct {
	Rel     *FdwRelContext
	Columns []int
}

// RowRefs lists the relations of an outer join for which the difference
// matters.
func (c *FdwRelContext) RowRefs() []FdwRowRef {
	var out []FdwRowRef
	for _, b := range c.nullable() {
		if !b.Scan.need.readsRow(b.Scan) {
			continue
		}
		r := FdwRowRef{Rel: b}
		for i := range b.Scan.schema {
			if at := c.OutputColumn(b.Offset + i); at >= 0 {
				r.Columns = append(r.Columns, at)
			}
		}
		if len(r.Columns) > 0 {
			out = append(out, r)
		}
	}
	return out
}

// RowValues are the relations of a join whose rows the query names in its lists.
// Target has each as one value, for the columns that are given.
func (c *FdwRelContext) RowValues() []FdwRowRef {
	var out []FdwRowRef
	if c.Join == nil {
		return nil
	}
	for _, b := range c.BaseContexts() {
		if _, whole := b.Scan.need.rowValue(b.Scan); !whole {
			continue
		}
		r := FdwRowRef{Rel: b}
		for i, col := range b.Scan.Table.Columns {
			if at := c.OutputColumn(b.Offset + i); at >= 0 && !col.Dropped {
				r.Columns = append(r.Columns, at)
			}
		}
		out = append(out, r)
	}
	return out
}

// rowValue finds the first use of the name of scan as a value in the lists of the
// query, as firstUse counts them.
func (n *foreignNeed) rowValue(scan *ForeignScan) (at int, ok bool) {
	if n == nil || n.all || n.rows || n.wholeRow || scan.renamed || scan.member {
		return 0, false
	}
	alias := scan.nameInQuery()
	if schemaHasColumn(scan.schema, alias) || slices.ContainsFunc(scan.Table.Columns, func(c catalog.Column) bool { return isVirtual(&c) }) {
		return 0, false // PostgreSQL has a ROW() of the columns if some are virtual
	}
	at = slices.Index(n.refs.seq, foreignRef{"", alias})
	return at, at >= 0
}

// withoutRow is n without the uses of the name of scan as a value.
func (n *foreignNeed) withoutRow(scan *ForeignScan) *foreignNeed {
	out := *n
	out.refs.cols = maps.Clone(n.refs.cols)
	alias := scan.nameInQuery()
	by := maps.Clone(out.refs.cols[alias])
	delete(by, "")
	out.refs.cols[alias] = by
	return &out
}

// nullable are the relations an outer join of c can replace by NULLs.
func (c *FdwRelContext) nullable() []*FdwRelContext {
	switch {
	case c.Join == nil:
		return nil
	case c.Join.Type == parser.JoinFull:
		return c.BaseContexts()
	case c.Join.Type == parser.JoinLeft:
		return append(slices.Clone(c.Join.Outer.nullable()), c.Join.Inner.BaseContexts()...)
	}
	return append(slices.Clone(c.Join.Outer.nullable()), c.Join.Inner.nullable()...)
}

// readsRow reports whether the query uses the row of scan as a value.
func (n *foreignNeed) readsRow(scan *ForeignScan) bool {
	if n == nil || n.rows {
		return true
	}
	alias := scan.nameInQuery()
	reads := func(refs *foreignRefs) bool {
		return slices.ContainsFunc(refs.seq, func(r foreignRef) bool {
			return r.col == foreignRowRef && (r.qual == "" || r.qual == alias || r.qual == scan.needKey) ||
				r.qual == "" && r.col == alias && !schemaHasColumn(scan.schema, alias)
		})
	}
	return reads(&n.refs) || slices.ContainsFunc(n.conjuncts, func(c foreignConjunct) bool { return reads(&c.refs) })
}

// isWholeQuery reports whether a join has all relations of the query.
func (s *searchCtx) isWholeQuery(relids RelSet) bool {
	return !s.partOfQuery && bits.OnesCount64(uint64(relids)) == len(s.relInfos)
}

// firstUse orders the output columns by where the query names them first, and
// tells whether that is outside of its conditions.
func (c *FdwRelContext) firstUse(i int) (n int, inList bool) {
	rel, col := c.Scan.RelColumn(i)
	if rel == nil || rel.need == nil {
		return 0, true
	}
	alias := rel.nameInQuery()
	name, key := rel.schema[col].Name, rel.needKey
	_, whole := rel.need.rowValue(rel)
	find := func(refs *foreignRefs) bool {
		for _, r := range refs.seq {
			if (r.qual == "" || r.qual == alias || r.qual == key) && (r.col == name || r.col == "*" || r.col == foreignRowRef || r.qual == "" && r.col == alias && !whole) {
				return true
			}
			n++
		}
		return false
	}
	if find(&rel.need.refs) {
		return n, true
	}
	for j := range rel.need.conjuncts {
		if find(&rel.need.conjuncts[j].refs) {
			break
		}
	}
	return n, false
}

// toOutput moves an expression from the coordinates of the join search to the
// columns of the join.
func (c *FdwRelContext) toOutput(e Expr) (Expr, bool) {
	found := true
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		cr, isCol := n.(*ColumnRef)
		if !isCol {
			return n
		}
		cp := *cr
		if cp.Index = c.OutputColumn(cr.Index); cp.Index < 0 {
			found = false
		}
		return &cp
	}})
	return out, ok && found
}

func (c *FdwRelContext) allToOutput(list []Expr) ([]Expr, error) {
	out := make([]Expr, len(list))
	for i, e := range list {
		n, ok := c.toOutput(e)
		if !ok {
			return nil, &PlanError{Code: "XX000", Message: "a condition of a foreign join cannot be rewritten"}
		}
		out[i] = n
	}
	return out, nil
}

// foreignJoinLayout is the layout of the scan a PathForeign is built as.
func foreignJoinLayout(rel *RelOptInfo, n Node) outputLayout {
	if rel.foreign == nil || rel.foreign.columns == nil {
		return baseRelLayout(rel, n)
	}
	return slices.Clone(outputLayout(rel.foreign.columns))
}

// isColumnProject reports a projection that only moves columns or fills in
// NULLs for those nobody reads.
func isColumnProject(p *Project) bool {
	for _, t := range p.Targets {
		if _, ok := t.(*ColumnRef); ok {
			continue
		}
		if _, ok := t.(*NullConst); !ok {
			return false
		}
	}
	return true
}

// RelationIndex is a number for the relation that no other of the query has: the
// length of the range table and the position in join_rel_list.
func (c *FdwRelContext) RelationIndex() int {
	n := 0
	for _, b := range c.BaseContexts() {
		n = max(n, b.Scan.rtableLen, b.Scan.RTIndex)
	}
	if c.search == nil {
		return n + c.joinNumber
	}
	return n + c.search.joinRelsBefore + c.search.joinRelCount()
}

// foreignPathOf looks through sorts for a foreign path that is all of p.
func foreignPathOf(p *Path) *Path {
	for p != nil && p.Kind != PathForeign {
		if len(p.Children) != 1 || p.Kind != PathSort {
			return nil
		}
		p = p.Children[0]
	}
	return p
}

// IsColumnProject reports a Project that no targetlist of PostgreSQL stands
// for: it moves the columns of a foreign join to where the query expects them.
func (n *ForeignScan) IsColumnProject(p *Project) bool { return n.Rels != nil && isColumnProject(p) }
