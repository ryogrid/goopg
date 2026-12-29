package optimizer

import (
	"maps"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// The members of an appendrel as relations of their own: set_append_rel_size
// and set_append_rel_pathlist (allpaths.c) for a child whose columns are not
// those of the parent, place by place: a foreign table, a partition or an
// inheritance child with another column order, a member of UNION ALL.

// appendMember is the way from the rows of a member's scan to those of the
// appendrel: append_rel_info's translated_vars.
type appendMember struct {
	targets []Expr // per column of the appendrel, over the output of the scan
	schema  Schema
	from    int // baseOffset of the scan's relation
	at      []int // the coordinates of the targets, if they are not one after the other
}

// maxMemberColumns is more columns than a scan has (MaxTupleAttributeNumber).
const maxMemberColumns = 2048

// splitAppendMember takes the projections off member. Without a translation for
// every column the member is a relation that only its own plan can read.
func splitAppendMember(member Node) (Node, *appendMember) {
	top, ok := member.(*Project)
	if !ok {
		return member, nil
	}
	m := &appendMember{targets: top.Targets, schema: top.Output()}
	base := top.Child
	for {
		p, ok := base.(*Project)
		if !ok {
			break
		}
		targets := make([]Expr, len(m.targets))
		for i, t := range m.targets {
			if targets[i], ok = substituteProjectTargets(t, p.Targets); !ok {
				return member, nil
			}
		}
		m.targets, base = targets, p.Child
	}
	if _, ok := leafBaseScan(base).(*SeqScan); ok {
		return base, m
	}
	if scan, _ := foreignLeafOf(base); scan != nil {
		return base, m
	}
	return member, nil // or it is planned already
}

// toMember is adjust_appendrel_attrs: e over the columns of the appendrel, which
// begin at offset, as an expression over the scan of the member.
func (m *appendMember) toMember(e Expr, offset int) (Expr, bool) {
	return replaceMemberColumns(e, func(c *ColumnRef) (Expr, bool) {
		at := c.Index - offset
		if at < 0 || at >= len(m.targets) || c.Name != "" && m.schema[at].Name != c.Name {
			return nil, false
		}
		return m.column(at)
	})
}

func (m *appendMember) column(at int) (Expr, bool) {
	return cloneExprRefs(m.targets[at], scopeVeto, exprRewriter{Rewrite: func(n Expr) Expr {
		if c, ok := n.(*ColumnRef); ok && m.from != 0 {
			cp := *c
			cp.Index += m.from
			return &cp
		}
		return n
	}})
}

// joinClausesOf is the join search as the wrapper of a member sees it: with the
// member's columns, which begin at m.from, in the clauses of parent. The result
// also has the original of every clause.
func (s *searchCtx) joinClausesOf(parent *RelOptInfo, m *appendMember) (*searchCtx, map[*restrictInfo]*restrictInfo) {
	from := map[*restrictInfo]*restrictInfo{}
	own := *s
	own.fdwDerived = nil
	own.clauses = &restrictInfoList{}
	move := func(e Expr) (Expr, bool) {
		if e == nil {
			return nil, true
		}
		return replaceMemberColumns(e, func(c *ColumnRef) (Expr, bool) {
			at := c.Index - parent.baseOffset
			if at < 0 || at >= len(m.targets) {
				return c, true
			}
			return m.column(at)
		})
	}
	for _, ri := range s.clauses.all {
		if ri == nil || !relsOverlap(ri.relids, parent.Relids) || ri.relids == parent.Relids {
			continue
		}
		s.joinClauseSelectivity(ri) // it is kept in the copy
		cp := *ri
		var ok1, ok2, ok3 bool
		cp.clause, ok1 = move(ri.clause)
		cp.leftKey, ok2 = move(ri.leftKey)
		cp.rightKey, ok3 = move(ri.rightKey)
		if ok1 && ok2 && ok3 {
			own.clauses.all = append(own.clauses.all, &cp)
			from[&cp] = ri
		}
	}
	return &own, from
}

// memberRel is the relation of one member, and a function that adds its paths.
// restrict is the condition on the appendrel, in the coordinates of its output.
// An error of a foreign-data wrapper is kept for the end of planning.
func (s *searchCtx) memberRel(parent *RelOptInfo, member Node, restrict *Filter, out Schema, pinfo baseRelInfo) (*RelOptInfo, func() bool) {
	if restrict != nil && restrict.Predicate != nil {
		member = restrictMember(member, restrict, out)
	}
	base, m := splitAppendMember(member)
	rows := math.Max(float64(EstimateRows(base)), 1)
	rel := newRelOptInfo(parent.Relids, rows, parent.Width)
	rel.NCols, rel.AvgVarBytes = parent.NCols, parent.AvgVarBytes
	rel.ConsiderStartup = parent.ConsiderStartup
	rel.NeededCols, rel.NeededColsKnown = parent.NeededCols, parent.NeededColsKnown
	rel.OutputCols, rel.OutputColsKnown = parent.OutputCols, parent.OutputColsKnown
	rel.baseLeaf, rel.baseOffset = member, parent.baseOffset
	if m == nil {
		return rel, func() bool {
			p := newPrebuiltPath(rel, member)
			pc := upperInputPathCost(member)
			p.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
			p.DisabledNodes = prebuiltLeafDisabledNodes(s.cp, member)
			p.Pathkeys = s.memberPathkeys(parent, member)
			s.baseRelNarrowedWidths(parent).applyTo(p)
			addPath(rel, p, "append-member")
			setCheapest(rel)
			return true
		}
	}
	if len(out) == len(m.schema) {
		// The query knows the columns by the names of the first member of UNION ALL.
		m.schema = slices.Clone(m.schema)
		for i := range out {
			m.schema[i].Name = out[i].Name
		}
	}
	scan := newRelOptInfo(parent.Relids, rows, parent.Width)
	scan.NCols, scan.AvgVarBytes = len(base.Output()), parent.AvgVarBytes
	scan.ConsiderStartup, scan.ConsiderParallel = parent.ConsiderStartup, parent.ConsiderParallel
	scan.baseLeaf = base
	if s.nrels > 1 {
		// Behind the columns of the whole search, so that no clause mixes them up.
		for _, r := range s.levelRels(1) {
			scan.baseOffset = max(scan.baseOffset, r.baseOffset+r.NCols)
		}
		// Members of two relations can be joined where their server is.
		scan.baseOffset += bits.TrailingZeros32(uint32(parent.Relids)) * maxMemberColumns
	}
	m.from = scan.baseOffset
	rel.memberScan, rel.memberOf = scan, m
	pathlist := func() error {
		s.addLocalMemberPaths(parent, scan, base, m, pinfo)
		return nil
	}
	if fs, quals := foreignLeafOf(base); fs != nil {
		var err error
		if pathlist, err = s.foreignMember(parent, scan, fs, quals, m); err != nil {
			_ = noteFdwError(s.cat, err)
			return nil, nil
		}
		rel.Rows = scan.Rows
	}
	return rel, func() bool {
		if err := pathlist(); err != nil {
			_ = noteFdwError(s.cat, err)
			return false
		}
		// The reltarget of the parent is that of the member (set_append_rel_size).
		narrow := s.baseRelNarrowedWidths(parent)
		for _, p := range scan.Pathlist {
			w := &Path{Kind: PathAppendMember, Rel: rel, Children: []*Path{p}, member: m,
				Cost: p.Cost, Rows: p.Rows, Pathkeys: p.Pathkeys, DisabledNodes: p.DisabledNodes,
				RequiredOuter: p.RequiredOuter, ParallelSafe: p.ParallelSafe}
			narrow.applyTo(w)
			addPath(rel, w, "append-member")
		}
		setCheapest(rel)
		return true
	}
}

// restrictMember gives the member its copy of the appendrel's condition
// (apply_child_basequals); what cannot be translated stays above it.
func restrictMember(member Node, restrict *Filter, out Schema) Node {
	f := &Filter{pos: restrict.pos, Child: member, Predicate: restrict.Predicate, LeafLocal: restrict.LeafLocal}
	clone := cloneMemberChain(member)
	m, ok := appendRelMemberOf(clone)
	if !ok {
		return f
	}
	f.Child = clone
	pushFilterIntoMembers(f, out, []appendRelMember{m})
	if bc, isTrue := f.Predicate.(*BooleanConst); isTrue && bc.Value {
		return clone
	}
	return f
}

// addLocalMemberPaths gives scan, a table of this server, its paths.
func (s *searchCtx) addLocalMemberPaths(parent, scan *RelOptInfo, base Node, m *appendMember, pinfo baseRelInfo) {
	tbl := leafBaseScan(base).(*SeqScan).Table
	info := pinfo
	info.table, info.statsTable, info.appendrel = tbl, nil, false
	info.baseRows = childRelTuples(base, tbl)
	info.localFilter = memberLocalFilter(base)
	info.hasLocalFilter = info.localFilter != nil
	p := newPrebuiltPath(scan, base)
	_, qualOps := conjunctsEvalOps(splitConjuncts(info.localFilter, nil))
	pages, tuples := memberSeqScanSize(base, tbl, s.hasInheritors(tbl))
	p.Cost = costSeqscan(s.cp, pages, tuples, qualOps)
	p.DisabledNodes = prebuiltLeafDisabledNodes(s.cp, base)
	addPath(scan, p, "append-member.seqscan")
	scan.memberKeys = map[string]Expr{}
	exprKeyOf := leafExprKeyOf(base)
	useful := func(key Expr) {
		e, ok := m.toMember(key, parent.baseOffset)
		name := ""
		if c, isCol := e.(*ColumnRef); isCol {
			name = c.Name
		} else if ok && exprKeyOf != nil {
			if k := exprKeyOf(e); k != nil {
				name = k.name
			}
		}
		if ok && name != "" && scan.memberKeys[name] == nil {
			scan.memberKeys[name] = key
		}
	}
	if s.nrels > 1 {
		merge := mergeableColumnExprsFor(parent.Relids, s.clausesAll(), nil)
		for _, name := range slices.Sorted(maps.Keys(merge)) {
			useful(merge[name])
		}
	}
	for _, pk := range s.queryPathkeys {
		useful(pk.Expr)
	}
	scan.memberNeeded = s.memberNeeded(parent, base, m, tbl)
	s.addChildIndexPaths(scan, tbl)
}

// memberNeeded is what check_index_only wants to know: the columns of the
// member's table that the statement reads. nil means that this is not known.
func (s *searchCtx) memberNeeded(parent *RelOptInfo, base Node, m *appendMember, tbl *catalog.Table) []catalog.Column {
	known := s.neededColsKnown && s.neededCols != nil
	out := base.Output()
	read, tableoid := make([]bool, len(out)), false
	mark := func(e Expr) bool {
		ok := true
		visitColumnRefNodes(e, func(c *ColumnRef) {
			if c.Index < 0 || c.Index >= len(out) {
				ok = false
				return
			}
			read[c.Index] = true
		}, func() { ok = false })
		return ok
	}
	for i, t := range m.targets {
		if known && !neededColumnNamedFor(s.neededCols, "", m.schema[i].Name) {
			continue
		}
		if !mark(t) {
			return nil
		}
		tableoid = tableoid || strings.EqualFold(m.schema[i].Name, "tableoid")
	}
	for _, q := range extractFilterConjuncts(base) {
		if !mark(q) {
			return nil
		}
	}
	cols := []catalog.Column{}
	if tableoid {
		cols = append(cols, catalog.Column{Name: "tableoid"})
	}
	for i, r := range read {
		if !r {
			continue
		}
		at := slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == out[i].Name })
		if at < 0 {
			cols = append(cols, catalog.Column{Name: out[i].Name})
		} else {
			cols = append(cols, tbl.Columns[at])
		}
	}
	return cols
}

// foreignMember asks the wrapper of a foreign member, which has the query's order
// in its own columns, for the size, and returns what asks it for paths.
func (s *searchCtx) foreignMember(parent, scan *RelOptInfo, fs *ForeignScan, quals []Expr, m *appendMember) (func() error, error) {
	c := newFdwRelContext(s.cat, scan, fs, quals)
	c.Offset = scan.baseOffset
	back := map[Expr]Expr{}
	for _, pk := range s.queryPathkeysIn(parent) {
		e, ok := m.toMember(pk.Expr, parent.baseOffset)
		if !ok || s.queryPathkeysCut {
			c.QueryPathkeys = nil
			break
		}
		back[e] = pk.Expr
		pk.Expr = e
		c.QueryPathkeys = append(c.QueryPathkeys, pk)
	}
	for _, at := range joinedColumns(s.conjuncts, parent.baseOffset, len(m.targets)) {
		if e, ok := m.column(at); ok {
			c.joined = append(c.joined, referencedColumns(e, c.Offset, len(c.Needed))...)
		}
	}
	c.setNeeded(quals)
	if err := c.setForeignSize(); err != nil {
		return nil, err
	}
	scan.foreign = c
	return func() error {
		var from map[*restrictInfo]*restrictInfo
		if s.nrels > 1 && s.clauses != nil {
			c.search, from = s.joinClausesOf(parent, m)
			for own, ri := range from {
				back[own.leftKey], back[own.rightKey] = ri.leftKey, ri.rightKey
			}
		}
		if err := c.setForeignPathlist(); err != nil {
			return err
		}
		for _, p := range scan.Pathlist {
			keys := slices.Clone(p.Pathkeys)
			for i := range keys {
				if keys[i].Expr = back[keys[i].Expr]; keys[i].Expr == nil {
					keys = nil
					break
				}
			}
			p.Pathkeys = keys
			if p.fdwParam != nil {
				info := *p.fdwParam
				info.Clauses = slices.Clone(info.Clauses)
				for i := range info.Clauses {
					info.Clauses[i].ri = from[info.Clauses[i].ri]
				}
				p.fdwParam = &info
			}
		}
		return nil
	}, nil
}

// memberPathkeys is the order of a member's own plan in the terms of the
// query's (convert_subquery_pathkeys).
func (s *searchCtx) memberPathkeys(parent *RelOptInfo, member Node) []PathKey {
	var keys []PathKey
	for i, k := range memberOrdering(member, 0) {
		if i >= len(s.queryPathkeys) {
			break
		}
		want := s.queryPathkeys[i]
		have, ok1 := k.Expr.(*ColumnRef)
		c, ok2 := want.Expr.(*ColumnRef)
		if !ok1 || !ok2 || c.Index != parent.baseOffset+have.Index || want.SortAsc != k.SortAsc || want.NullsFirst != k.NullsFirst {
			break
		}
		keys = append(keys, want)
	}
	return keys
}

// createAppendMemberPlan puts the translation above the scan of a member. A
// column whose source the scan leaves out is left out too.
func createAppendMemberPlan(p *Path) (Node, outputLayout) {
	child, lay := createPlanNode(p.Children[0])
	at := lay.bindingIndex()
	out := child.Output()
	pr := &Project{pos: child.Pos(), Child: child}
	var have outputLayout
	for i, t := range p.member.targets {
		e, ok := replaceMemberColumns(t, func(c *ColumnRef) (Expr, bool) {
			j, ok := at[p.member.from+c.Index]
			if !ok || j >= len(out) {
				return nil, false
			}
			cp := *c
			cp.Index = j
			return &cp, true
		})
		if !ok {
			continue
		}
		pr.Targets = append(pr.Targets, e)
		pr.schema = append(pr.schema, p.member.schema[i])
		at := p.Rel.baseOffset + i
		if p.member.at != nil {
			at = p.member.at[i]
		}
		have = append(have, at)
	}
	return pr, have
}

// isForeignMember reports a member of an appendrel that is a foreign table.
func isForeignMember(m Node) bool {
	scan, _ := foreignLeafOf(memberScanRoot(m))
	return scan != nil
}

// flatAppendMembers lists the members of an appendrel, with those of an
// appendrel that is itself a member in its place (accumulate_append_subpath), and
// for each the number that wrapAppendRelMembers gives it.
func flatAppendMembers(so *SetOp) ([]Node, []int) {
	members, numbers, _, _ := appendMemberList(so, func(m Node) Node { return m })
	return members, numbers
}

// childMembers are the same members before their planning: a foreign table that is
// a member of UNION ALL has been planned as a query of its own.
func childMembers(so *SetOp) ([]Node, []int) {
	members, numbers, _, _ := appendMemberList(so, beforeForeignPlan)
	return members, numbers
}

func beforeForeignPlan(m Node) Node {
	switch x := m.(type) {
	case *Project:
		if c := beforeForeignPlan(x.Child); c != x.Child {
			cp := *x
			cp.Child = c
			return &cp
		}
	case *Filter:
		if scan, ok := x.Child.(*ForeignScan); ok && x.LeafLocal {
			if c := beforeForeignPlan(scan); c != Node(scan) {
				return c
			}
		}
	case *ForeignScan:
		c := x.ctx
		if !x.Planned || c == nil || c.Join != nil || c.Upper != nil || x.path != nil && x.path.RequiredOuter != 0 {
			break
		}
		if len(c.Restrict) > 0 {
			return &Filter{pos: x.pos, Child: c.Scan, Predicate: combineAnd(slices.Clone(c.Restrict)), LeafLocal: true}
		}
		return c.Scan
	}
	return m
}

// appendMemberList also has the pruning at run time of each member, nil for none,
// and the partitioned table to which it belongs.
func appendMemberList(so *SetOp, pulled func(Node) Node) (members []Node, numbers []int, prunes []*PartitionPrune, tables []*partitionedRel) {
	if !unionAllAppendLink(so) || len(unionAllMembers(so)) == 0 {
		return nil, nil, nil, nil
	}
	partitions := isInheritanceAppendRel(so) || len(so.PartitionwiseParents) == 1
	top := so
	var walk func(so *SetOp)
	side := func(n Node, number int, pulledUp bool) {
		if l, ok := n.(*SetOp); ok {
			walk(l)
			return
		}
		inner, over := memberAppendRel(n)
		if inner == nil || number != 0 || !pulledUp {
			if (pulledUp || partitions) && number == 0 {
				n = pulled(n)
			}
			members, numbers, prunes = append(members, n), append(numbers, number), append(prunes, nil)
			tables = append(tables, top.partitioned)
			return
		}
		below, _, belowPrunes, belowTables := appendMemberList(inner, pulled)
		tables = append(tables, belowTables...)
		for i, m := range below {
			members, numbers, prunes = append(members, over(m)), append(numbers, 0), append(prunes, belowPrunes[i])
		}
	}
	walk = func(so *SetOp) {
		side(so.Left, so.appendMemberLeft, so.pulledUp[0])
		side(so.Right, so.appendMemberRight, so.pulledUp[1])
	}
	walk(so)
	switch p := so.Prune; {
	case p == nil:
	case p.Members != nil:
		prunes = p.Members
	default:
		for i := range prunes {
			prunes[i] = p
		}
	}
	return members, numbers, prunes, tables
}

// memberAppendRel is the appendrel that a member of UNION ALL reads, and a
// function that puts the member's projections above another plan. nil means that
// it reads something else.
func memberAppendRel(member Node) (*SetOp, func(Node) Node) {
	var chain []*Project
	n := member
	for {
		p, ok := n.(*Project)
		if !ok {
			break
		}
		chain = append(chain, p)
		n = p.Child
	}
	so, ok := n.(*SetOp)
	if !ok || len(chain) == 0 || !unionAllAppendLink(so) || len(unionAllMembers(so)) == 0 ||
		!isInheritanceAppendRel(so) && !so.IsUnionAllAppendRel() && len(so.PartitionwiseParents) != 1 {
		return nil, nil
	}
	if _, numbers := flatAppendMembers(so); slices.ContainsFunc(numbers, func(n int) bool { return n != 0 }) {
		return nil, nil
	}
	return so, func(n Node) Node {
		for i := len(chain) - 1; i >= 0; i-- {
			p := *chain[i]
			p.Child = n
			if i == len(chain)-1 {
				p.Targets = refsWithNamesOf(p.Targets, n.Output())
			}
			n = &p
		}
		return n
	}
}

// refsWithNamesOf is targets above a member instead of its UNION ALL: the columns
// have the numbers of those, but the names that the member gives them. Later steps
// look for a column by its name if the two do not agree.
func refsWithNamesOf(targets []Expr, out Schema) []Expr {
	differ := func(c *ColumnRef) bool {
		return c.Index >= 0 && c.Index < len(out) && (c.Name != out[c.Index].Name || c.SourceTableIdx != out[c.Index].SourceTableIdx)
	}
	renamed := slices.Clone(targets)
	for i, t := range targets {
		if e, ok := cloneExprRefs(t, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
			c, isCol := x.(*ColumnRef)
			if !isCol || !differ(c) {
				return x
			}
			cp := *c
			cp.Name, cp.SourceTableIdx = out[c.Index].Name, out[c.Index].SourceTableIdx
			return &cp
		}}); ok {
			renamed[i] = e
		}
	}
	return renamed
}

// flattenAppendRels does the same for the finished Appends of UNION ALL.
func flattenAppendRels(root Node) {
	prunes := map[Node]*PartitionPrune{}
	forEachPlanNodeDeep(root, func(n Node) {
		so, ok := n.(*SetOp)
		if !ok || so.pulledUp == [2]bool{} || !unionAllAppendLink(so) {
			return
		}
		for i, side := range []*Node{&so.Left, &so.Right} {
			inner, over := memberAppendRel(*side)
			if inner == nil || !so.pulledUp[i] {
				continue
			}
			members, _, below, _ := appendMemberList(inner, func(m Node) Node { return m })
			for at, m := range members {
				members[at] = over(m)
				if below[at] != nil {
					prunes[members[at]] = below[at]
				}
			}
			flat := members[0]
			if i == 1 {
				flat = &SetOp{pos: so.pos, Left: so.Left, Right: flat, Op: so.Op, All: true, appendRel: so.appendRel, appendMemberLeft: so.appendMemberLeft}
				so.appendMemberLeft = 0
			}
			for _, m := range members[1 : len(members)-i] {
				flat = &SetOp{pos: so.pos, Left: flat, Right: m, Op: so.Op, All: true, appendRel: so.appendRel}
			}
			if i == 1 {
				so.Left, so.Right = flat, members[len(members)-1]
			} else {
				so.Left = flat
			}
		}
	})
	if len(prunes) == 0 {
		return
	}
	links := map[Node]bool{}
	forEachPlanNodeDeep(root, func(n Node) {
		so, ok := n.(*SetOp)
		if !ok || links[so] {
			return
		}
		members, inner := appendMembers(so, nil, nil)
		for _, l := range inner {
			links[l] = true
		}
		found := false
		own := make([]*PartitionPrune, len(members))
		for i, m := range members {
			own[i] = prunes[m]
			found = found || own[i] != nil
		}
		if found {
			so.Prune = &PartitionPrune{Members: own}
		}
	})
}

// labelUnionAll gives the links of a new Append or Merge Append what those of the
// UNION ALL had for EXPLAIN.
func labelUnionAll(root Node, from *SetOp, numbers []int) {
	for at := len(numbers) - 1; at > 0; at-- {
		so, ok := root.(*SetOp)
		if !ok {
			return
		}
		so.appendRel, so.appendMemberRight = from.appendRel, numbers[at]
		if at == 1 {
			so.appendMemberLeft = numbers[0]
		}
		root = so.Left
	}
}

// addOrderedMemberPaths is create_ordered_paths over a UNION ALL that is the
// query itself (flatten_simple_union_all): the appendrel's paths that come in the
// order of the ORDER BY, or in a part of it.
func addOrderedMemberPaths(ordered *RelOptInfo, input Node, keys []PathKey, cp costParams, cat catalog.Catalog, tupleFraction, limitTuples float64) {
	so, ok := input.(*SetOp)
	if !ok || cat == nil || !hasPulledUp(so) {
		return
	}
	rel := newRelOptInfo(1, ordered.Rows, ordered.Width)
	rel.NCols, rel.AvgVarBytes, rel.baseLeaf = len(so.Output()), ordered.AvgVarBytes, so
	rel.ConsiderStartup = tupleFraction > 0
	s := &searchCtx{nrels: 1, cp: cp, cat: cat, queryPathkeys: keys, tupleFraction: tupleFraction,
		relInfos: []baseRelInfo{{appendrel: true}}, joinrels: [][]*RelOptInfo{nil, {rel}}}
	s.addAppendRelChildPaths(cat)
	for _, p := range rel.Pathlist {
		contained, common := pathkeysCountContainedIn(p.Pathkeys, keys)
		switch {
		case contained:
			addPath(ordered, p, upperOrderedMergeAppendProducer)
		case common > 0 && cp.enableIncrementalSort:
			addPath(ordered, incrementalSortPathOver(ordered, p, input, keys, common, cp, limitTuples), upperOrderedMergeAppendProducer)
		}
	}
}

func hasPulledUp(so *SetOp) bool {
	if so.pulledUp != [2]bool{} {
		return true
	}
	for _, side := range []Node{so.Left, so.Right} {
		if l, ok := side.(*SetOp); ok && unionAllAppendLink(l) && hasPulledUp(l) {
			return true
		}
	}
	return false
}
