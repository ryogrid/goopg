package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// Indexes with expression keys, as the producers of index paths see them
// (docs/design/postgres-fdw/17-expression-indexes.md, section 3).

// exprKeyView shows an index whose keys are expressions as one with columns:
// the table has a column for each such key, and the conditions refer to it.
// A path built over the view gets the names of the catalog back by leave.
type exprKeyView struct {
	index     *catalog.Index
	table     *catalog.Table
	conjuncts []Expr

	of     *catalog.Index
	source map[Expr]Expr // the conjunct that one of conjuncts was made of
}

// isExprKeyColumn reports whether name is a column that only a view has.
func isExprKeyColumn(name string) bool { return strings.HasPrefix(name, "\x00expr:") }

// hasExprKeyColumn reports whether idx is the index of a view.
func hasExprKeyColumn(idx *catalog.Index) bool {
	for _, name := range idx.Columns {
		if isExprKeyColumn(name) {
			return true
		}
	}
	return false
}

// indexHasNullEntries is catalog.IndexHasNullKeyedEntries, which holds for the index
// of every view.
func indexHasNullEntries(idx *catalog.Index) bool {
	return catalog.IndexHasNullKeyedEntries(idx) || idx != nil && hasExprKeyColumn(idx)
}

// newExprKeyView is the view of an index of the table that leaf scans, or nil when
// no operand of a conjunct is one of its keys.
//
// Only an index with entries for NULL qualifies. One in the old format, which an
// operator class or a collation makes necessary, has them neither for NULL nor in
// the order that the expression's type has.
func newExprKeyView(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, leaf Node, conjuncts []Expr) *exprKeyView {
	keys := scanExprKeys(belowFilters(leaf))
	if len(keys) == 0 || !catalog.IndexHasNullKeyedEntries(idx) {
		return nil
	}
	own := make([]bool, len(keys))
	view := *idx
	view.Columns = append([]string(nil), idx.Columns...)
	for i, name := range idx.Columns {
		if name != "" {
			continue
		}
		id, ok := indexExprID(cat, idx, i, tbl)
		k := exprKeyByID(keys, id)
		if !ok || k < 0 {
			return nil
		}
		own[k], view.Columns[i] = true, keys[k].name
	}
	v := &exprKeyView{index: &view, table: exprKeyTable(tbl, keys), of: idx, source: map[Expr]Expr{}}
	matched := false
	for _, c := range conjuncts {
		seen, found := replaceExprKeys(c, keys, len(tbl.Columns), func(k int) bool { return own[k] })
		matched = matched || found
		v.conjuncts = append(v.conjuncts, seen)
		v.source[seen] = c
	}
	// The predicate is proven by the conditions as they are written.
	if !matched || !partialIndexUsable(cat, tbl, idx, conjuncts) {
		return nil
	}
	return v
}

// written is the conjuncts as the statement has them.
func (v *exprKeyView) written() []Expr {
	out := make([]Expr, len(v.conjuncts))
	for i, c := range v.conjuncts {
		out[i] = v.source[c]
	}
	return out
}

// leave gives the clauses of a path the conjuncts that they came from.
func (v *exprKeyView) leave(clauses []indexPathClause) []indexPathClause {
	out := append([]indexPathClause(nil), clauses...)
	for i := range out {
		c := &out[i]
		if c.local != nil {
			c.local = v.source[c.local]
		}
		c.saopColQuals = append([]saopColQual(nil), c.saopColQuals...)
		for j := range c.saopColQuals {
			if q := &c.saopColQuals[j]; q.local != nil {
				q.local = v.source[q.local]
			}
		}
	}
	return out
}

// boundExprKey reports whether a condition of the scan is on an expression key.
func boundExprKey(ix *IndexScan) bool {
	n := max(len(ix.Keys)+ix.SkipPrefix, len(ix.RangePrefix))
	if ix.Key != nil {
		n = max(n, 1)
	}
	if len(ix.SAOPKeys) > 0 || ix.LeadingNullTest != IndexNullTestNone {
		n++
	}
	n += len(ix.SAOPTail)
	if ix.LowKey != nil || ix.HighKey != nil {
		n++
	}
	if ix.TrailingSAOP != nil {
		n = max(n, 2)
	}
	return slices.Contains(ix.Index.Columns[:min(n, len(ix.Index.Columns))], "")
}

func belowFilters(leaf Node) Node {
	for {
		f, ok := leaf.(*Filter)
		if !ok || f.Child == nil {
			return leaf
		}
		leaf = f.Child
	}
}

// exprKeyTable is tbl with one column more for each key. System columns that a plan
// reads as columns have the places between.
func exprKeyTable(tbl *catalog.Table, keys []exprKey) *catalog.Table {
	first := exprKeyPosition(len(tbl.Columns))
	t := *tbl
	t.Columns = make([]catalog.Column, first, first+len(keys))
	copy(t.Columns, tbl.Columns)
	stats := make([]catalog.ColumnStats, first, first+len(keys))
	if tbl.Stats != nil {
		copy(stats, tbl.Stats.Columns)
	}
	for _, k := range keys {
		t.Columns = append(t.Columns, catalog.Column{Name: k.name, Type: k.typ, Ordinal: -1})
		if k.stats != nil {
			stats = append(stats, *k.stats)
		} else {
			stats = append(stats, catalog.ColumnStats{})
		}
	}
	if tbl.Stats != nil {
		s := *tbl.Stats
		s.Columns = stats
		t.Stats = &s
	}
	return &t
}

// exprKeyPosition is the number of the first key after the columns of a relation
// with n columns.
func exprKeyPosition(n int) int { return n + 8 }

// replaceExprKeys puts a reference to the column of exprKeyTable in the place of
// each part of e that is a key and that take accepts. e is over a relation with n
// columns; it is returned itself when it has none.
func replaceExprKeys(e Expr, keys []exprKey, n int, take func(int) bool) (Expr, bool) {
	if _, isCol := e.(*ColumnRef); isCol {
		return e, false
	}
	if id, ok := exprIdentityKey(withoutRelabel(e), scopeVeto); ok {
		if k := exprKeyByID(keys, id); k >= 0 && take(k) {
			return &ColumnRef{pos: e.Pos(), Index: exprKeyPosition(n) + k, Name: keys[k].name, Type: keys[k].typ, SourceTableIdx: 1}, true
		}
	}
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], e)
	if !ok || len(slots) == 0 {
		return e, false
	}
	parts, found := make([]Expr, len(slots)), false
	for i, s := range slots {
		if s.kind != slotSameScope || *s.expr == nil {
			continue
		}
		part, changed := replaceExprKeys(*s.expr, keys, n, take)
		if changed {
			parts[i], found = part, true
		}
	}
	if !found {
		return e, false
	}
	out, ok := shallowCloneExpr(e)
	if !ok {
		return e, false
	}
	slots, _ = exprChildSlots(buf[:0], out)
	for i, part := range parts {
		if part != nil {
			*slots[i].expr = part
		}
	}
	return out, true
}

func exprKeyByID(keys []exprKey, id string) int {
	for i := range keys {
		if keys[i].id == id {
			return i
		}
	}
	return -1
}

// probeIndex is an index of the catalog, and the same as the producers of
// parameterized paths see it: with the names of exprKeyTable for its expressions.
type probeIndex struct{ seen, of *catalog.Index }

// probeIndexes lists the indexes of tbl, which leaf scans, for clauses that name
// expression keys as columns (indexableJoinClausesFor), and tbl with these columns.
func probeIndexes(cat catalog.Catalog, tbl *catalog.Table, leaf Node, bound []paramIndexClause) (*catalog.Table, []probeIndex) {
	idxs := plannerIndexes(cat, tbl)
	out := make([]probeIndex, len(idxs))
	for i, idx := range idxs {
		out[i] = probeIndex{idx, idx}
	}
	if !slices.ContainsFunc(bound, func(c paramIndexClause) bool { return isExprKeyColumn(c.innerCol) }) {
		return tbl, out
	}
	keys := scanExprKeys(belowFilters(leaf))
	for i, idx := range idxs {
		// As in newExprKeyView.
		if !slices.Contains(idx.Columns, "") || !catalog.IndexHasNullKeyedEntries(idx) {
			continue
		}
		seen := *idx
		seen.Columns = exprKeyNames(cat, idx, tbl, keys)
		out[i].seen = &seen
	}
	return exprKeyTable(tbl, keys), out
}

// exprKeyNames is the columns of idx with the names of its expressions.
func exprKeyNames(cat catalog.Catalog, idx *catalog.Index, tbl *catalog.Table, keys []exprKey) []string {
	names := slices.Clone(idx.Columns)
	for i, name := range names {
		if name != "" {
			continue
		}
		id, _ := indexExprID(cat, idx, i, tbl)
		if k := exprKeyByID(keys, id); k >= 0 {
			names[i] = keys[k].name
		}
	}
	return names
}

// leafExprKeyOf finds the key of an index of the relation that leaf scans which an
// operand of a clause over the relation is.
func leafExprKeyOf(leaf Node) func(Expr) *exprKey {
	scan := belowFilters(leaf)
	keys := scanExprKeys(scan)
	if len(keys) == 0 {
		return nil
	}
	return func(e Expr) *exprKey {
		return findExprKey(keys, withoutRelabel(BelowComparedCast(e)), scanTable(scan), func(cr *ColumnRef) string { return cr.Name })
	}
}

// nameExprKeys notes in the clauses of idx, an index of probeIndexes, the
// expressions that they compare.
func nameExprKeys(clauses []indexPathClause, idx *catalog.Index, leaf Node) {
	for i := range clauses {
		name := idx.Columns[clauses[i].indexCol]
		if !isExprKeyColumn(name) {
			continue
		}
		for _, k := range scanExprKeys(belowFilters(leaf)) {
			if k.name == name {
				clauses[i].exprKey = k.expr
			}
		}
	}
}

// overScanOutput is e, over the columns of a table, over the output of its scan.
func overScanOutput(e Expr, out Schema) Expr {
	own, ok := CloneExprReplacingColumnRefs(e, func(cr *ColumnRef) Expr {
		c := *cr
		c.Index = outputNamed(out, cr.Name)
		if c.Index < 0 {
			panic("createPlan: column " + cr.Name + " of an index expression is not in the scan")
		}
		return &c
	})
	if !ok {
		panic("createPlan: index expression cannot be copied")
	}
	return own
}
