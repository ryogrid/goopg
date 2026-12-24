package optimizer

import (
	"slices"
	"strings"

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
			if strings.EqualFold(r.alias, name) {
				bodies[len(slots)] = r.body
			}
		}
		slots = append(slots, foreignRTSlot{strings.ToLower(name), t.n})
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
	if depth > 0 {
		t.pulled = nil
	}
	var out []foreignRTSlot
	for i, slot := range slots {
		if body := bodies[i]; body != nil && depth < 16 {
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

// numberForeignLeaves sets RTIndex of the leaves, which are in FROM order. It
// returns the length of the range table and what is in it of the subqueries.
func numberForeignLeaves(leaves []*ForeignScan, s *parser.SelectStmt, pulled []*pulledDerivedRel) (int, []foreignRTBody) {
	t := &foreignRTable{pulled: pulled}
	slots := t.query(s, 0)
	used := map[int]bool{}
	from := 0
	for _, l := range leaves {
		name := strings.ToLower(l.Alias)
		if name == "" {
			name = strings.ToLower(l.Table.Name)
		}
		l.RTIndex = 0
		for i := from; i < len(slots); i++ {
			if slots[i].name == name {
				l.RTIndex, from = slots[i].index, i+1
				break
			}
		}
		if l.RTIndex == 0 || used[l.RTIndex] {
			t.n++
			l.RTIndex = t.n
		}
		used[l.RTIndex] = true
	}
	for _, l := range leaves {
		l.rtableLen = t.n
	}
	return t.n, t.kept
}

// numberPulledSublinks appends the range tables of sublinks that became joins.
func numberPulledSublinks(from Node, pu *jtPullup) {
	if pu == nil {
		return
	}
	n := 0
	outer := unannotatedForeign(from)
	for _, l := range outer {
		n = max(n, l.rtableLen)
	}
	var all []*ForeignScan
	var add func(b *jtPulledBody)
	add = func(b *jtPulledBody) {
		if _, isIn := b.expr.(*InExpr); isIn {
			n++ // the subquery itself
		}
		top := n
		for _, leaf := range b.leafScans {
			scans := unannotatedForeign(leaf) // several below an appendrel
			for _, fs := range scans {
				fs.RTIndex += n
				top = max(top, n+fs.rtableLen)
			}
			all = append(all, scans...)
			if len(scans) == 0 {
				top++
			}
		}
		n = top
	}
	for _, b := range pu.bodies {
		add(b)
	}
	for _, l := range append(all, outer...) {
		l.rtableLen = n
	}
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
