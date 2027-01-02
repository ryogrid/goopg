package executor

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// The query of a view, analyzed as far as ruleutils.c needs it: which entry of
// which range table a column belongs to, and the type of every expression.
// goopg keeps the query as SQL.

// viewEnv is the same for all levels of a query.
type viewEnv struct {
	ctx     *Context
	cat     *catalog.InMemory
	db      uint32
	visible func(schema, name string) bool // RelationIsVisible
	funcs   *parsefunc.Catalog
	literal func(pos int, typ uint32, value string)
	// params and funcName are those of the SQL function whose body is
	// printed (deparse_namespace funcname / argnames). M0150-0140.
	params   []viewParam
	funcName string
}

// viewQuery is a Query.
type viewQuery struct {
	env    *viewEnv
	p      *exprPrinter
	parent *viewQuery
	// blind is set for a subquery that does not see the FROM items of parent.
	blind bool
	// reads are the levels above whose columns the query has.
	reads []*viewQuery

	ctes      []*viewCTE
	recursive bool
	set       *viewSet // nil without a set operation
	rtes      []*viewRTE
	from      []*viewRTE
	space     []*viewRTE // the FROM items that a name can mean now
	targets   []viewTarget
	distinct  bool
	on        []viewSort // DISTINCT ON
	where     *ruleNode
	group     []viewSort
	groupDistinct bool
	groupSets     []*viewGroupingSet
	having        *ruleNode
	windows       []*viewWindow
	order         []viewSort
	limit, offset *ruleNode
	ties          bool
	locks         []viewLock

	names       []string // of rtes that queries below must not use again
	using       []string // using_names
	uniqueUsing bool
}

type viewTarget struct {
	node *ruleNode
	name string
}

type viewCTE struct {
	name         string
	aliases      []string
	materialized string
	query        *viewQuery
	cols         []viewColumn // nil until they are known
}

// viewSet is a SetOperationStmt, or a leaf of its tree.
type viewSet struct {
	leaf        *viewQuery
	op          parser.SetOpType
	all         bool
	left, right *viewSet
	cols        []viewColumn
}

// viewColumn is an output column. node is an unknown literal in a leaf of a set
// operation, whose type the other side gives.
type viewColumn struct {
	name   string
	typ    uint32
	typmod int32
	node   **ruleNode
}

// viewSort is a SortGroupClause.
type viewSort struct {
	node  *ruleNode
	colno int // of the target, for a set operation
	by    parser.SortBy
}

type viewGroupingSet struct {
	kind  parser.GroupingSetKind
	exprs []viewSort
	items []*viewGroupingSet
}

// viewWindow is a WindowClause.
type viewWindow struct {
	name, ref  string
	partition  []viewSort
	order      []viewSort
	frame      *parser.WindowFrame
	start, end *ruleNode
}

type viewLock struct {
	strength parser.LockStrength
	rte      *viewRTE
	wait     parser.LockWaitPolicy
}

// viewRTE is a RangeTblEntry and its deparse_columns.
type viewRTE struct {
	kind    byte     // 'r' relation, 'q' subquery, 'f' function, 'v' VALUES, 'c' CTE, 'j' join
	alias   string   // given by the user
	aliases []string // of the columns
	called  string   // the name for the query
	written string   // the made-up name of an unnamed subquery
	cols    []viewRTEColumn

	tbl        *catalog.Table
	only       bool
	lateral    bool
	sample     *viewSample
	query      *viewQuery
	values     [][]*ruleNode
	funcs      []viewFunction
	ordinality bool
	cte        *viewCTE

	join        parser.JoinType
	left, right *viewRTE
	merged      int // columns of USING, the first ones
	usingAlias  string
	quals       *ruleNode

	refname                 string // "" for a join without alias
	colnames                []string
	usingNames, parentUsing []string
	printAliases            bool
}

type viewRTEColumn struct {
	name   string // for the query
	real   string // as it is now, "" if dropped
	typ    uint32
	typmod int32
	// of a join: the columns of its sides, counted from 1, and what it stands
	// for, nil if that is an expression.
	left, right int
	stands      *viewVar
}

type viewFunction struct {
	call *ruleNode
	defs []parser.ColumnDefinition
}

type viewSample struct {
	method string
	args   []*ruleNode
	repeat *ruleNode
}

// viewVar is a Var. col is an index, or one of the below.
type viewVar struct {
	rte    *viewRTE
	col    int
	system string
}

const (
	wholeRow     = -1
	systemColumn = -2
)

// viewCall is what an aggregate or window function has beyond its arguments.
type viewCall struct {
	star, distinct bool
	direct         int // arguments before WITHIN GROUP, or -1
	order          []viewSort
	filter         *ruleNode
	window         *viewWindow
}

func newViewQuery(env *viewEnv, parent *viewQuery) *viewQuery {
	q := &viewQuery{env: env, parent: parent}
	q.p = &exprPrinter{ctx: env.ctx, funcs: env.funcs, literal: env.literal, query: q}
	return q
}

// analyzeView is parse_analyze for the query of a view. The part that is done
// before an error has told its literals.
func analyzeView(env *viewEnv, sel *parser.SelectStmt) (q *viewQuery, err error) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case parsefunc.Unresolved:
			err = errNotPrintable
		case error:
			if !errors.Is(r, errNotPrintable) {
				panic(r)
			}
			err = r
		default:
			panic(r)
		}
	}()
	env.funcs = parsefunc.NewCatalog(ctxPlanCatalog(env.ctx))
	q = newViewQuery(env, nil)
	q.analyze(sel, true, nil)
	return q, nil
}

func notPrintable() { panic(errNotPrintable) }

func (q *viewQuery) must(n *ruleNode, err error) *ruleNode {
	if err != nil {
		notPrintable()
	}
	return n
}

func (q *viewQuery) expr(e parser.Expr) *ruleNode { return q.must(q.p.node(e)) }

// typed gives an unknown literal the type text.
func (q *viewQuery) typed(e parser.Expr) *ruleNode {
	n := q.expr(e)
	if n.typ == parsefunc.UnknownOID {
		n = q.must(q.p.coerce(n, catalog.OIDText, -1, true))
	}
	return n
}

func (q *viewQuery) as(e parser.Expr, typ uint32) *ruleNode {
	if e == nil {
		return nil
	}
	return q.must(q.p.coerce(q.expr(e), typ, -1, true))
}

// operand replaces a query in parentheses by that query, with what was written
// behind the parentheses.
func operandOf(s *parser.SelectStmt) *parser.SelectStmt {
	for s.SetOpOperand != nil && s.SetOp == nil {
		op := *s.LockedOperand()
		if s.With != nil {
			if op.With != nil {
				notPrintable()
			}
			op.With = s.With
		}
		if len(s.OrderBy) > 0 {
			op.OrderBy = s.OrderBy
		}
		if s.Limit != nil {
			op.Limit, op.WithTies = s.Limit, s.WithTies
		}
		if s.Offset != nil {
			op.Offset = s.Offset
		}
		s = &op
	}
	return s
}

// analyze is transformStmt. resolve gives unknown literals a type, and self is
// the recursive CTE that the query belongs to.
func (q *viewQuery) analyze(sel *parser.SelectStmt, resolve bool, self *viewCTE) {
	sel = operandOf(sel)
	if sel.With != nil {
		q.with(sel.With)
	}
	switch {
	case sel.SetOp != nil:
		q.set = q.setTree(sel, true, self)
		q.sortSet(sel)
	case sel.ValuesRows != nil:
		q.valuesQuery(sel)
		q.order = q.sortList(sel.OrderBy, true)
	default:
		q.plain(sel, resolve)
	}
	q.offset = q.as(sel.Offset, catalog.OIDInt8)
	q.limit = q.as(sel.Limit, catalog.OIDInt8)
	q.ties = sel.WithTies
	q.locking(sel.Locking)
}

func (q *viewQuery) with(w *parser.WithClause) {
	q.recursive = w.Recursive
	for _, c := range w.CTEs {
		if c.Query == nil || c.DMLBody != nil {
			notPrintable()
		}
		cte := &viewCTE{name: c.Name, aliases: c.Columns, materialized: strings.ToUpper(c.Materialized)}
		cte.query = newViewQuery(q.env, q)
		if w.Recursive {
			q.ctes = append(q.ctes, cte)
			cte.query.analyze(c.Query, true, cte)
		} else {
			cte.query.analyze(c.Query, true, nil)
			q.ctes = append(q.ctes, cte)
		}
		cte.setColumns(cte.query.columns())
	}
}

func (c *viewCTE) setColumns(cols []viewColumn) {
	c.cols = slices.Clone(cols)
	for i := range c.cols {
		c.cols[i].node = nil
		if c.cols[i].typ == parsefunc.UnknownOID { // analyzeCTETargetList
			c.cols[i].typ = catalog.OIDText
		}
		if i < len(c.aliases) {
			c.cols[i].name = c.aliases[i]
		}
	}
}

// columns are the output columns.
func (q *viewQuery) columns() []viewColumn {
	if q.set != nil {
		return q.set.cols
	}
	out := make([]viewColumn, len(q.targets))
	for i := range q.targets {
		t := &q.targets[i]
		out[i] = viewColumn{name: t.name, typ: t.node.typ, typmod: t.node.typmod}
		if t.node.typ == parsefunc.UnknownOID {
			out[i].node = &t.node
		}
	}
	return out
}

// setTree is transformSetOperationTree.
func (q *viewQuery) setTree(s *parser.SelectStmt, top bool, self *viewCTE) *viewSet {
	if !top {
		s = operandOf(s)
	}
	if s.SetOp == nil || !top && (s.With != nil || len(s.OrderBy) > 0 || s.Limit != nil || s.Offset != nil || len(s.Locking) > 0) {
		leaf := newViewQuery(q.env, q)
		leaf.analyze(s, false, nil)
		// The leaves are subqueries in the range table, called like this.
		q.names = append(q.names, "*SELECT* "+itoa(len(q.names)+1))
		return &viewSet{leaf: leaf, cols: leaf.columns()}
	}
	left, op, right := s.SetOperands()
	n := &viewSet{op: op.Type, all: op.All}
	n.left = q.setTree(left, false, nil)
	if self != nil {
		self.setColumns(n.left.cols)
	}
	n.right = q.setTree(right, false, nil)
	if len(n.left.cols) != len(n.right.cols) {
		notPrintable()
	}
	for i, l := range n.left.cols {
		r := n.right.cols[i]
		typ := q.env.funcs.SelectCommonType([]uint32{l.typ, r.typ})
		if typ == parsefunc.UnknownOID {
			typ = catalog.OIDText
		}
		for _, c := range []viewColumn{l, r} {
			if c.node != nil && *c.node != nil {
				*c.node = q.must(q.p.coerce(*c.node, typ, -1, true))
			}
		}
		out := viewColumn{name: l.name, typ: typ, typmod: -1}
		if l.typ == typ && r.typ == typ && l.typmod == r.typmod {
			out.typmod = l.typmod
		}
		n.cols = append(n.cols, out)
	}
	return n
}

// sortSet is the ORDER BY of a set operation, which has only output columns.
func (q *viewQuery) sortSet(sel *parser.SelectStmt) {
	for _, sb := range sel.OrderBy {
		at := -1
		switch x := sb.Expr.(type) {
		case *parser.IntegerConst:
			at = int(x.Value) - 1
		case *parser.ColumnRef:
			at = slices.IndexFunc(q.set.cols, func(c viewColumn) bool { return x.Table == "" && c.name == x.Column })
		}
		if at < 0 || at >= len(q.set.cols) {
			notPrintable()
		}
		if !slices.ContainsFunc(q.order, func(o viewSort) bool { return o.colno == at+1 }) {
			q.order = append(q.order, viewSort{colno: at + 1, by: sb})
		}
	}
}

// valuesQuery is transformValuesClause.
func (q *viewQuery) valuesQuery(sel *parser.SelectStmt) {
	r := &viewRTE{kind: 'v', called: "*VALUES*"}
	width := len(sel.ValuesRows[0])
	for _, row := range sel.ValuesRows {
		if len(row) != width {
			notPrintable()
		}
		nodes := make([]*ruleNode, width)
		for i, e := range row {
			nodes[i] = q.expr(e)
		}
		r.values = append(r.values, nodes)
	}
	for i := range width {
		column := make([]*ruleNode, len(r.values))
		for j, row := range r.values {
			column[j] = row[i]
		}
		typ, err := q.p.commonType(column)
		if err != nil {
			notPrintable()
		}
		typmod := column[0].typmod
		for j, n := range column {
			r.values[j][i] = n
			if n.typmod != typmod {
				typmod = -1
			}
		}
		name := "column" + itoa(i+1)
		r.cols = append(r.cols, viewRTEColumn{name: name, real: name, typ: typ, typmod: typmod})
	}
	q.rtes, q.from, q.space = []*viewRTE{r}, []*viewRTE{r}, []*viewRTE{r}
	for i, c := range r.cols {
		q.targets = append(q.targets, viewTarget{node: q.varNode(viewVar{rte: r, col: i}), name: c.name})
	}
}

// plain is transformSelectStmt.
func (q *viewQuery) plain(sel *parser.SelectStmt, resolve bool) {
	for _, fe := range sel.FromExprs {
		item := q.fromExpr(fe)
		q.from, q.space = append(q.from, item), append(q.space, item)
	}
	if len(sel.FromExprs) == 0 && len(sel.From) > 0 {
		for _, rv := range sel.From {
			item := q.fromItem(rv)
			q.from, q.space = append(q.from, item), append(q.space, item)
		}
	}
	for _, def := range sel.WindowClause {
		w := &viewWindow{name: def.Name}
		q.window(w, def.Def)
		q.windows = append(q.windows, w)
	}
	for _, t := range sel.Targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			q.star(star)
			continue
		}
		n := q.expr(t.Expr)
		if resolve && n.typ == parsefunc.UnknownOID {
			n = q.must(q.p.coerce(n, catalog.OIDText, -1, true))
		}
		q.targets = append(q.targets, viewTarget{node: n, name: parser.OutputName(t)})
	}
	q.where = q.as(sel.Where, catalog.OIDBool)
	q.having = q.as(sel.Having, catalog.OIDBool)
	q.order = q.sortList(sel.OrderBy, true)
	if gs := sel.GroupingSets; gs != nil {
		q.groupDistinct = gs.Distinct
		for _, g := range gs.Items {
			q.groupSets = append(q.groupSets, q.groupingSet(g))
		}
	} else {
		for _, e := range sel.GroupBy {
			q.group = q.addSort(q.group, viewSort{node: q.groupItem(e)})
		}
	}
	q.distinct = sel.Distinct
	if len(sel.DistinctOn) > 0 {
		q.distinctOn(sel.DistinctOn)
	}
}

// star is expandNSItemAttrs for `*` and `t.*`.
func (q *viewQuery) star(star *parser.StarExpr) {
	items := q.space
	if star.Table != "" {
		r := q.relation(q.space, star.Schema, star.Table)
		if r == nil {
			notPrintable()
		}
		items = []*viewRTE{r}
	}
	for _, r := range items {
		for i, c := range r.cols {
			if c.real != "" {
				q.targets = append(q.targets, viewTarget{node: q.varNode(r.variable(i)), name: c.name})
			}
		}
	}
}

// sameNode is equal() for two expressions of one query.
func sameNode(a, b *ruleNode) bool {
	if a == b {
		return true
	}
	if a.kind != b.kind || a.typ != b.typ || a.typmod != b.typmod || a.name != b.name || a.null != b.null || a.implicit != b.implicit ||
		a.all != b.all || a.operand != b.operand || a.variadic != b.variadic || a.query != b.query || a.call != nil || b.call != nil ||
		len(a.args) != len(b.args) || (a.variable == nil) != (b.variable == nil) || a.variable != nil && *a.variable != *b.variable {
		return false
	}
	for i := range a.args {
		if !sameNode(a.args[i], b.args[i]) {
			return false
		}
	}
	return true
}

// addSort leaves out an item that the list has.
func (q *viewQuery) addSort(list []viewSort, s viewSort) []viewSort {
	if slices.ContainsFunc(list, func(o viewSort) bool { return sameNode(o.node, s.node) }) {
		return list
	}
	return append(list, s)
}

// sortList is transformSortClause. names says that an item can be the name or the
// number of an output column (findTargetlistEntrySQL92).
func (q *viewQuery) sortList(list []parser.SortBy, names bool) (out []viewSort) {
	for _, sb := range list {
		n := (*ruleNode)(nil)
		if names {
			n = q.output(sb.Expr)
		}
		if n == nil {
			n = q.typed(sb.Expr)
		}
		out = q.addSort(out, viewSort{node: n, by: sb})
	}
	return out
}

// output is the target that e names, or nil.
func (q *viewQuery) output(e parser.Expr) *ruleNode {
	switch x := e.(type) {
	case *parser.IntegerConst:
		if x.Value < 1 || x.Value > int64(len(q.targets)) {
			notPrintable()
		}
		return q.targets[x.Value-1].node
	case *parser.ColumnRef:
		if x.Table == "" {
			for _, t := range q.targets {
				if t.name == x.Column {
					return t.node
				}
			}
		}
	}
	return nil
}

func (q *viewQuery) groupItem(e parser.Expr) *ruleNode {
	c, column := e.(*parser.ColumnRef)
	if !column || c.Table == "" && q.column(q.space, c.Column) == nil {
		if n := q.output(e); n != nil {
			return n
		}
	}
	return q.typed(e)
}

func (q *viewQuery) groupingSet(g *parser.GroupingSet) *viewGroupingSet {
	out := &viewGroupingSet{kind: g.Kind}
	for _, e := range g.Exprs {
		out.exprs = append(out.exprs, viewSort{node: q.groupItem(e)})
	}
	for _, item := range g.Items {
		out.items = append(out.items, q.groupingSet(item))
	}
	return out
}

// distinctOn is transformDistinctOnClause: the items of ORDER BY come first.
func (q *viewQuery) distinctOn(list []parser.Expr) {
	var items []viewSort
	for _, e := range list {
		n := q.output(e)
		if n == nil {
			n = q.typed(e)
		}
		items = q.addSort(items, viewSort{node: n})
	}
	for _, o := range q.order {
		if slices.ContainsFunc(items, func(s viewSort) bool { return sameNode(s.node, o.node) }) {
			q.on = append(q.on, viewSort{node: o.node})
		}
	}
	for _, s := range items {
		q.on = q.addSort(q.on, s)
	}
}

// window is an element of transformWindowDefinitions.
func (q *viewQuery) window(w *viewWindow, def *parser.WindowDef) {
	if w.ref = def.RefName; w.ref == "" {
		for _, e := range def.PartitionBy {
			w.partition = q.addSort(w.partition, viewSort{node: q.typed(e)})
		}
	}
	// The order of the other window is copied, and then there is none here.
	copied := false
	if w.ref != "" {
		i := slices.IndexFunc(q.windows, func(o *viewWindow) bool { return o.name == w.ref })
		if i < 0 {
			notPrintable()
		}
		copied = def.Resolved && q.windowOrdered(q.windows[i])
	}
	if !copied {
		w.order = q.sortList(def.OrderBy, false)
	}
	f := def.Frame
	if f == nil {
		return
	}
	w.frame = f
	bound := func(e parser.Expr) *ruleNode {
		if e == nil {
			return nil
		}
		if f.Mode != parser.FrameModeRange {
			return q.as(e, catalog.OIDInt8)
		}
		n := q.expr(e)
		if n.typ == parsefunc.UnknownOID {
			if len(def.OrderBy) != 1 {
				notPrintable()
			}
			typ := q.typed(def.OrderBy[0].Expr).typ
			switch typ {
			case catalog.OIDDate, catalog.OIDTimestamp, catalog.OIDTimestampTZ, catalog.OIDTime, catalog.OIDTimeTZ, catalog.OIDInterval:
				typ = catalog.OIDInterval
			}
			n = q.must(q.p.coerce(n, typ, -1, true))
		}
		return n
	}
	w.start, w.end = bound(f.StartOffset), bound(f.EndOffset)
}

func (q *viewQuery) windowOrdered(w *viewWindow) bool {
	for w != nil {
		if len(w.order) > 0 {
			return true
		}
		i := slices.IndexFunc(q.windows, func(o *viewWindow) bool { return o != w && o.name != "" && o.name == w.ref })
		if i < 0 {
			return false
		}
		w = q.windows[i]
	}
	return false
}

func (q *viewQuery) locking(clauses []*parser.LockingClause) {
	lock := func(r *viewRTE, c *parser.LockingClause) { // applyLockingClause
		for i := range q.locks {
			if l := &q.locks[i]; l.rte == r {
				if lockRank(c.Strength) > lockRank(l.strength) {
					l.strength = c.Strength
				}
				l.wait = max(l.wait, c.WaitPolicy)
				return
			}
		}
		q.locks = append(q.locks, viewLock{strength: c.Strength, rte: r, wait: c.WaitPolicy})
	}
	for _, c := range clauses {
		if len(c.Targets) == 0 {
			for _, r := range q.rtes {
				if r.kind == 'r' || r.kind == 'q' {
					lock(r, c)
				}
			}
			continue
		}
		for _, name := range c.Targets {
			i := slices.IndexFunc(q.rtes, func(r *viewRTE) bool { return r.called == name && r.written == "" && r.kind != 'j' })
			if i < 0 {
				notPrintable()
			}
			lock(q.rtes[i], c)
		}
	}
}

func lockRank(s parser.LockStrength) int {
	return slices.Index([]parser.LockStrength{parser.LockStrengthForKeyShare, parser.LockStrengthForShare,
		parser.LockStrengthForNoKeyUpdate, parser.LockStrengthForUpdate}, s)
}

func (q *viewQuery) addRTE(r *viewRTE) *viewRTE {
	q.rtes = append(q.rtes, r)
	return r
}

func (q *viewQuery) fromExpr(fe parser.FromExpr) *viewRTE {
	item := q.fromItem(fe.Base)
	for _, j := range fe.Joins {
		item = q.joinItem(item, j)
	}
	return item
}

// fromItem is transformFromClauseItem for all but a join without parentheses.
func (q *viewQuery) fromItem(rv parser.RangeVar) *viewRTE {
	switch {
	case rv.InParentheses() || rv.GroupedJoinUnaliased:
		if len(rv.Subquery.FromExprs) != 1 {
			notPrintable()
		}
		r := q.fromExpr(rv.Subquery.FromExprs[0])
		if rv.Alias != "" && !rv.GroupedJoinUnaliased {
			if r.kind != 'j' || r.alias != "" {
				notPrintable()
			}
			r.alias, r.called, r.aliases = rv.Alias, rv.Alias, rv.Columns
			r.renameColumns()
		}
		return r
	case rv.Subquery != nil:
		r := &viewRTE{kind: 'q', alias: rv.Alias, aliases: rv.Columns, called: rv.Alias, lateral: rv.Lateral}
		if rv.Unnamed() {
			r.alias, r.called, r.written = "", "unnamed_subquery", rv.Alias
		}
		r.query = newViewQuery(q.env, q)
		r.query.blind = !rv.Lateral
		r.query.analyze(rv.Subquery, true, nil)
		for _, c := range r.query.columns() {
			r.cols = append(r.cols, viewRTEColumn{name: c.name, real: c.name, typ: c.typ, typmod: c.typmod})
		}
		r.renameColumns()
		return q.addRTE(r)
	case rv.TableFunc != nil:
		return q.addRTE(q.functionItem(rv))
	}
	if rv.Schema == "" {
		if cte := q.cte(rv.Name); cte != nil {
			if cte.cols == nil {
				notPrintable()
			}
			r := &viewRTE{kind: 'c', alias: rv.Alias, aliases: rv.Columns, called: rv.Name, cte: cte}
			if rv.Alias != "" {
				r.called = rv.Alias
			}
			for _, c := range cte.cols {
				r.cols = append(r.cols, viewRTEColumn{name: c.name, real: c.name, typ: c.typ, typmod: c.typmod})
			}
			r.renameColumns()
			return q.addRTE(r)
		}
	}
	tbl, found := q.env.cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name}, q.env.db)
	if !found {
		notPrintable()
	}
	r := &viewRTE{kind: 'r', alias: rv.Alias, called: rv.Name, tbl: tbl, only: rv.Only}
	if rv.Alias != "" {
		r.called = rv.Alias
	}
	if catalog.IsStoredName(rv.Schema) && rv.Alias == rv.Name {
		r.alias = "" // see stored_names.go
	}
	for i, c := range tbl.Columns {
		col := viewRTEColumn{name: c.Name, real: c.Name, typmod: -1}
		if catalog.HasOwnColumns(rv.Schema) && i < len(rv.Columns) { // see followColumnInViews
			col.name = rv.Columns[i]
		}
		if c.Dropped {
			col.real = ""
		} else {
			col.typ, col.typmod, _, _ = tableColumn(q.env.ctx, tbl, &parser.ColumnRef{Column: c.Name})
		}
		r.cols = append(r.cols, col)
	}
	if !catalog.HasOwnColumns(rv.Schema) {
		r.aliases = rv.Columns
		r.renameColumns()
	}
	if s := rv.TableSample; s != nil {
		r.sample = &viewSample{method: s.Method}
		for _, a := range s.Args {
			r.sample.args = append(r.sample.args, q.as(a, catalog.OIDFloat4))
		}
		r.sample.repeat = q.as(s.Repeatable, catalog.OIDFloat8)
	}
	return q.addRTE(r)
}

// renameColumns gives the columns the names in the alias list.
func (r *viewRTE) renameColumns() {
	at := 0
	for i := range r.cols {
		if at < len(r.aliases) && r.cols[i].real != "" {
			r.cols[i].name = r.aliases[at]
			at++
		}
	}
}

// cte is the WITH query that name means.
func (q *viewQuery) cte(name string) *viewCTE {
	for ; q != nil; q = q.parent {
		for _, c := range q.ctes {
			if c.name == name {
				return c
			}
		}
	}
	return nil
}

// functionItem is transformRangeFunction.
func (q *viewQuery) functionItem(rv parser.RangeVar) *viewRTE {
	tf := rv.TableFunc
	r := &viewRTE{kind: 'f', alias: rv.Alias, aliases: rv.Columns, called: rv.Alias, lateral: rv.Lateral, ordinality: tf.WithOrdinality}
	fns := tf.RowsFuncs
	if len(fns) == 0 {
		fns = []parser.RowsFromEntry{{Name: tf.Name, Args: tf.Args, ArgNames: tf.ArgNames, Variadic: tf.Variadic}}
	}
	fns = slices.Clone(fns)
	columns := fns
	if rv.Schema == "" || rv.Schema == "pg_catalog" {
		fns = nil
		for _, f := range columns {
			if f.Name != "unnest" || len(f.Args) < 2 {
				fns = append(fns, f)
				continue
			}
			for _, a := range f.Args { // unnest(a, b) is unnest(a), unnest(b)
				fns = append(fns, parser.RowsFromEntry{Name: "unnest", Args: []parser.Expr{a}})
			}
		}
	}
	if len(tf.ColDefs) > 0 {
		fns[0].ColDefs = tf.ColDefs
	}
	if r.called == "" {
		r.called = fns[0].Name
	}
	for _, f := range fns {
		call := &parser.FuncCall{Name: parser.ObjectName{Schema: rv.Schema, Name: f.Name}, Args: f.Args, ArgNames: f.ArgNames}
		if f.Variadic {
			call.Variadic = make([]bool, len(f.Args))
			call.Variadic[len(f.Args)-1] = true
		}
		n := q.expr(call)
		if n.kind != ruleFunc && n.kind != ruleKeyword && n.kind != ruleSyntax {
			notPrintable()
		}
		r.lateral = r.lateral || q.readBy(n)
		r.funcs = append(r.funcs, viewFunction{call: n, defs: f.ColDefs})
	}
	// The columns are those of a call with values of the same types.
	for i := range columns {
		f := &columns[i]
		f.Args = slices.Clone(f.Args)
		for j, a := range f.Args {
			switch a.(type) {
			case *parser.IntegerConst, *parser.StringConst, *parser.BooleanConst, *parser.NumericConst, *parser.TypedStringLit:
				continue
			}
			arg := q.expr(a)
			if arg.typ == parsefunc.UnknownOID {
				continue
			}
			null, err := parser.ParseExpr("NULL::" + q.p.typeName(arg.typ, -1))
			if err != nil {
				notPrintable()
			}
			f.Args[j] = null
		}
	}
	for _, c := range q.functionColumns(rv, tf, columns) {
		typ := q.env.funcs.TypeOID(c.Type)
		name := c.Name
		if c.Alias != "" {
			name = c.Alias
		}
		r.cols = append(r.cols, viewRTEColumn{name: name, real: name, typ: typ, typmod: q.env.funcs.ColumnTypmod(typ, c.Type.Args)})
	}
	return r
}

func (q *viewQuery) functionColumns(rv parser.RangeVar, tf *parser.TableFuncRef, fns []parser.RowsFromEntry) optimizer.Schema {
	call := *tf
	if len(tf.RowsFuncs) > 0 {
		call.RowsFuncs = fns
	} else {
		call.Args = fns[0].Args
	}
	rv.TableFunc, rv.Lateral = &call, false
	stmts, err := parser.Parse("SELECT * FROM x")
	if err != nil {
		notPrintable()
	}
	sel := stmts[0].(*parser.SelectStmt)
	sel.From, sel.FromExprs[0].Base = []parser.RangeVar{rv}, rv
	plan, err := optimizer.PlanSchemaOnly(sel, storedPlanCatalog(q.env.ctx))
	if err != nil {
		notPrintable()
	}
	return plan.Output()
}

// readBy reports whether n has a column of an item of q.
func (q *viewQuery) readBy(n *ruleNode) bool {
	if n == nil {
		return false
	}
	if n.variable != nil && slices.Contains(q.rtes, n.variable.rte) {
		return true
	}
	if n.query != nil && slices.Contains(n.query.reads, q) {
		return true
	}
	return slices.ContainsFunc(n.args, q.readBy)
}

// joinItem joins what j has to left.
func (q *viewQuery) joinItem(left *viewRTE, j parser.JoinExpr) *viewRTE {
	q.space = append(q.space, left) // for LATERAL
	right := q.fromItem(j.Right)
	q.space = q.space[:len(q.space)-1]
	r := &viewRTE{kind: 'j', left: left, right: right, join: j.WrittenType(), usingAlias: j.UsingAlias}
	using := j.Using
	if j.Natural {
		using = nil
		for _, c := range left.cols {
			if c.real != "" && right.columnIndex(c.name) >= 0 {
				using = append(using, c.name)
			}
		}
	}
	for _, name := range using {
		li, ri := left.columnIndex(name), right.columnIndex(name)
		if li < 0 || ri < 0 {
			notPrintable()
		}
		r.cols = append(r.cols, q.mergedColumn(r, li, ri, name))
	}
	r.merged = len(using)
	for i, c := range left.cols {
		if c.real != "" && !slices.ContainsFunc(r.cols[:r.merged], func(m viewRTEColumn) bool { return m.left == i+1 }) {
			v := left.variable(i)
			r.cols = append(r.cols, viewRTEColumn{name: c.name, real: c.name, typ: c.typ, typmod: c.typmod, left: i + 1, stands: &v})
		}
	}
	for i, c := range right.cols {
		if c.real != "" && !slices.ContainsFunc(r.cols[:r.merged], func(m viewRTEColumn) bool { return m.right == i+1 }) {
			v := right.variable(i)
			r.cols = append(r.cols, viewRTEColumn{name: c.name, real: c.name, typ: c.typ, typmod: c.typmod, right: i + 1, stands: &v})
		}
	}
	if j.On != nil && r.merged == 0 {
		space := q.space
		q.space = []*viewRTE{left, right}
		r.quals = q.as(j.On, catalog.OIDBool)
		q.space = space
	}
	return q.addRTE(r)
}

// mergedColumn is buildMergedJoinVar.
func (q *viewQuery) mergedColumn(r *viewRTE, li, ri int, name string) viewRTEColumn {
	l, rc := r.left.cols[li], r.right.cols[ri]
	c := viewRTEColumn{name: name, real: name, left: li + 1, right: ri + 1, typmod: -1}
	c.typ = q.env.funcs.SelectCommonType([]uint32{l.typ, rc.typ})
	if l.typ == rc.typ && l.typmod == rc.typmod {
		c.typmod = l.typmod
	}
	lv, rv := r.left.variable(li), r.right.variable(ri)
	plain := func(x viewRTEColumn) bool { return x.typ == c.typ && x.typmod == c.typmod }
	switch r.join {
	case parser.JoinInner:
		if plain(l) {
			c.stands = &lv
		} else if plain(rc) {
			c.stands = &rv
		}
	case parser.JoinLeft:
		if plain(l) {
			c.stands = &lv
		}
	case parser.JoinRight:
		if plain(rc) {
			c.stands = &rv
		}
	}
	return c
}

func (r *viewRTE) columnIndex(name string) int {
	return slices.IndexFunc(r.cols, func(c viewRTEColumn) bool { return c.real != "" && c.name == name })
}

// variable is what the i-th column is in an expression.
func (r *viewRTE) variable(i int) viewVar {
	if r.kind == 'j' && r.alias == "" && r.cols[i].stands != nil {
		return *r.cols[i].stands
	}
	return viewVar{rte: r, col: i}
}

// relation is refnameNamespaceItem.
func (q *viewQuery) relation(items []*viewRTE, schema, name string) *viewRTE {
	for _, r := range items {
		if r.kind == 'j' && r.alias == "" {
			if f := q.relation([]*viewRTE{r.left, r.right}, schema, name); f != nil {
				return f
			}
		} else if (r.called == name || r.written != "" && r.written == name) && (schema == "" || r.kind == 'r' && r.alias == "" && cmp.Or(r.tbl.Schema, "public") == schema) {
			return r
		}
	}
	return nil
}

// merged is the join whose USING columns are called name.
func (q *viewQuery) merged(items []*viewRTE, name string) *viewRTE {
	for _, r := range items {
		if r.kind != 'j' {
			continue
		}
		if r.usingAlias == name {
			return r
		}
		if r.alias == "" {
			if f := q.merged([]*viewRTE{r.left, r.right}, name); f != nil {
				return f
			}
		}
	}
	return nil
}

// column is colNameToVar for one level.
func (q *viewQuery) column(items []*viewRTE, name string) *ruleNode {
	for _, r := range items {
		if i := r.columnIndex(name); i >= 0 {
			return q.varNode(r.variable(i))
		}
	}
	return nil
}

func (q *viewQuery) varNode(v viewVar) *ruleNode {
	c := v.rte.cols[v.col]
	if c.typ == 0 {
		notPrintable()
	}
	return &ruleNode{kind: ruleVar, typ: c.typ, typmod: c.typmod, variable: &v}
}

var systemColumnTypes = map[string]uint32{"ctid": catalog.OIDTid, "tableoid": catalog.OIDOID, "xmin": catalog.OIDXid, "xmax": catalog.OIDXid,
	"cmin": catalog.OIDCid, "cmax": catalog.OIDCid}

// columnRef is transformColumnRef.
func (q *viewQuery) columnRef(c *parser.ColumnRef) (*ruleNode, error) {
	if c.Column == "" || c.Column == "*" {
		return nil, errNotPrintable
	}
	blind := false
	for lvl := q; lvl != nil; lvl = lvl.parent {
		if !blind {
			if n := lvl.columnAt(c); n != nil {
				q.correlate(lvl)
				return n, nil
			}
		}
		blind = lvl.blind
	}
	if c.Table != "" {
		if n := q.param(c); n != nil { // function.name
			return n, nil
		}
		return nil, errNotPrintable
	}
	// The name of a relation is its whole row.
	blind = false
	for lvl := q; lvl != nil; lvl = lvl.parent {
		if !blind {
			if r := lvl.relation(lvl.space, "", c.Column); r != nil {
				q.correlate(lvl)
				return lvl.wholeRow(r)
			}
		}
		blind = lvl.blind
	}
	if n := q.param(c); n != nil {
		return n, nil
	}
	return nil, errNotPrintable
}

// param is sql_fn_post_column_ref: a name no column takes is a parameter of
// the function, written bare or as function.name. It prints as get_parameter
// does — qualified with the function's name when a query level has a range
// table entry the name could be mistaken for a column of.
func (q *viewQuery) param(c *parser.ColumnRef) *ruleNode {
	if c.Schema != "" || c.Table != "" && c.Table != q.env.funcName {
		return nil
	}
	for i, p := range q.env.params {
		if p.name != "" && p.name == c.Column {
			return q.paramNode(i)
		}
	}
	return nil
}

// paramNode is get_parameter for the function's parameter i (from 0): its
// name, qualified when a query level has a range table entry, or $n when it
// has none.
func (q *viewQuery) paramNode(i int) *ruleNode {
	if i < 0 || i >= len(q.env.params) {
		return nil
	}
	p := q.env.params[i]
	name := "$" + strconv.Itoa(i+1)
	if p.name != "" {
		name = pgQuoteIdent(p.name)
		for lvl := q; lvl != nil; lvl = lvl.parent {
			if len(lvl.rtes) > 0 {
				name = pgQuoteIdent(q.env.funcName) + "." + name
				break
			}
		}
	}
	return &ruleNode{kind: ruleParam, typ: p.typ, typmod: p.typmod, name: name}
}

func (q *viewQuery) correlate(lvl *viewQuery) {
	for ; q != lvl; q = q.parent {
		q.reads = append(q.reads, lvl)
	}
}

func (q *viewQuery) columnAt(c *parser.ColumnRef) *ruleNode {
	if c.Table == "" {
		if n := q.column(q.space, c.Column); n != nil {
			return n
		}
		if typ := systemColumnTypes[c.Column]; typ != 0 {
			for _, r := range q.space {
				if r.kind == 'r' && catalog.HasSystemColumns(r.tbl) {
					return &ruleNode{kind: ruleVar, typ: typ, typmod: -1, variable: &viewVar{rte: r, col: systemColumn, system: c.Column}}
				}
			}
		}
		return nil
	}
	if r := q.relation(q.space, c.Schema, c.Table); r != nil {
		if i := r.columnIndex(c.Column); i >= 0 {
			return q.varNode(r.variable(i))
		}
		if typ := systemColumnTypes[c.Column]; typ != 0 && r.kind == 'r' {
			return &ruleNode{kind: ruleVar, typ: typ, typmod: -1, variable: &viewVar{rte: r, col: systemColumn, system: c.Column}}
		}
		notPrintable()
	}
	if r := q.merged(q.space, c.Table); r != nil {
		for i := range r.cols[:r.merged] {
			if r.cols[i].name == c.Column {
				return q.varNode(r.variable(i))
			}
		}
	}
	return nil
}

func (q *viewQuery) wholeRow(r *viewRTE) (*ruleNode, error) {
	typ := uint32(parsefunc.RecordOID)
	switch r.kind {
	case 'r':
		typ = r.tbl.RowTypeOID
	case 'f':
		if len(r.funcs) != 1 || r.ordinality || len(r.funcs[0].defs) > 0 {
			break
		}
		if fn := r.funcs[0].call.typ; len(r.cols) == 1 && q.env.funcs.Type(fn).TypType != 'c' && fn != parsefunc.RecordOID {
			return q.varNode(viewVar{rte: r, col: 0}), nil // a scalar
		} else {
			typ = fn
		}
	case 'j':
		return nil, errNotPrintable
	}
	if typ == 0 {
		return nil, errNotPrintable
	}
	return &ruleNode{kind: ruleVar, typ: typ, typmod: -1, variable: &viewVar{rte: r, col: wholeRow}}, nil
}

// field is a FieldSelect; one of a whole row is the column.
func (q *viewQuery) field(x *parser.FieldSelect) (*ruleNode, error) {
	arg, err := q.p.node(x.Arg)
	if err != nil {
		return nil, err
	}
	if v := arg.variable; v != nil && v.col == wholeRow {
		if i := v.rte.columnIndex(x.Field); i >= 0 {
			return q.varNode(v.rte.variable(i)), nil
		}
		return nil, errNotPrintable
	}
	if arg.typ == parsefunc.RecordOID {
		for _, c := range recordColumns(arg) {
			if c.name == x.Field {
				return &ruleNode{kind: ruleField, typ: c.typ, typmod: c.typmod, name: x.Field, args: []*ruleNode{arg}}, nil
			}
		}
		return nil, errNotPrintable
	}
	cols, ok := compositeCastTarget(q.env.ctx, q.env.funcs.GoopgTypeName(q.env.funcs.GetBaseType(arg.typ)))
	if !ok {
		return nil, errNotPrintable
	}
	for _, c := range cols {
		if c.Name == x.Field {
			typ := q.env.funcs.TypeOID(c.Type)
			return &ruleNode{kind: ruleField, typ: typ, typmod: q.env.funcs.ColumnTypmod(typ, c.Type.Args), name: x.Field, args: []*ruleNode{arg}}, nil
		}
	}
	return nil, errNotPrintable
}

// recordColumns is expandRecordVariable: the columns of a value of type record.
func recordColumns(n *ruleNode) []viewRTEColumn {
	v := n.variable
	if v == nil {
		return nil
	}
	if v.col == wholeRow {
		return v.rte.cols
	}
	sub := v.rte.query
	if v.rte.cte != nil {
		sub = v.rte.cte.query
	}
	if sub == nil || v.col >= len(sub.targets) {
		return nil
	}
	return recordColumns(sub.targets[v.col].node)
}

func (q *viewQuery) sub(sel *parser.SelectStmt) *viewQuery {
	s := newViewQuery(q.env, q)
	s.analyze(sel, true, nil)
	return s
}

// sublink is transformSubLink. op is the operator of a comparison.
func (q *viewQuery) sublink(name string, sel *parser.SelectStmt, operand parser.Expr, op string, all bool) (*ruleNode, error) {
	if sel == nil {
		return nil, errNotPrintable
	}
	var left *ruleNode
	var err error
	if operand != nil {
		if left, err = q.p.node(operand); err != nil {
			return nil, err
		}
	}
	sub := q.sub(sel)
	n := &ruleNode{kind: ruleSublink, typ: catalog.OIDBool, typmod: -1, name: name, query: sub, all: all}
	cols := sub.columns()
	switch {
	case name == "EXISTS":
		return n, nil
	case left == nil:
		if len(cols) != 1 {
			return nil, errNotPrintable
		}
		n.typ, n.typmod = cols[0].typ, cols[0].typmod
		if name == "ARRAY" {
			t := q.env.funcs.Type(n.typ)
			if t == nil || t.Array == 0 {
				return nil, errNotPrintable
			}
			n.typ, n.typmod = t.Array, -1
		}
		return n, nil
	}
	parts := []*ruleNode{left}
	if left.kind == ruleRow {
		parts = left.args
	}
	if len(parts) != len(cols) || len(parts) > 1 && !slices.Contains([]string{"=", "<>", "<", "<=", ">", ">="}, op) {
		return nil, errNotPrintable
	}
	for i, l := range parts {
		want, _, err := q.env.funcs.OperandTypes(parser.OperatorName{Name: op}, []uint32{l.typ, cols[i].typ})
		if err != nil {
			return nil, err
		}
		if l, err = q.p.coerce(l, want[0], -1, true); err != nil {
			return nil, err
		}
		n.args = append(n.args, l)
	}
	n.name = op
	return n, nil
}

// call is ParseFuncOrColumn for an aggregate or window function.
func (q *viewQuery) call(x *parser.FuncCall) (*ruleNode, error) {
	p := q.p
	c := &viewCall{star: x.Star, distinct: x.Distinct, direct: -1}
	args, err := p.nodes(x.Args)
	if err != nil {
		return nil, err
	}
	if len(x.WithinGroup) > 0 {
		c.direct = len(args)
		for _, sb := range x.WithinGroup {
			n, err := p.node(sb.Expr)
			if err != nil {
				return nil, err
			}
			args = append(args, n)
		}
	}
	given := make([]parsefunc.Arg, len(args))
	for i, a := range args {
		given[i] = parsefunc.Arg{Type: a.typ, UnknownLiteral: a.typ == parsefunc.UnknownOID && a.kind == ruleConst}
	}
	fn, err := p.funcs.ResolveFunction(parsefunc.FuncName{Schema: x.Name.Schema, Name: x.Name.Name, Variadic: x.ExplicitArray()}, given)
	if err != nil || fn.ProcInfo == nil || slices.ContainsFunc(x.ArgNames, func(s string) bool { return s != "" }) || x.VariadicArray != nil {
		return nil, errNotPrintable
	}
	actual := make([]uint32, len(fn.Declared))
	for i := range actual {
		if actual[i] = fn.Declared[i]; i < len(args) {
			actual[i] = args[i].typ
		}
	}
	if err := p.funcs.Enforce(fn, actual); err != nil {
		return nil, err
	}
	if c.direct > 0 && 2*c.direct == len(args) && slices.Contains([]string{"rank", "dense_rank", "percent_rank", "cume_dist"}, fn.Name) {
		// unify_hypothetical_args
		for i := range c.direct {
			pair := []*ruleNode{args[c.direct+i], args[i]}
			if _, err := p.commonType(pair); err != nil {
				return nil, err
			}
			args[c.direct+i], args[i] = pair[0], pair[1]
		}
	}
	for i, a := range args {
		if i < len(fn.Declared) {
			if args[i], err = p.coerce(a, fn.Declared[i], -1, true); err != nil {
				return nil, err
			}
		}
	}
	n := &ruleNode{kind: ruleAggregate, typ: fn.Result, typmod: -1, name: catalog.FunctionNameSQL(x.Name), variadic: x.ExplicitArray(), call: c, args: args}
	if c.direct >= 0 {
		n.args = args[:c.direct]
		for i, sb := range x.WithinGroup {
			c.order = append(c.order, viewSort{node: args[c.direct+i], by: sb})
		}
	}
	for _, sb := range x.OrderBy {
		// An argument is sorted in the type that the function has it in.
		by := q.typed(sb.Expr)
		for i, a := range args {
			if e, err := p.node(x.Args[i]); err == nil && sameNode(e, by) {
				by = a
				break
			}
		}
		c.order = q.addSort(c.order, viewSort{node: by, by: sb})
	}
	if x.Filter != nil {
		c.filter = q.as(x.Filter, catalog.OIDBool)
	}
	if o := x.Over; o != nil {
		if o.IsBareRef {
			c.window = &viewWindow{name: o.RefName}
		} else {
			c.window = &viewWindow{}
			q.window(c.window, o)
		}
	}
	return n, nil
}
