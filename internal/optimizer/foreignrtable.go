package optimizer

import (
	"cmp"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// foreignRTable gives the foreign scans of a query the range-table indexes they
// have in PostgreSQL, where joins and subqueries take an entry too. Remote
// queries show them, in names like r1. All that matters otherwise is that no
// two are the same.
type foreignRTable struct {
	pulled []*pulledDerivedRel
	slots  []foreignRTSlot
	n      int
	kept   []foreignRTBody
	// views is the number of views that the target of the statement goes through.
	// rewriteTargetView adds an entry for what is below each, after FROM; target is
	// the last of them.
	views, target int
	// taken are the bodies that were numbered: a table in one can have its name.
	taken map[*parser.SelectStmt]bool
}

type foreignRTSlot struct {
	name  string
	index int
}

// foreignRTBody says that the entries first to last are from a subquery of FROM
// that was not pulled up here. PostgreSQL would do that if it is simple.
type foreignRTBody struct{ first, last int }

// list numbers the relations of a FROM list, and returns the bodies of its
// subqueries, whose entries come later, by the slot where their relations are.
func (t *foreignRTable) list(items []parser.FromExpr) (slots []foreignRTSlot, bodies map[int]*parser.SelectStmt) {
	bodies = map[int]*parser.SelectStmt{}
	add := func(rv parser.RangeVar) {
		if rv.Subquery != nil && rv.GroupedJoinUnaliased {
			inner, b := t.list(rv.Subquery.FromExprs)
			for i, body := range b {
				bodies[len(slots)+i] = body
			}
			slots = append(slots, inner...)
			return
		}
		t.n++
		name := rv.Alias
		if name == "" {
			name = rv.Name
		}
		if rv.Subquery != nil {
			bodies[len(slots)] = rv.Subquery
		}
		for _, r := range t.pulled {
			if r.alias == name && !t.taken[r.body] {
				bodies[len(slots)] = r.body
			}
		}
		slots = append(slots, foreignRTSlot{name, t.n})
	}
	for _, fe := range items {
		add(fe.Base)
		for _, j := range fe.Joins {
			add(j.Right)
			t.n++
		}
	}
	return slots, bodies
}

// query numbers a statement and the subqueries pulled up into it.
func (t *foreignRTable) query(s *parser.SelectStmt, depth int) []foreignRTSlot {
	slots, bodies := t.list(s.FromExprs)
	if len(s.FromExprs) == 0 {
		for _, rv := range s.From {
			more, b := t.list([]parser.FromExpr{{Base: rv}})
			if b[0] != nil {
				bodies[len(slots)] = b[0]
			}
			slots = append(slots, more...)
		}
	}
	pulled := t.pulled
	if depth == 0 && t.views > 0 {
		t.n += t.views
		t.target = t.n
	}
	if depth > 0 {
		t.pulled = nil
	}
	var out []foreignRTSlot
	for i, slot := range slots {
		if body := bodies[i]; body != nil && depth < 16 {
			if t.taken == nil {
				t.taken = map[*parser.SelectStmt]bool{}
			}
			t.taken[body] = true
			first := t.n + 1
			out = append(out, t.query(body, depth+1)...)
			if depth == 0 && !slices.ContainsFunc(pulled, func(r *pulledDerivedRel) bool { return r.body == body }) {
				t.kept = append(t.kept, foreignRTBody{first, t.n})
			}
		} else {
			out = append(out, slot)
		}
	}
	return out
}

// relPlace is the range-table index of a relation in its query level, whose range
// table has the length n without the entries of members.
type relPlace struct{ index, n int }

// fromRel is a relation of FROM as it was planned.
type fromRel struct {
	rtid int32
	name string
}

// relationsOf lists the relations of a FROM tree that are of its own level.
func relationsOf(from Node, scope *rtableScope) (rels []fromRel) {
	seen, seenRel := map[Node]bool{}, map[int32]bool{}
	if scope != nil {
		for _, n := range scope.derivedSubtrees {
			seen[n] = n != from
		}
	}
	add := func(rtid int32, name string, tbl *catalog.Table) {
		if rtid = scope.markedRel(rtid); rtid == 0 || seenRel[rtid] {
			return
		}
		if seenRel[rtid] = true; name == "" && tbl != nil {
			name = tbl.Name
		}
		rels = append(rels, fromRel{rtid, name})
	}
	var walk func(Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		switch x := n.(type) {
		case *ForeignScan:
			add(x.RTID, x.Alias, x.Table)
			return
		case *SeqScan:
			add(x.RTID, x.Alias, x.Table)
			return
		case *SetOp:
			add(x.RTID, x.AppendRelName, nil)
		case *CTEScan:
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(from)
	return rels
}

// numberRelations gives the relations of a query level their range-table
// indexes, and sets RTIndex of own, its foreign scans, which are in FROM order. It
// returns the length of the range table and what is in it of the subqueries.
func numberRelations(from Node, own []*ForeignScan, s *parser.SelectStmt, pulled []*pulledDerivedRel, scope *rtableScope, cat catalog.Catalog) (n int, kept []foreignRTBody, _ []fromRel) {
	t := &foreignRTable{pulled: pulled}
	ch := changeOf(cat, s)
	if ch != nil {
		t.views = ch.views
	}
	if scope != nil && scope.insertSelect == s && pullsUpInsertSelect(s, cat) {
		t.n = 2 // the target and the subquery
	}
	slots := t.query(s, 0)
	if len(s.GroupBy) > 0 {
		t.n++ // addRangeTableEntryForGroup
	}
	place, used := map[int32]int{}, map[int]bool{}
	next := 0
	put := func(rtid int32, name string) {
		index := 0
		for i := next; i < len(slots); i++ {
			if slots[i].name == name {
				index, next = slots[i].index, i+1
				break
			}
		}
		if index == 0 || used[index] {
			t.n++
			index = t.n
		}
		place[rtid], used[index] = index, true
	}
	rels := relationsOf(from, scope)
	for _, r := range rels {
		put(r.rtid, r.name)
	}
	for _, l := range own {
		rel := scope.markedRel(l.RTID)
		if place[rel] == 0 {
			put(rel, cmp.Or(l.Alias, l.Table.Name))
		}
		if l.target && t.target > 0 {
			place[rel], ch.target.RTIndex = t.target, t.target
		}
		l.relIndex = place[rel]
	}
	if scope != nil {
		if scope.rel == nil {
			scope.rel = map[int32]relPlace{}
		}
		for rtid, index := range place {
			scope.rel[rtid] = relPlace{index, t.n}
		}
	}
	return numberMembers(rels, own, t.n, scope), t.kept, rels
}

// foreignScansOf lists the unplanned foreign scans of rels and their members below nodes.
func foreignScansOf(rels []fromRel, scope *rtableScope, nodes ...Node) (own []*ForeignScan) {
	for _, n := range nodes {
		for _, l := range unannotatedForeign(n) {
			rtid := scope.markedRel(l.RTID)
			if slices.ContainsFunc(rels, func(r fromRel) bool { return r.rtid == rtid }) {
				own = append(own, l)
			}
		}
	}
	return own
}

// numberMembers sets the final RTIndex of scans. The members of a relation come
// after all entries of the query, n, in the order of their relations
// (add_other_rels_to_query). It returns the length of the range table.
func numberMembers(rels []fromRel, scans []*ForeignScan, n int, scope *rtableScope) int {
	member := map[int32]int{}
	if scope != nil {
		rels = slices.Clone(rels)
		slices.SortStableFunc(rels, func(a, b fromRel) int { return scope.rel[a.rtid].index - scope.rel[b.rtid].index })
		for _, r := range rels {
			for _, e := range scope.expansion[r.rtid] {
				if e.of != nil && e.of.live != nil && !e.of.live[e.table] {
					continue
				}
				if n++; e.rtid != 0 {
					member[e.rtid] = n
				}
			}
		}
	}
	for _, l := range scans {
		if l.RTIndex = member[l.RTID]; l.RTIndex == 0 {
			l.RTIndex = l.relIndex
		}
		l.rtableLen = n
	}
	return n
}

// renumberMembers numbers the members in scans again when some were pruned:
// PostgreSQL prunes before it makes their entries.
func (ctx *resolveContext) renumberMembers(scans []Node) {
	scope := rtableScopeFrom(ctx)
	if scope == nil || len(ctx.foreignRels) == 0 {
		return
	}
	n := 0
	for _, r := range ctx.foreignRels {
		n = max(n, scope.rel[r.rtid].n)
	}
	own := foreignScansOf(ctx.foreignRels, scope, scans...)
	ctx.foreignRTLen = numberMembers(ctx.foreignRels, own, n, scope)
}

// pullsUpInsertSelect reports whether pull_up_subqueries makes the SELECT of an
// INSERT part of it, so that its relations come after the INSERT's own entries.
func pullsUpInsertSelect(s *parser.SelectStmt, cat catalog.Catalog) bool {
	if len(s.OrderBy) > 0 || s.Limit != nil || s.Offset != nil || s.WithTies || s.With != nil || len(s.Locking) > 0 ||
		s.SetOp != nil || s.SetOpOperand != nil ||
		len(s.GroupBy) > 0 || s.GroupingSets != nil || s.Having != nil || s.Distinct || len(s.DistinctOn) > 0 {
		return false
	}
	return !slices.ContainsFunc(s.Targets, func(t parser.ResTarget) bool {
		return parserExprHasNode(reflect.ValueOf(t.Expr), 0, func(x any) bool {
			fc, ok := x.(*parser.FuncCall)
			return ok && !pullupSafeTargetCall(fc, cat)
		})
	})
}

// numberPulledSublinks appends the range tables of sublinks that became joins,
// which come before the members of all relations.
func numberPulledSublinks(from Node, s *parser.SelectStmt, ctx *resolveContext) {
	pu, scope, st := ctx.jtPullup, rtableScopeFrom(ctx), planStateOf(ctx.cat)
	if pu == nil || scope == nil || st == nil || !st.foreignLeaves {
		return
	}
	rels := relationsOf(from, scope)
	if len(rels) > 0 && scope.rel[rels[0].rtid].index == 0 {
		// The first foreign table of the statement is in a sublink.
		annotateForeignLeaves(from, s, ctx, ctx.cat)
	}
	scans := foreignScansOf(rels, scope, from)
	n := 0
	for _, r := range rels {
		n = max(n, scope.rel[r.rtid].n)
	}
	for _, b := range pu.bodies {
		if _, isIn := b.expr.(*InExpr); isIn {
			n++ // the subquery itself
		}
		top := n
		for _, leaf := range b.leafScans {
			own := relationsOf(leaf, scope)
			for _, r := range own {
				p := scope.rel[r.rtid]
				top = max(top, n+p.n)
				scope.rel[r.rtid] = relPlace{n + p.index, n + p.n}
			}
			if len(own) == 0 {
				top++
			}
			rels = append(rels, own...)
			for _, fs := range foreignScansOf(own, scope, leaf) {
				fs.relIndex += n
				scans = append(scans, fs)
			}
		}
		n = top
	}
	for _, r := range rels {
		p := scope.rel[r.rtid]
		scope.rel[r.rtid] = relPlace{p.index, n}
	}
	ctx.foreignRTLen, ctx.foreignRels = numberMembers(rels, scans, n, scope), rels
}

// unannotatedForeign lists the unplanned foreign scans of a FROM tree.
func unannotatedForeign(from Node) []*ForeignScan {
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
			if !x.Planned {
				leaves = append(leaves, x)
			}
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

// foreignJoinRTIDs are the relations a foreign join stands for.
func foreignJoinRTIDs(n Node) (ids []int32) {
	if fs, ok := n.(*ForeignScan); ok {
		for _, r := range fs.Rels {
			if r.RTID != 0 {
				ids = append(ids, r.RTID)
			}
		}
	}
	return ids
}
