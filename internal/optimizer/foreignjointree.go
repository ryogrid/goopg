package optimizer

import (
	"math"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The join search declines some FROM lists, such as those with a LATERAL item
// that is not flattened. Their joins stay as written. This pass
// then offers each of them to the foreign data wrapper, from the bottom up. What
// the search has planned stays: it can rely on the order of a foreign join.

// foreignTree is a part of such a FROM list: a relation or a join.
type foreignTree struct {
	node Node // as it stands in the plan
	// coords are the coordinates of the output columns of node, which no other
	// column of the tree has. One without a value has -1.
	coords      []int
	join        *Join
	left, right *foreignTree
	// on and where are the conditions of the join and those checked above it.
	on, where []Expr
	// need is what the query that wrote the join reads.
	need *foreignNeed
	// inner marks the relations of a subquery, whose plan is node.
	inner bool
	// searched says that node is a join of the query itself, which the join search
	// has planned.
	searched bool
	// read are the coordinates that the query reads of a subquery, other than in
	// the conditions of its joins; nil if that is not known.
	read map[int]bool
	// scan and quals are those of a foreign relation.
	scan  *ForeignScan
	quals []Expr
	first int // the coordinate of its first column

	ctx *FdwRelContext
	// local is the cost without this join being sent.
	local float64
}

// pushForeignJoinTrees replaces joins of unplanned foreign scans in the FROM
// list n by foreign joins.
func pushForeignJoinTrees(n Node, ctx *resolveContext, cat catalog.Catalog) (Node, error) {
	if len(searchedTreePathkeys(n)) > 0 {
		return n, nil
	}
	b, t, err := foreignTreeOf(n, ctx, cat, false)
	if t == nil || err != nil {
		return n, noteFdwError(cat, err)
	}
	out, err := b.finish(t)
	if err != nil {
		return n, noteFdwError(cat, err)
	}
	return out, nil
}

// pushForeignSubqueries does so before the join search, if the server can do
// all of n and a subquery is in the way. The search takes a subquery under an
// outer join for a relation of its own, while PostgreSQL pulls it up.
func pushForeignSubqueries(n Node, ctx *resolveContext, cat catalog.Catalog) (Node, error) {
	_, t, err := foreignTreeOf(n, ctx, cat, true)
	if t == nil || err != nil || !t.cheaper() {
		return nil, noteFdwError(cat, err)
	}
	out, err := t.pushed()
	return out, noteFdwError(cat, err)
}

// foreignTreeOf makes the tree of n and its paths. It is nil if there is
// nothing to do.
func foreignTreeOf(n Node, ctx *resolveContext, cat catalog.Catalog, onlySubqueries bool) (*foreignTreeBuilder, *foreignTree, error) {
	if st := planStateOf(cat); st == nil || !st.foreignLeaves || ctx.foreignNeed == nil {
		return nil, nil, nil
	}
	b := &foreignTreeBuilder{cat: cat, need: ctx.foreignNeed, rtLen: ctx.foreignRTLen, bodies: ctx.foreignBodies}
	t := b.build(n)
	if t.join == nil || t.inner || b.opaque || onlySubqueries && (b.other || !b.subqueries) {
		return nil, nil, nil
	}
	for _, scan := range b.scans {
		scan.rtableLen = b.rtLen
	}
	if !b.need.namesRow(ctx.bindings) {
		t.setRead(b.need, t.otherNames(ctx), t.checked())
	}
	return b, t, b.offer(t)
}

func (t *foreignTree) cheaper() bool {
	return t.ctx != nil && t.ctx.Rel.CheapestTotal.Cost.Total <= t.local
}

type foreignTreeBuilder struct {
	cat          catalog.Catalog
	need         *foreignNeed
	next, number int
	rtLen        int
	bodies       []foreignRTBody // of the subqueries that come next
	all          []*foreignTree  // the joins
	scans        []*ForeignScan
	names        []string // of the columns of the query's relations
	// subqueries and other tell whether there are subqueries of foreign tables,
	// and relations that are not foreign.
	subqueries, other bool
	// opaque says that something reads columns nobody knows.
	opaque bool
}

func (b *foreignTreeBuilder) newCoords(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = b.next
		b.next++
	}
	return out
}

func (b *foreignTreeBuilder) build(n Node) *foreignTree {
	var where []Expr
	node := n
	for {
		f, ok := node.(*Filter)
		if !ok {
			break
		}
		if _, isJoin := f.Child.(*Join); !isJoin {
			if _, isFilter := f.Child.(*Filter); !isFilter {
				break
			}
		}
		where = append(where, splitAnd(f.Predicate)...)
		node = f.Child
	}
	j, ok := node.(*Join)
	if !ok {
		return b.leaf(n)
	}
	t := &foreignTree{node: n, join: j, need: b.need}
	t.left, t.right = b.build(j.Left), b.build(j.Right)
	merged := append(append([]int(nil), t.left.coords...), t.right.coords...)
	t.coords = merged[:min(len(merged), len(j.Output()))]
	var on []Expr
	if j.Predicate != nil {
		on = splitAnd(j.Predicate)
	}
	var okOn, okWhere bool
	t.on, okOn = moveToCoords(on, merged)
	t.where, okWhere = moveToCoords(where, merged)
	if !okOn || !okWhere {
		b.opaque = true
		return &foreignTree{node: n, coords: t.coords}
	}
	b.all = append(b.all, t)
	return t
}

// moveToCoords moves conditions from the columns of a node to coordinates, and
// leaves out those that are always true.
func moveToCoords(list []Expr, coords []int) ([]Expr, bool) {
	var out []Expr
	for _, e := range list {
		if c, ok := e.(*BooleanConst); ok && c.Value {
			continue
		}
		found := true
		moved, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
			cr, isCol := x.(*ColumnRef)
			if !isCol {
				return x
			}
			cp := *cr
			if cr.Index < 0 || cr.Index >= len(coords) || coords[cr.Index] < 0 {
				found = false
			} else {
				cp.Index = coords[cr.Index]
			}
			return &cp
		}})
		if !ok || !found {
			return nil, false
		}
		out = append(out, moved)
	}
	return out, true
}

func (b *foreignTreeBuilder) leaf(n Node) *foreignTree {
	for _, col := range n.Output() {
		b.names = append(b.names, col.Name)
	}
	if scan, quals := foreignLeafOf(n); scan != nil && len(scan.schema) > 0 {
		b.scans = append(b.scans, scan)
		if len(b.bodies) > 0 && scan.relIndex >= b.bodies[0].first && scan.relIndex <= b.bodies[0].last {
			b.bodies = b.bodies[1:]
		}
		first := b.next
		return &foreignTree{node: n, coords: b.newCoords(len(scan.schema)), first: first, scan: scan, quals: quals}
	}
	next, all, scans := b.next, len(b.all), len(b.scans)
	var place *foreignRTBody
	bodies := b.bodies
	if len(b.bodies) > 0 {
		place, b.bodies = &b.bodies[0], b.bodies[1:]
	}
	if t := b.subquery(n); t != nil && len(t.coords) == len(n.Output()) {
		if slices.ContainsFunc(b.scans[scans:], func(s *ForeignScan) bool { return s.need.sameQuery(b.need) }) {
			// A join of this query that the join search planned: it has its numbers.
			b.bodies = bodies
			t.node, t.inner, t.searched, b.subqueries = n, true, true, true
			return t
		}
		// The scans are copies: node keeps its own.
		top := 0
		for _, scan := range b.scans[scans:] {
			top = max(top, scan.rtableLen, scan.RTIndex)
		}
		first := b.rtLen + 1
		switch {
		case place != nil && place.last == b.rtLen:
			// It can have more entries, from sublinks that became joins.
			first = place.first
			b.rtLen = max(b.rtLen, first+top-1)
		case place != nil && top <= place.last-place.first+1:
			first = place.first
		default:
			b.rtLen += top
		}
		for _, scan := range b.scans[scans:] {
			scan.RTIndex += first - 1
		}
		t.node, t.inner, b.subqueries = n, true, true
		return t
	}
	b.next, b.all, b.scans, b.other = next, b.all[:all], b.scans[:scans], true
	return &foreignTree{node: n, coords: b.newCoords(len(n.Output()))}
}

// otherNames are the names of the relations below t that are not subqueries.
func (t *foreignTree) otherNames(ctx *resolveContext) map[string]bool {
	names := map[string]bool{}
	if len(ctx.pulledDerived) > 0 {
		return names // its names can mean another relation there
	}
	for _, l := range t.leaves() {
		if !l.inner && l.scan != nil && l.scan.need.sameQuery(t.need) {
			names[l.scan.nameInQuery()] = true
			if l.scan.needKey != "" {
				names[l.scan.needKey] = true
			}
		}
	}
	return names
}

// checked are the references in the conditions of t and of all below it.
func (t *foreignTree) checked() map[foreignRefPos]bool {
	out := map[foreignRefPos]bool{}
	var walk func(x *foreignTree)
	walk = func(x *foreignTree) {
		for _, e := range slices.Concat(x.on, x.where, x.quals) {
			walkForeignExpr(e, func(e Expr) {
				if cr, ok := e.(*ColumnRef); ok {
					out[foreignRefPos{cr.Name, cr.Pos()}] = true
				}
			})
		}
		if x.join != nil {
			walk(x.left)
			walk(x.right)
		}
	}
	walk(t)
	return out
}

// setRead sets read of the subqueries below t.
func (t *foreignTree) setRead(need *foreignNeed, others map[string]bool, checked map[foreignRefPos]bool) {
	switch {
	case t.inner:
		t.read = need.readOf(t.node, t.coords, others, checked)
	case t.join != nil:
		t.left.setRead(need, others, checked)
		t.right.setRead(need, others, checked)
	}
}

// namesRow reports a reference to the row of one of the relations by its name.
func (need *foreignNeed) namesRow(bindings []rangeBinding) bool {
	reads := func(refs *foreignRefs) bool {
		return slices.ContainsFunc(bindings, func(b rangeBinding) bool {
			return b.table != nil && refs.cols[markedName(b.alias, b.table)][""]
		})
	}
	return need != nil && (reads(&need.refs) ||
		slices.ContainsFunc(need.conjuncts, func(c foreignConjunct) bool { return reads(&c.refs) }))
}

// readOf finds the columns of the subquery n that the query reads. others are the
// names of other relations. A condition that is not among those checked in the tree
// is one of a LATERAL item beside it, which reads the row of the tree.
func (need *foreignNeed) readOf(n Node, coords []int, others map[string]bool, checked map[foreignRefPos]bool) map[int]bool {
	if need == nil || need.all || need.rows || need.rowCopies {
		return nil
	}
	refs := []*foreignRefs{&need.refs}
	for i := range need.conjuncts {
		c := &need.conjuncts[i]
		if c.sublink || c.ambiguous || slices.ContainsFunc(c.refs.at, func(r foreignRefPos) bool { return !checked[r] }) {
			refs = append(refs, &c.refs)
		}
	}
	read := map[int]bool{}
	for _, r := range refs {
		if len(r.whole) > 0 {
			return nil
		}
		for i, col := range n.Output() {
			for qual := range r.cols[col.Name] {
				if !others[qual] {
					read[coords[i]] = true
				}
			}
		}
	}
	return read
}

// dropUnread takes the columns out of c.Needed that only the select list of a
// subquery below t reads.
func (t *foreignTree) dropUnread(c *FdwRelContext, open []Expr) {
	for _, e := range open {
		if exprHasSublinkPlan(e) {
			return
		}
	}
	var inOpen map[int]bool
	var walk func(x *foreignTree)
	walk = func(x *foreignTree) {
		if x == nil {
			return
		}
		if !x.inner {
			walk(x.left)
			walk(x.right)
			return
		}
		if x.read == nil {
			return
		}
		if inOpen == nil {
			inOpen = map[int]bool{}
			for _, e := range open {
				walkForeignExpr(e, func(x Expr) {
					if cr, ok := x.(*ColumnRef); ok {
						inOpen[cr.Index] = true
					}
				})
			}
		}
		for _, scan := range x.leaves() {
			for i := range scan.coords {
				if coord := scan.first + i; !x.read[coord] && !inOpen[coord] {
					if at := c.OutputColumn(coord); at >= 0 {
						c.Needed[at] = false
					}
				}
			}
		}
	}
	walk(t)
}

// leaves are the relations below t.
func (t *foreignTree) leaves() []*foreignTree {
	if t.join == nil {
		return []*foreignTree{t}
	}
	return append(t.left.leaves(), t.right.leaves()...)
}

// subquery takes the plan n of a simple subquery apart, which only has foreign
// scans and selects columns of theirs. It returns nil for any other.
func (b *foreignTreeBuilder) subquery(n Node) *foreignTree {
	if p, ok := n.(*Project); ok {
		if !isColumnProject(p) {
			return nil
		}
		t := b.subquery(p.Child)
		if t == nil {
			return nil
		}
		coords := make([]int, len(p.Targets))
		for i, e := range p.Targets {
			coords[i] = -1
			if cr, isCol := e.(*ColumnRef); isCol {
				if cr.Index < 0 || cr.Index >= len(t.coords) {
					return nil
				}
				coords[i] = t.coords[cr.Index]
			}
		}
		t.coords = coords
		return t
	}
	if scan, quals := foreignLeafOf(n); scan != nil {
		return b.subqueryScan(scan, quals)
	}
	if f, ok := n.(*Filter); ok {
		if fs, isScan := f.Child.(*ForeignScan); isScan && f.LeafLocal {
			// The conditions the wrapper left are among those of ctx.
			return b.subquery(fs)
		}
		t := b.subquery(f.Child)
		if t == nil {
			return nil
		}
		quals, ok := moveToCoords(splitAnd(f.Predicate), t.coords)
		if !ok {
			return nil
		}
		if t.join == nil {
			// An ON condition on the subquery alone.
			for i, q := range quals {
				if quals[i], ok = shiftColumns(q, -t.first); !ok {
					return nil
				}
			}
			t.quals = append(slices.Clone(t.quals), quals...)
			return t
		}
		t.where = append(t.where, quals...)
		return t
	}
	fs, ok := n.(*ForeignScan)
	if !ok || fs.ctx == nil || fs.ctx.Upper != nil || fs.limited {
		return nil
	}
	at := map[int]int{}
	t := b.planned(fs.ctx, at)
	if t == nil {
		return nil
	}
	t.coords = make([]int, len(fs.schema))
	for i := range t.coords {
		t.coords[i] = at[fs.ctx.column(i)]
	}
	return t
}

func (b *foreignTreeBuilder) subqueryScan(scan *ForeignScan, quals []Expr) *foreignTree {
	if scan.need == nil || scan.need == b.need || scan.barrier || scan.member || scan.alone || scan.RowMark != 0 || len(scan.schema) == 0 {
		return nil
	}
	cp := *scan
	b.scans = append(b.scans, &cp)
	first := b.next
	return &foreignTree{coords: b.newCoords(len(cp.schema)), first: first, scan: &cp, quals: quals, need: cp.need}
}

// planned makes the tree of a foreign join that is planned already. at maps the
// coordinates of its search to those here.
func (b *foreignTreeBuilder) planned(c *FdwRelContext, at map[int]int) *foreignTree {
	if c.Join == nil {
		t := b.subqueryScan(c.Scan, c.Restrict)
		if t != nil {
			for i, coord := range t.coords {
				at[c.Offset+i] = coord
			}
		}
		return t
	}
	t := &foreignTree{join: &Join{Type: JoinTypeInner}}
	switch c.Join.Type {
	case parser.JoinLeft:
		t.join.Type = JoinTypeLeft
	case parser.JoinFull:
		t.join.Type = JoinTypeFull
	case parser.JoinSemi:
		t.join.Type = JoinTypeSemi
	}
	if t.left = b.planned(c.Join.Outer, at); t.left == nil {
		return nil
	}
	if t.right = b.planned(c.Join.Inner, at); t.right == nil {
		return nil
	}
	t.need = t.left.need
	var ok bool
	move := func(list []Expr) []Expr {
		out := make([]Expr, 0, len(list))
		for _, e := range list {
			moved, cloned := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
				cr, isCol := x.(*ColumnRef)
				if !isCol {
					return x
				}
				cp := *cr
				coord, known := at[cr.Index]
				ok = ok && known
				cp.Index = coord
				return &cp
			}})
			ok = ok && cloned
			out = append(out, moved)
		}
		return out
	}
	ok = true
	t.on, t.where = move(c.Join.On), move(c.Join.Filters)
	// The inner side of a semi join is of another query (EXISTS), which reads
	// nothing of it above the join.
	if !ok || !t.right.need.sameQuery(t.need) && t.join.Type != JoinTypeSemi {
		return nil
	}
	b.all = append(b.all, t)
	return t
}

// offer makes the paths of the foreign relations and joins of t.
func (b *foreignTreeBuilder) offer(t *foreignTree) error {
	t.local = math.NaN()
	if t.join == nil {
		if t.scan == nil {
			return nil
		}
		rel := newRelOptInfo(1, float64(t.scan.EstRelRows), tupleWidth(t.scan.schema))
		rel.NCols = len(t.scan.schema)
		rel.baseLeaf = t.scan
		c := newFdwRelContext(b.cat, rel, t.scan, t.quals)
		c.Offset = t.first
		// A condition above the joins can have a copy among quals.
		for _, o := range b.all {
			for _, e := range append(append([]Expr(nil), o.on...), o.where...) {
				walkForeignExpr(e, func(x Expr) {
					if cr, ok := x.(*ColumnRef); ok {
						if i := c.OutputColumn(cr.Index); i >= 0 {
							c.Needed[i] = true
						}
					}
				})
			}
		}
		if err := c.setForeignSize(); err != nil {
			return err
		}
		if err := c.setForeignPathlist(); err != nil {
			return err
		}
		t.ctx, t.local = c, rel.CheapestTotal.Cost.Total
		return nil
	}
	if err := b.offer(t.left); err != nil {
		return err
	}
	if err := b.offer(t.right); err != nil {
		return err
	}
	return b.offerJoin(t)
}

func (b *foreignTreeBuilder) offerJoin(t *foreignTree) error {
	x, left, right := t.join, t.left.ctx, t.right.ctx
	if left == nil || right == nil || !sameForeignServer(left, right) || x.Lateral || x.NullAware || x.NoMatch {
		return nil
	}
	j := &FdwJoin{Outer: left, Inner: right}
	switch x.Type {
	case JoinTypeInner, JoinTypeCross:
		j.Type = parser.JoinInner
	case JoinTypeLeft:
		j.Type = parser.JoinLeft
	case JoinTypeRight:
		j.Type, j.Outer, j.Inner = parser.JoinLeft, right, left
	case JoinTypeFull:
		j.Type = parser.JoinFull
	case JoinTypeSemi:
		// Without a condition of its own it is not worth a query.
		if t.need.sameQuery(b.need) {
			return nil
		}
		j.Type = parser.JoinSemi
	default:
		return nil
	}
	if j.Type == parser.JoinInner || j.Type == parser.JoinSemi {
		j.Filters = append(append(j.Filters, t.on...), t.where...)
	} else {
		j.On, j.Filters = t.on, t.where
	}
	j.FilterImplied = make([]bool, len(j.Filters))

	rel := newRelOptInfo(1, foreignTreeRows(x, left, right), 0)
	j.OnSel = min(1, rel.Rows/max(1, left.Rel.Rows*right.Rel.Rows))
	c := newForeignJoinContext(left.Env, rel, j)
	b.number++
	c.joinNumber = b.number
	rel.NCols = len(c.Scan.schema)
	if len(t.where) > 0 {
		rel.Rows = clampRowEst(rel.Rows * c.Selectivity(t.where))
	}
	t.local = t.localCost(rel.Rows, c.Env.Settings)
	r, ok := c.Scan.Routine.(FdwJoinRoutine)
	if !ok || !c.joinable() {
		return nil
	}
	if j.Type == parser.JoinLeft || j.Type == parser.JoinFull {
		// The row of a subquery is not one of its relations' that could tell
		// whether it is there.
		inner := t.right.inner
		if x.Type == JoinTypeRight {
			inner = t.left.inner
		}
		if (inner || j.Type == parser.JoinFull && (t.left.inner || t.right.inner)) && b.need.mayReadRow(b.names) {
			return nil
		}
	}
	for _, e := range append(append([]Expr(nil), j.On...), j.Filters...) {
		if !onlyInitPlans(e) || hasOuterRef(e) {
			return nil
		}
	}
	done, open := map[*foreignNeed][]Expr{}, []Expr(nil)
	for _, o := range b.all {
		if conds := append(append([]Expr(nil), o.on...), o.where...); t.contains(o) {
			done[o.need] = append(done[o.need], conds...)
		} else {
			open = append(open, conds...)
		}
	}
	c.Needed = foreignNeedAbove(c, func(n *foreignNeed) []Expr { return done[n] }, open)
	t.dropUnread(c, open)
	rel.Width = c.NeededWidth()
	if err := r.GetForeignJoinPaths(c); err != nil {
		return err
	}
	if len(rel.Pathlist) > 0 {
		setCheapest(rel)
		t.ctx = c
	}
	return nil
}

// hasOuterRef reports a condition on the row of an outer query. The subquery can
// still become a join, which looks for such conditions in filters.
func hasOuterRef(e Expr) bool {
	found := false
	walkForeignExpr(e, func(x Expr) {
		if _, ok := x.(*OuterColumnRef); ok {
			found = true
		}
	})
	return found
}

// foreignTreeRows is goopg's estimate of the rows of a join before WHERE.
func foreignTreeRows(x *Join, left, right *FdwRelContext) float64 {
	side := func(c *FdwRelContext) Node {
		scan := *c.Scan
		scan.EstRelRows = int64(c.Rel.Rows)
		return &scan
	}
	j := *x
	j.Left, j.Right = side(left), side(right)
	return clampRowEst(float64(EstimateRows(&j)))
}

// localCost is about what the join costs here, over the cheaper form of its
// inputs: a hash join, or a nested loop if there is no equality.
func (t *foreignTree) localCost(rows float64, ps PlannerSettings) float64 {
	cost := rows * ps.CPUTupleCost
	for _, in := range []*foreignTree{t.left, t.right} {
		best := in.ctx.Rel.CheapestTotal.Cost.Total
		if in.local < best {
			best = in.local
		}
		cost += best
	}
	outer, inner := t.left.ctx.Rel.Rows, t.right.ctx.Rel.Rows
	equal := false
	for _, e := range t.on {
		if _, _, ok := isColumnRefEquality(e); ok {
			equal = true
		}
	}
	if equal {
		return cost + (outer+inner)*ps.CPUOperatorCost + inner*ps.CPUTupleCost
	}
	_, quals := conjunctsEvalOps(t.on)
	return cost + outer*inner*(ps.CPUTupleCost+quals*ps.CPUOperatorCost)
}

func (t *foreignTree) contains(o *foreignTree) bool {
	return t == o || t.join != nil && (t.left.contains(o) || t.right.contains(o))
}

// finish puts the foreign joins that are not more expensive into the plan. The
// scans of single tables are planned later.
func (b *foreignTreeBuilder) finish(t *foreignTree) (Node, error) {
	if t.join == nil {
		return t.node, nil
	}
	if t.searched || t.inner && len(inputNodePathkeys(t.node)) > 0 {
		return t.node, nil // with an order that is needed, or with its numbers
	}
	if t.cheaper() {
		return t.pushed()
	}
	if t.inner {
		return t.node, nil // planned on its own
	}
	left, err := b.finish(t.left)
	if err != nil {
		return nil, err
	}
	right, err := b.finish(t.right)
	if err != nil {
		return nil, err
	}
	t.join.Left, t.join.Right = left, right
	return t.node, nil
}

// pushed is the plan of the foreign join, with the columns of node.
func (t *foreignTree) pushed() (Node, error) {
	best := t.ctx.Rel.CheapestTotal
	scan, local, err := t.ctx.plan(best)
	if err != nil {
		return nil, err
	}
	stampPlanCost(scan, best)
	if len(scan.rowCopies) > 0 {
		scan.setLocalJoin(t.node, t.coords, t.ctx.columns)
	}
	var n Node = scan
	if len(local) > 0 {
		n = &Filter{pos: scan.pos, Child: n, Predicate: combineAnd(local), LeafLocal: true}
		stampPlanCost(n, best)
	}
	same := len(t.coords) == len(scan.schema)
	for i := range t.coords {
		same = same && t.coords[i] == t.ctx.column(i)
	}
	if same {
		return n, nil
	}
	out := t.node.Output()
	p := &Project{pos: scan.pos, Child: n, schema: out}
	column := func(i int) Expr {
		at := -1
		if t.coords[i] >= 0 {
			at = t.ctx.OutputColumn(t.coords[i])
		}
		if at < 0 {
			return &NullConst{pos: scan.pos}
		}
		col := scan.schema[at]
		return &ColumnRef{pos: scan.pos, Index: at, Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}
	}
	for i := range out {
		p.Targets = append(p.Targets, column(i))
	}
	stampPlanCost(p, best)
	return p, nil
}

// mayReadRow reports whether the query uses a row as a value, or something that
// is not among columns and so can be one.
func (n *foreignNeed) mayReadRow(columns []string) bool {
	if n.all || n.rows || n.rowCopies {
		return true
	}
	reads := func(refs *foreignRefs) bool {
		return slices.ContainsFunc(refs.seq, func(r foreignRef) bool {
			return r.col == foreignRowRef || r.qual == "" && r.col != "*" && !slices.Contains(columns, r.col)
		})
	}
	return reads(&n.refs) || slices.ContainsFunc(n.conjuncts, func(c foreignConjunct) bool { return reads(&c.refs) })
}
