package optimizer

import (
	"math"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// foreignLeafOf returns the unplanned ForeignScan of a leaf and the conjuncts
// of the filters above it.
func foreignLeafOf(leaf Node) (*ForeignScan, []Expr) {
	var quals []Expr
	for {
		switch x := leaf.(type) {
		case *Filter:
			quals = append(quals, splitConjuncts(x.Predicate, nil)...)
			leaf = x.Child
			continue
		case *ForeignScan:
			if x.Planned || x.Routine == nil {
				return nil, nil
			}
			return x, quals
		}
		return nil, nil
	}
}

func newFdwEnv(cat catalog.Catalog) *FdwEnv {
	env := &FdwEnv{Cat: cat, Session: fdwSessionOf(cat)}
	if st := planStateOf(cat); st != nil {
		env.Settings, env.Draft = st.settings, st.draft
		if st.fdwMemo == nil {
			st.fdwMemo = map[any]any{}
		}
		env.Memo = st.fdwMemo
	}
	return env
}

// setNeeded finds the columns that something besides quals reads.
func (c *FdwRelContext) setNeeded(quals []Expr) {
	c.Needed, c.read = c.Scan.need.columns(c.Scan, quals), nil
	if _, named := c.Scan.need.rowValue(c.Scan); named {
		c.read = c.Scan.need.withoutRow(c.Scan).columnsBut(c.Scan, quals, nil)
	} else if c.Scan.copiesRow() {
		c.read = c.Scan.need.columnsBut(c.Scan, quals, nil)
	}
	for _, at := range c.joined {
		c.Needed[at] = true
		if c.read != nil {
			c.read[at] = true
		}
	}
}

func newFdwRelContext(cat catalog.Catalog, rel *RelOptInfo, scan *ForeignScan, quals []Expr) *FdwRelContext {
	c := &FdwRelContext{
		Env:      newFdwEnv(cat),
		Rel:      rel,
		Scan:     scan,
		Restrict: quals,
	}
	c.setNeeded(quals)
	c.Pages, c.Tuples = foreignRelStats(scan.Table)
	c.wholeRow = scan.copiesRow() || scan.need != nil && scan.need.wholeRow
	return c
}

// setForeignSize is set_foreign_size.
func (c *FdwRelContext) setForeignSize() error {
	if err := c.Scan.Routine.GetForeignRelSize(c); err != nil {
		return err
	}
	c.Rel.Rows = clampRowEst(c.Rel.Rows)
	c.Tuples = math.Max(c.Tuples, c.Rel.Rows)
	c.Scan.sized = c
	return nil
}

// setForeignPathlist is set_foreign_pathlist and set_cheapest.
func (c *FdwRelContext) setForeignPathlist() error {
	c.Rel.Pathlist = nil
	if err := c.Scan.Routine.GetForeignPaths(c); err != nil {
		return err
	}
	if len(c.Rel.Pathlist) == 0 {
		return &PlanError{Code: "XX000", Message: "could not devise a query plan for the given query"}
	}
	setCheapest(c.Rel)
	return nil
}

// plan is create_foreignscan_plan: a new scan for the path, and the quals
// goopg checks above it.
func (c *FdwRelContext) plan(best *Path) (*ForeignScan, []Expr, error) {
	fp, err := c.Scan.Routine.GetForeignPlan(c, best)
	if err != nil {
		return nil, nil, err
	}
	if c.localPath != nil {
		c.joinPath, c.localPath = c.localPath, withoutQuals(c.localPath, fp.LocalQuals)
	}
	if fp.LocalQuals, err = c.ToOutput(fp.LocalQuals); err != nil {
		return nil, nil, err
	}
	n := *c.Scan
	n.Planned, n.ctx, n.path = true, c, best
	n.Needed, n.Above = append([]bool(nil), c.Needed...), append([]bool(nil), c.Needed...)
	if c.Join == nil && c.Upper == nil && c.Scan.copiesRow() {
		// The copy is a whole row there, not its columns.
		n.Above = c.Scan.need.columnsBut(c.Scan, c.Restrict, nil)
	}
	if _, whole := c.Scan.need.rowValue(c.Scan); whole && c.Join == nil && c.Upper == nil {
		n.Above = c.Scan.need.withoutRow(c.Scan).columnsBut(c.Scan, c.Restrict, nil)
	}
	AddColumns(fp.LocalQuals, n.Needed)
	n.InRow = nil
	for _, r := range c.RowValues() {
		if n.InRow == nil {
			n.InRow = make([]bool, len(n.Needed))
		}
		for _, i := range r.Columns {
			n.InRow[i] = true
		}
	}
	n.FdwExprs, n.FdwPrivate, n.AsyncCapable = fp.FdwExprs, fp.FdwPrivate, fp.AsyncCapable
	// The rows of the node, which local quals reduce further.
	n.EstRelRows = int64(best.Rows)
	n.rowCopies = nil
	if c.Join != nil {
		for _, b := range c.rowCopies() {
			n.rowCopies = append(n.rowCopies, b.Scan)
		}
	}
	local := fp.LocalQuals[:len(fp.LocalQuals):len(fp.LocalQuals)]
	for _, q := range fp.LocalJoinQuals {
		if q, err = c.localJoinQual(q); err != nil {
			return nil, nil, err
		}
		local = append(local, q)
		// AddColumns ignores the columns of other relations.
		AddColumns([]Expr{q}, n.Needed)
		AddColumns([]Expr{q}, n.Above)
	}
	// partitionPruneFor reads those of a parameterized scan, and those with values
	// from elsewhere, which lowering changes here.
	if c.Join == nil && c.Upper == nil && (c.Scan.copiesRow() || best.fdwParam != nil || c.Scan.LockParentOID != 0 && slices.ContainsFunc(c.Restrict, func(e Expr) bool { return !ownLevelOnly(e) })) {
		if n.recheck, err = c.recheckQuals(best, fp); err != nil {
			return nil, nil, err
		}
	}
	if n.Virtual, err = virtualColumnsIn(c.Env.Cat, n.Table, n.Needed); err != nil {
		return nil, nil, err
	}
	return &n, local, nil
}

// noteFdwError ends planning with an error of a wrapper, as ereport does in upstream. The
// callers of the join search take an error for "plan this another way", which would ask
// the server again, in a transaction that has failed.
func noteFdwError(cat catalog.Catalog, err error) error {
	if err == nil {
		return nil
	}
	st := planStateOf(cat)
	if st != nil && st.hashedExists && st.fdwErr == error(errFullJoinConditions) {
		st.fdwErr = nil
	}
	keepPlanError(cat, err)
	if st != nil && st.catching {
		panic(wrapperFailed{st.fdwErr})
	}
	if st == nil {
		return err
	}
	return st.fdwErr // another way can fail only because of the first one
}

// keepPlanError keeps an error for the end of planning, if it is the first one.
func keepPlanError(cat catalog.Catalog, err error) {
	if st := planStateOf(cat); st != nil && st.fdwErr == nil {
		st.fdwErr = err
	}
}

// wrapperFailed is the panic of noteFdwError.
type wrapperFailed struct{ err error }

// raiseAgain is for a recover that takes a panic for a plan that cannot be built.
func raiseAgain(r any) {
	switch r.(type) {
	case wrapperFailed, interrupted:
		panic(r)
	}
}

// joinedColumns are those of the n columns from offset that conditions on several
// relations read. One of an equivalence class is not in the statement: with
// a.x = a.y and a.x = b.z it can be a.y = b.z
// (generate_base_implied_equalities_no_const).
func joinedColumns(conds []Expr, offset, n int) []int {
	var out []int
	for _, e := range conds {
		if len(referencedColumns(e, 0, offset)) > 0 || len(referencedColumns(e, offset+n, math.MaxInt)) > 0 {
			out = append(out, referencedColumns(e, offset, n)...)
		}
	}
	return out
}

// referencedColumns are the columns of e among the n from offset.
func referencedColumns(e Expr, offset, n int) []int {
	var out []int
	walkForeignExpr(e, func(x Expr) {
		if cr, ok := x.(*ColumnRef); ok && cr.Index >= offset && cr.Index-offset < n {
			out = append(out, cr.Index-offset)
		}
	})
	return out
}

// sizeForeignRels runs GetForeignRelSize for the foreign relations of the
// problem, before anything reads the size of a relation.
func (s *searchCtx) sizeForeignRels(cat catalog.Catalog) (bool, error) {
	found := false
	if st := planStateOf(cat); st == nil || !st.foreignLeaves {
		return false, nil
	}
	var at []int
	var keys []any
	for i := range s.relInfos {
		rel := s.findRel(RelSet(1) << uint(i))
		if rel == nil || rel.foreign != nil {
			continue
		}
		if scan, _ := foreignLeafOf(rel.baseLeaf); scan != nil {
			at, keys, found = append(at, i), append(keys, waitsFor(scan)), true
		}
	}
	err := planStateOf(cat).overlappedErr(keys, func(j int) error {
		i := at[j]
		rel := s.findRel(RelSet(1) << uint(i))
		scan, quals := foreignLeafOf(rel.baseLeaf)
		c := newFdwRelContext(cat, rel, scan, quals)
		c.search, c.Offset = s, rel.baseOffset
		c.joined = joinedColumns(s.conjuncts, c.Offset, len(c.Needed))
		c.setNeeded(quals)
		if err := c.setForeignSize(); err != nil {
			return noteFdwError(cat, err)
		}
		rel.foreign = c
		s.relInfos[i].baseRows = int64(c.Tuples)
		s.relInfos[i].filteredRows = int64(rel.Rows)
		return nil
	})
	return found && err == nil, err
}

// queryPathkeysIn is query_pathkeys in the columns of rel: a key of another relation
// is replaced by a member of its equivalence class (find_em_for_rel). It is nil if
// the search knows only the first of the keys, or if an outer join above rel sets a
// key to NULL: what is sorted there is not the column of rel.
func (s *searchCtx) queryPathkeysIn(rel *RelOptInfo) []PathKey {
	if s.queryPathkeysCut || len(s.queryPathkeys) == 0 {
		return nil
	}
	u := s.pathkeyUsefulnessFor(rel.Relids)
	out := slices.Clone(s.queryPathkeys)
	for i := range out {
		rs, ok := relidsOfExpr(out[i].Expr, s.itemSpans)
		if ok && s.nulledAbove(rs, rel.Relids) {
			return nil
		}
		if !ok || rs == 0 || relsSubset(rs, rel.Relids) {
			continue
		}
		if m := s.firstMemberIn(u, out[i].Expr, rel.Relids, nil); m != nil {
			out[i].Expr = m
		}
	}
	return out
}

// firstMemberIn is the first member of the class of key that is in rels and that
// takes, if not nil, accepts. It is nil if there is none. The right side of a semijoin
// inside rels is not seen above it.
func (s *searchCtx) firstMemberIn(u *pathkeyUsefulness, key Expr, rels RelSet, takes func(Expr) bool) Expr {
	rs, ok := relidsOfExpr(key, s.itemSpans)
	if !ok {
		return nil
	}
	for _, m := range u.ecMembers {
		if m.relids == 0 || !relsSubset(m.relids, rels) || !u.sameClass(m.expr, key) || takes != nil && !takes(m.expr) ||
			slices.ContainsFunc(s.joinInfoList, func(sj *SpecialJoinInfo) bool {
				return sj != nil && sj.dropsInner() && relsOverlap(m.relids, sj.SynRighthand) && relsSubset(sj.MinLefthand|sj.MinRighthand, rels)
			}) {
			continue
		}
		// The clause of an outer join makes its sides no members of one class.
		if _, sameSide := s.nullableSidesOf(m.relids | rs); sameSide {
			return m.expr
		}
	}
	return nil
}

// nulledAbove says whether an outer join that is not part of the join of rels has
// columns of keys, which are among rels, on a nullable side.
func (s *searchCtx) nulledAbove(keys, rels RelSet) bool {
	return slices.ContainsFunc(s.joinInfoList, func(sj *SpecialJoinInfo) bool {
		if sj == nil || sj.Jointype != parser.JoinLeft && sj.Jointype != parser.JoinFull ||
			relsOverlap(sj.SynLefthand, sj.SynRighthand) || relsSubset(sj.MinLefthand|sj.MinRighthand, rels) {
			return false
		}
		return relsOverlap(keys&rels, sj.SynRighthand) || sj.Jointype == parser.JoinFull && relsOverlap(keys&rels, sj.SynLefthand)
	})
}

// addForeignPaths runs GetForeignPaths; the paths replace the one that
// buildInitialRels gave every leaf.
func (s *searchCtx) addForeignPaths(cat catalog.Catalog) error {
	var rels []*RelOptInfo
	var keys []any
	for i := range s.relInfos {
		if rel := s.findRel(RelSet(1) << uint(i)); rel != nil && rel.foreign != nil && rel.foreign.Join == nil {
			rels, keys = append(rels, rel), append(keys, rel.foreign.waitsFor())
		}
	}
	if s.deriveTogether(rels, keys) {
		clear(keys)
	}
	return planStateOf(cat).overlappedErr(keys, func(i int) error {
		rels[i].foreign.QueryPathkeys = s.queryPathkeysIn(rels[i])
		return noteFdwError(cat, rels[i].foreign.setForeignPathlist())
	})
}

// deriveTogether reports that an equality of a class compares two of rels which
// wait for different servers: the first of them to ask for its clauses decides how
// the statements for both have it (derive).
func (s *searchCtx) deriveTogether(rels []*RelOptInfo, keys []any) bool {
	if s.clauses == nil {
		return false
	}
	return slices.ContainsFunc(s.clauses.all, func(ri *restrictInfo) bool {
		if ri == nil || !ri.isEquijoin || ri.ecID == noEquivClass {
			return false
		}
		first := -1
		for i, rel := range rels {
			if !relsOverlap(ri.relids, rel.Relids) {
				continue
			}
			if first >= 0 && keys[i] != keys[first] {
				return true
			}
			first = i
		}
		return false
	})
}

// createForeignScanPlan builds the scan of a PathForeign. A failing wrapper
// leaves its error for the end of planning.
func createForeignScanPlan(p *Path) Node {
	c := p.Rel.foreign
	if c == nil {
		panic("createPlan: PathForeign over a relation without a foreign-data wrapper")
	}
	n, local, err := c.plan(p)
	if err != nil {
		_ = noteFdwError(c.Env.Cat, err)
		return p.Rel.baseLeaf
	}
	if c.localPath != nil {
		local, lay := createPlanNode(c.localPathOf(p))
		n.setLocalJoin(local, lay, c.columns)
	}
	if len(local) == 0 {
		return n
	}
	return &Filter{pos: n.pos, Child: n, Predicate: combineAnd(local), LeafLocal: true}
}

// planForeignLeaves plans the foreign scans that the join search did not see:
// it declines some FROM lists, and members of appendrels and the sources of
// data-modifying statements never enter it. Filters directly above a scan are
// its restrictions. Nodes are changed in place, since a CTE's body can be
// reachable in more than one way.
func planForeignLeaves(root Node, cat catalog.Catalog) error {
	st := planStateOf(cat)
	above := conditionsAboveLeaves(root)
	var leaves []Node
	var keys []any
	seen := map[*ForeignScan]bool{}
	forEachPlanNodeDeep(root, func(n Node) {
		if scan, _ := foreignLeafOf(n); scan != nil && !seen[scan] {
			seen[scan] = true
			leaves, keys = append(leaves, n), append(keys, waitsFor(scan))
		}
	})
	if st.fdwErr != nil {
		return st.fdwErr
	}
	err := st.overlappedErr(keys, func(i int) error {
		n := leaves[i]
		scan, quals := foreignLeafOf(n)
		rel := newRelOptInfo(1, float64(scan.EstRelRows), tupleWidth(scan.schema))
		rel.NCols = len(scan.schema)
		rel.baseLeaf = n
		c := newFdwRelContext(cat, rel, scan, quals)
		if once := slices.DeleteFunc(slices.Clone(quals), above.checks); len(once) < len(quals) {
			c.setNeeded(once)
		}
		planned, local, err := func() (*ForeignScan, []Expr, error) {
			if err := c.setForeignSize(); err != nil {
				return nil, nil, err
			}
			if err := c.setForeignPathlist(); err != nil {
				return nil, nil, err
			}
			best := rel.CheapestTotal
			planned, local, err := c.plan(best)
			if err == nil {
				stampPlanCost(planned, best)
			}
			return planned, local, err
		}()
		if err != nil {
			return noteFdwError(cat, err)
		}
		*scan = *planned
		if f, ok := n.(*Filter); ok {
			f.Child, f.LeafLocal = scan, true
			f.Predicate = combineAnd(local)
			if len(local) == 0 {
				f.Predicate = &BooleanConst{pos: f.pos, Value: true}
			}
			stampPlanCost(f, rel.CheapestTotal)
		}
		return nil
	})
	if err != nil || st.fdwErr != nil {
		return st.fdwErr
	}
	return planForeignTargets(root, cat)
}

// checkedColumns are the references of conditions by position.
type checkedColumns map[foreignRefPos]bool

// conditionsAboveLeaves lists the columns in the conditions of a plan that are
// not on a foreign scan. pushSingleSideQualsIntoInnerJoinInputs copies some of
// them to the scan, and those still need their columns.
func conditionsAboveLeaves(root Node) checkedColumns {
	out := checkedColumns{}
	note := func(e Expr) {
		walkForeignExpr(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok {
				out[foreignRefPos{cr.Name, cr.Pos()}] = true
			}
		})
	}
	forEachPlanNodeDeep(root, func(n Node) {
		if f, ok := n.(*Filter); ok {
			if scan, _ := foreignLeafOf(n); scan == nil {
				note(f.Predicate)
			}
		}
		if j, ok := n.(*Join); ok && j.Predicate != nil {
			note(j.Predicate)
		}
	})
	return out
}

func (c checkedColumns) checks(e Expr) bool {
	found := false
	walkForeignExpr(e, func(x Expr) {
		if cr, ok := x.(*ColumnRef); ok && c[foreignRefPos{cr.Name, cr.Pos()}] {
			found = true
		}
	})
	return found
}

// foreignNeed is what one query reads from the relations of its FROM list, as
// written: PostgreSQL's attr_needed. Every rule errs towards needing a column.
type foreignNeed struct {
	all bool
	// wholeRow says that every column is needed for a copy of the row.
	wholeRow bool
	// rowCopies says that the query has a locking clause: a row mark on a foreign
	// table carries a copy of the row (ROW_MARK_COPY).
	rowCopies bool
	// implied are conditions that restrictions of the tables stand for
	// (constantClasses).
	implied []Expr
	// withoutList is the need of the same query without its select list.
	withoutList func() *foreignNeed
	// from is the FROM list of the query, to tell it from another one.
	from *parser.RangeVar
	// refs are the references outside WHERE and ON.
	refs foreignRefs
	// returned is one more than the number of references before those of the
	// RETURNING list of a changed foreign table, 0 if there is no such list.
	returned int
	// change is the statement if that is an UPDATE or DELETE of a foreign table. The
	// target has a need of its own there.
	change *foreignChange
	// rows says that the row of a pulled-up subquery is read, whose columns can
	// come from any relation.
	rows bool
	// conjuncts are those of WHERE and ON. A column that only restrictions of
	// its own relation read is not needed above the scan.
	conjuncts []foreignConjunct
}

type foreignConjunct struct {
	pos, nrefs int
	refs       foreignRefs
	sublink    bool
	opaque     bool // shares its position with another
	// twins is the number of others with the same position and references: the
	// halves of a BETWEEN.
	twins int
	// ambiguous says that the same column is at the same position elsewhere.
	ambiguous bool
}

type foreignRefs struct {
	// cols maps a column to the qualifiers it was read with ("" for none).
	cols map[string]map[string]bool
	// whole has the qualifiers of whole-row references; "" is a bare star.
	whole map[string]bool
	n     int
	// seq has all of them in the order written; col is foreignRowRef for the
	// row of a relation as a value, and "*" for a list of its columns.
	seq []foreignRef
	at  []foreignRefPos
	// late is where those in PlaceHolders go, if it is set: PostgreSQL adds the
	// columns for them after all others.
	late *foreignRefs
}

// of is where the references in e go, what a name of the query stands for.
func (r *foreignRefs) of(e Expr) *foreignRefs {
	if c, ok := e.(*CaseExpr); ok && c.PlaceHolder && r.late != nil {
		return r.late
	}
	return r
}

// foreignRefPos is one reference in the text of the query.
type foreignRefPos struct {
	name string
	pos  int
}

type foreignRef struct{ qual, col string }

const foreignRowRef = "*row"

func (r *foreignRefs) add(qual, col string) {
	if r.cols == nil {
		r.cols = map[string]map[string]bool{}
	}
	if r.cols[col] == nil {
		r.cols[col] = map[string]bool{}
	}
	r.cols[col][qual] = true
	r.n++
	r.seq = append(r.seq, foreignRef{qual, col})
}

// collect records the references under v. nested says that v is inside a
// subquery, where a bare star is the subquery's own.
func (r *foreignRefs) collect(v reflect.Value, nested bool) (sublink bool) {
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() || !v.CanInterface() {
			return false
		}
		switch x := v.Interface().(type) {
		case *parser.ColumnRef:
			r.add(x.Table, x.Column)
			r.at = append(r.at, foreignRefPos{x.Column, x.Pos()})
			return false
		case *parser.StarExpr:
			if x.Table != "" || !nested {
				r.addStar(x.Table)
			}
			return false
		case *parser.SelectStmt:
			r.collect(v.Elem(), true)
			return true
		}
		return r.collect(v.Elem(), nested)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanInterface() && r.collect(f, nested) {
				sublink = true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if r.collect(v.Index(i), nested) {
				sublink = true
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if r.collect(it.Value(), nested) {
				sublink = true
			}
		}
	}
	return sublink
}

func (n *foreignNeed) addStatement(s *parser.SelectStmt, by *needCollector) {
	n.rowCopies = n.rowCopies || len(s.Locking) > 0
	above := *s
	above.Where, above.With, above.SetOp = nil, nil, nil
	above.FromExprs, above.From = nil, nil
	for _, t := range s.Targets {
		from := len(n.refs.seq)
		by.collect(&n.refs, reflect.ValueOf(t.Expr))
		if _, ok := t.Expr.(*parser.StarExpr); ok && len(n.refs.seq) > from {
			n.refs.seq[from].col = "*"
		}
	}
	above.Targets = nil
	// The name of an output column stands for what the select list has there
	// (findTargetlistEntrySQL92).
	above.OrderBy = slices.DeleteFunc(slices.Clone(s.OrderBy), func(o parser.SortBy) bool { return namesOutput(o.Expr, s.Targets) })
	above.DistinctOn = slices.DeleteFunc(slices.Clone(s.DistinctOn), func(e parser.Expr) bool { return namesOutput(e, s.Targets) })
	by.collect(&n.refs, reflect.ValueOf(above))
	n.addQual(s.Where, by)
	item := func(rv parser.RangeVar) {
		// Only a LATERAL item reads its neighbours. A function is one always.
		if rv.Subquery == nil || rv.Lateral {
			by.collect(&n.refs, reflect.ValueOf(rv))
		}
	}
	for _, rv := range s.From {
		item(rv)
	}
	using := by.usingReads()
	var chain func(fe parser.FromExpr)
	chain = func(fe parser.FromExpr) {
		item(fe.Base)
		for _, j := range fe.Joins {
			if inner, ok := j.Right.GroupedJoin(); ok {
				chain(inner)
			} else {
				item(j.Right)
			}
			if slices.ContainsFunc(using, func(u usingRead) bool { return u.pos == j.Pos() }) {
				// added below
			} else if j.Natural {
				n.all = true
			} else {
				for _, u := range j.Using {
					n.refs.add("", u)
				}
			}
			n.addQual(j.On, by)
		}
	}
	for _, fe := range s.FromExprs {
		chain(fe)
	}
	for _, u := range using {
		c := foreignConjunct{pos: u.pos}
		c.refs.addResolved(u.left)
		c.refs.addResolved(u.right)
		c.nrefs = c.refs.n
		n.addConjunct(c)
	}
}

func (n *foreignNeed) addQual(e parser.Expr, by *needCollector) {
	if e == nil {
		return
	}
	if b, ok := e.(*parser.BinaryOp); ok && b.Op == parser.OpAnd {
		n.addQual(b.Left, by)
		n.addQual(b.Right, by)
		return
	}
	c := foreignConjunct{pos: e.Pos()}
	c.sublink = by.collect(&c.refs, reflect.ValueOf(e))
	c.nrefs = c.refs.n
	n.addConjunct(c)
}

func (n *foreignNeed) addConjunct(c foreignConjunct) {
	for i := range n.conjuncts {
		o := &n.conjuncts[i]
		if o.pos == c.pos {
			if !o.sublink && !c.sublink && len(c.refs.seq) > 0 && slices.Equal(o.refs.seq, c.refs.seq) && slices.Equal(o.refs.at, c.refs.at) {
				o.twins++
				c.twins++
			} else {
				o.opaque, c.opaque = true, true
			}
		}
		// The text of a view has positions of its own.
		for _, r := range c.refs.at {
			if slices.Contains(o.refs.at, r) {
				o.ambiguous, c.ambiguous = true, true
			}
		}
	}
	n.conjuncts = append(n.conjuncts, c)
}

// resolvePulled adds what the columns of pulled-up subqueries stand for.
func (n *foreignNeed) resolvePulled(pulled []*pulledDerivedRel, bindings []rangeBinding) {
	resolve := func(refs *foreignRefs) {
		written, before := refs.n, len(refs.seq)
		// A subquery can read another pulled-up one.
		for range pulled {
			for _, r := range pulled {
				alias := r.alias
				whole := refs.whole[""] || refs.whole[alias] || refs.cols[alias][""]
				for _, ref := range refs.seq {
					if ref.col == foreignRowRef && (ref.qual == "" || ref.qual == alias) || ref.qual == "" && ref.col == alias {
						n.rows = true
					}
				}
				for i, name := range r.names {
					by := refs.cols[name]
					if !whole && !by[""] && !by[alias] {
						continue
					}
					to := refs.of(r.cols[i])
					known := WalkExprHostScope(r.cols[i], func(e Expr) {
						if cr, ok := e.(*ColumnRef); ok {
							qual := ""
							if cr.SourceTableIdx != 0 {
								qual = relationKey(cr.SourceTableIdx)
							}
							to.add(qual, cr.Name)
						}
					})
					if !known || exprHasSublinkPlan(r.cols[i]) {
						n.all = true
					}
				}
			}
		}
		refs.n = written
		if len(pulled) > 0 && refs.whole[""] {
			// `*` does not mean the relations in the subqueries.
			delete(refs.whole, "")
			for _, b := range bindings {
				if !b.pulledHidden && b.table != nil {
					refs.whole[markedName(b.alias, b.table)] = true
				}
			}
			var seq []foreignRef
			for _, r := range refs.seq[:before] {
				if r.qual != "" || r.col != "*" && r.col != foreignRowRef {
					seq = append(seq, r)
					continue
				}
				for i, b := range bindings {
					switch {
					case b.table == nil:
					case !b.pulledHidden:
						seq = append(seq, foreignRef{markedName(b.alias, b.table), r.col})
					case i == 0 || !bindings[i-1].pulledHidden:
						// The subqueries that begin here.
						keys := map[string]bool{}
						for _, h := range bindings[i:] {
							if !h.pulledHidden {
								break
							}
							keys[relationKey(h.sourceIdx)] = true
						}
						for _, c := range refs.seq[before:] {
							if keys[c.qual] {
								seq = append(seq, c)
							}
						}
					}
				}
			}
			refs.seq = append(seq, refs.seq[before:]...)
		}
	}
	resolve(&n.refs)
	for i := range n.conjuncts {
		resolve(&n.conjuncts[i].refs)
	}
	if late := n.refs.late; late != nil && len(late.seq) > 0 {
		late.at, n.refs.late = nil, nil
		n.conjuncts = append(n.conjuncts, foreignConjunct{refs: *late, opaque: true})
	}
}

// columns applies the need to a scan whose restrictions are quals.
func (n *foreignNeed) columns(scan *ForeignScan, quals []Expr) []bool {
	out := n.columnsBut(scan, quals, nil)
	if scan.copiesRow() {
		for i := range out {
			out[i] = true
		}
	}
	return out
}

// columnsBut leaves out the conjuncts in done too.
func (n *foreignNeed) columnsBut(scan *ForeignScan, quals []Expr, done map[*foreignConjunct]bool) []bool {
	out := make([]bool, len(scan.schema))
	if n == nil || n.all || scan.renamed {
		for i := range out {
			out[i] = true
		}
		return out
	}
	alias, key := scan.nameInQuery(), scan.needKey
	anyName := scan.member && (scan.parentName == "" || key == "")
	mine := func(qual string) bool {
		return qual == "" || qual == alias || qual == key || anyName
	}
	reads := func(r *foreignRefs, i int) bool {
		for q := range r.cols[scan.schema[i].Name] {
			if mine(q) {
				return true
			}
		}
		if i >= len(scan.Table.Columns) {
			return false // no whole row has the ctid
		}
		for q := range r.whole {
			if !mine(q) {
				continue
			}
			// A star in a list names the columns of the parent; anywhere else it is
			// the row, which is converted to the parent's type.
			if i >= len(scan.ownColumns) || !scan.ownColumns[i] || slices.Contains(r.seq, foreignRef{q, foreignRowRef}) {
				return true
			}
		}
		// The name of a relation is a reference to its row.
		for name := range r.cols {
			if r.cols[name][""] && (name == alias || anyName) && !schemaHasColumn(scan.schema, name) {
				return true
			}
		}
		return false
	}
	restricts, number := make(map[int]int, len(quals)), make(map[int]int, len(quals))
	sublinks := make(map[int]bool)
	checked := make(map[foreignRefPos]bool)
	for _, q := range slices.Concat(quals, n.impliedIn(scan)) {
		refs := 0
		WalkExprHostScope(q, func(e Expr) {
			if cr, ok := e.(*ColumnRef); ok {
				refs++
				checked[foreignRefPos{cr.Name, cr.pos}] = true
			} else if _, ok := e.(*OuterColumnRef); ok {
				refs++
			}
		})
		// A subquery that became a join is not in the restriction.
		sublinks[q.Pos()] = exprHasSublinkPlan(q)
		restricts[q.Pos()] = refs
		number[q.Pos()]++
	}
	// The planner also changes conditions: it takes a common part out of an OR,
	// makes an ANY of it, or compares rows column by column. Such a condition is
	// checked here if it is on this relation alone and a part of it is.
	restricted := func(c *foreignConjunct) bool {
		if c.ambiguous || c.sublink || len(c.refs.whole) > 0 || !slices.ContainsFunc(c.refs.at, func(r foreignRefPos) bool { return r.pos > 0 && checked[r] }) {
			return false
		}
		for name, quals := range c.refs.cols {
			if !schemaHasColumn(scan.schema, name) {
				return false
			}
			for q := range quals {
				if !mine(q) {
					return false
				}
			}
		}
		return true
	}
	for i := range scan.schema {
		out[i] = reads(&n.refs, i)
		for j := 0; j < len(n.conjuncts) && !out[i]; j++ {
			c := &n.conjuncts[j]
			if done[c] {
				continue
			}
			refs, isRestriction := restricts[c.pos]
			if !c.opaque && isRestriction && number[c.pos] > c.twins && (refs == c.nrefs || c.sublink) && c.sublink == sublinks[c.pos] {
				continue
			}
			if restricted(c) {
				continue
			}
			out[i] = reads(&c.refs, i)
		}
	}
	return out
}

// sameQuery says that both are needs of one query level.
func (n *foreignNeed) sameQuery(o *foreignNeed) bool {
	return n == o || n != nil && o != nil && n.change != nil && n.change == o.change
}

// nameInQuery is the name by which the query refers to the scan's columns.
func (n *ForeignScan) nameInQuery() string {
	switch {
	case n.member && n.parentName != "":
		return n.parentName
	case n.Alias != "":
		return n.Alias
	}
	return n.Table.Name
}

func schemaHasColumn(s Schema, name string) bool {
	for _, c := range s {
		if c.Name == name {
			return true
		}
	}
	return false
}

// annotateForeignLeaves tells the foreign scans of a FROM list what the query
// reads. A subquery planned on its own has done so for its scans already.
func annotateForeignLeaves(from Node, s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) {
	st := planStateOf(cat)
	if st != nil && st.virtualMembers {
		dropUnusedVirtual(from, func() *foreignNeed { return statementNeed(s, ctx) })
	}
	if st == nil || !st.foreignLeaves {
		if scope := rtableScopeFrom(ctx); scope != nil && len(ctx.pulledDerived) > 0 {
			numberRelations(from, nil, s, ctx, scope, cat) // for the names in EXPLAIN
		}
		return
	}
	leaves := unannotatedForeign(from)
	var need *foreignNeed
	if ch := changeOf(cat, s); ch != nil && ch.target.tree == nil {
		need = ch.needOfOthers(ctx)
	} else {
		need = statementNeed(s, ctx)
	}
	scope := rtableScopeFrom(ctx)
	var own []*ForeignScan
	for _, l := range leaves {
		if l.need == nil {
			if l.setNeed(need); l.ownNeed != nil {
				l.setNeed(l.ownNeed)
			}
			l.MarkCtid = l.tree == nil && l.copiesRow() && scope.memberOfLocal(l)
			own = append(own, l)
		} else if l.target {
			own = append(own, l) // only its number is missing
		}
	}
	for _, l := range foreignLeavesOf(from) {
		if l.outputs != nil {
			if err := l.narrow(need); err != nil {
				_ = noteFdwError(cat, err)
				break
			}
		}
	}
	ctx.foreignNeed = need
	ctx.foreignRTLen, ctx.foreignBodies, ctx.foreignRels = numberRelations(from, own, s, ctx, scope, cat)
}

// foreignLeavesOf returns the foreign scans of a FROM list.
func foreignLeavesOf(from Node) []*ForeignScan {
	var leaves []*ForeignScan
	seen := map[Node]bool{}
	var walk func(Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		switch x := n.(type) {
		case *ForeignScan:
			leaves = append(leaves, x)
			return
		case *CTEScan:
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(from)
	return leaves
}

func statementNeed(s *parser.SelectStmt, ctx *resolveContext) *foreignNeed {
	need := &foreignNeed{from: firstInFrom(s)}
	need.refs.late = &foreignRefs{}
	need.addStatement(s, &needCollector{ctx: ctx})
	var bodies func([]*pulledDerivedRel)
	bodies = func(pulled []*pulledDerivedRel) {
		for _, r := range pulled {
			body := *r.body
			body.Targets = nil
			need.addStatement(&body, &needCollector{ctx: r.scope, left: r.left})
			bodies(r.inner)
		}
	}
	bodies(ctx.pulledDerived)
	need.resolvePulled(ctx.pulledDerived, ctx.bindings)
	if len(s.Targets) > 0 {
		need.withoutList = func() *foreignNeed {
			c := *s
			c.Targets = nil
			return statementNeed(&c, ctx)
		}
	}
	if st := planStateOf(ctx.cat); st != nil && (len(st.lock.clauses) > 0 || st.lock.marks) {
		need.rowCopies = true
	}
	return need
}

// lockRank orders lock strengths as LockClauseStrength does.
func lockRank(s LockStrength) int {
	switch s {
	case LockStrengthForKeyShare:
		return 1
	case LockStrengthForShare:
		return 2
	case LockStrengthForNoKeyUpdate:
		return 3
	case LockStrengthForUpdate:
		return 4
	}
	return 0
}

// locksForeignRel reports a locking clause of s over a foreign table. The plan
// then has a LockRows node, even if it has no local relation to lock.
func locksForeignRel(s *parser.SelectStmt, ctx *resolveContext) bool {
	if len(s.Locking) == 0 || ctx == nil {
		return false
	}
	for _, b := range ctx.bindings {
		if b.table != nil && b.table.ForeignServerName != "" {
			if b.pulledHidden {
				if b.pulledLock.strength != 0 {
					return true
				}
				continue
			}
			for _, lc := range s.Locking {
				if len(lc.Targets) == 0 {
					return true
				}
				for _, name := range lc.Targets {
					if o, ok := findBindingByName(ctx.bindings, name); ok && o.offset == b.offset {
						return true
					}
				}
			}
		}
	}
	return false
}

// walkForeignExpr visits every expression of the same query level in e;
// walkExprTree leaves out the operands of IN.
func walkForeignExpr(e Expr, visit func(Expr)) {
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		visit(x)
		return true
	}})
}
