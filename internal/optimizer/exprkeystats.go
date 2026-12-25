package optimizer

import (
	"math/bits"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// Expressions that are keys of an index are variables with statistics to
// examine_variable (docs/design/postgres-fdw/17-expression-indexes.md, section 4).

// exprKey is an expression that is a key of an index of a relation.
type exprKey struct {
	id     string // exprIdentityKey over the relation's own columns
	name   string
	typ    catalog.Type
	stats  *catalog.ColumnStats // of a non-partial index, nil without ANALYZE
	unique bool                 // the only key of a unique index
}

// exprKeysOf returns the keys of tbl's indexes that are expressions, one for each
// different expression. A scan of tbl carries them, as it does UniqueKeys.
func exprKeysOf(cat catalog.Catalog, tbl *catalog.Table) []exprKey {
	if cat == nil || tbl == nil {
		return nil
	}
	var keys []exprKey
	for _, idx := range plannerIndexes(cat, tbl) {
		// "We only consider stats for non-partial indexes, since partial
		// indexes probably don't reflect whole-relation statistics."
		if idx == nil || idx.HasPredicate {
			continue
		}
		for i, expr := range idx.ColExprs {
			if expr == nil || i >= len(idx.Columns) || idx.Columns[i] != "" {
				continue
			}
			e := resolveIndexExpr(cat, idx, i, tbl)
			id, ok := exprIdentityKey(withoutRelabel(e), scopeVeto)
			t, typed := ExprResultType(e)
			if e == nil || !ok || !typed {
				continue
			}
			at := slices.IndexFunc(keys, func(k exprKey) bool { return k.id == id })
			if at < 0 {
				at = len(keys)
				keys = append(keys, exprKey{id: id, name: indexExprColumnKey(idx, i), typ: t})
			}
			k := &keys[at]
			k.unique = k.unique || idx.Unique && len(idx.Columns) == 1
			if rel := idx.KeyRelation; k.stats == nil && rel != nil && i < len(rel.Stats.Columns) && rel.Stats.Columns[i].Collected() {
				k.stats = &rel.Stats.Columns[i]
			}
		}
	}
	return keys
}

// resolveIndexExpr is the expression in key column i of idx over the columns of
// tbl, or nil. The functions in it are not the query's (noteRoutine).
func resolveIndexExpr(cat catalog.Catalog, idx *catalog.Index, i int, tbl *catalog.Table) Expr {
	if st := planStateOf(cat); st != nil {
		uses, unsafe := st.uses, st.parallelUnsafe
		st.uses = nil
		defer func() { st.uses, st.parallelUnsafe = uses, unsafe }()
	}
	e, err := ResolveIndexPredicate(cat, *idx.ColExprs[i], tbl)
	if err != nil {
		return nil
	}
	return e
}

// scanExprKeys is the keys that a scan carries.
func scanExprKeys(n Node) []exprKey {
	switch x := n.(type) {
	case *SeqScan:
		return x.exprKeys
	case *IndexScan:
		return x.exprKeys
	case *BitmapHeapScan:
		return x.exprKeys
	}
	return nil
}

// exprKeyPosition is the number of the first key after the columns of a relation
// with n columns. System columns that a plan reads as columns come in between.
func exprKeyPosition(n int) int { return n + 8 }

// bindExprKeys prepares a clause over a scan for an estimate: what equals a key
// becomes a column, and the scan returned for child has that column, with its
// statistics. Of two keys, one inside the other, the inner one is found.
//
// Both are for the estimate only and must not get into a plan.
func bindExprKeys(e Expr, child Node) (Expr, Node) {
	leaf := child
	for {
		f, ok := leaf.(*Filter)
		if !ok || f.Child == nil {
			break
		}
		leaf = f.Child
	}
	keys := scanExprKeys(leaf)
	if len(keys) == 0 {
		return e, child
	}
	tbl := scanTable(leaf)
	first, found := exprKeyPosition(len(tbl.Columns)), false
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		if _, isOp := n.(*BinaryOp); isOp && exprType(n).Name == "bool" {
			return n // it has an estimator of its own
		}
		if _, isCol := n.(*ColumnRef); isCol {
			return n
		}
		id, ok := exprIdentityKey(withoutRelabel(n), scopeVeto)
		if !ok {
			return n
		}
		for i, k := range keys {
			if k.id == id {
				found = true
				return &ColumnRef{pos: n.Pos(), Index: first + i, Name: k.name, Type: k.typ, SourceTableIdx: 1}
			}
		}
		return n
	}})
	if !ok || !found {
		return e, child
	}
	view := *tbl
	view.Columns = make([]catalog.Column, first, first+len(keys))
	copy(view.Columns, tbl.Columns)
	scan := &SeqScan{Table: &view}
	switch x := leaf.(type) {
	case *SeqScan:
		scan.UniqueKeys, scan.EstRelRows = slices.Clone(x.UniqueKeys), x.EstRelRows
	case *IndexScan:
		scan.UniqueKeys = slices.Clone(x.UniqueKeys)
	}
	stats := make([]catalog.ColumnStats, first, first+len(keys))
	if tbl.Stats != nil {
		copy(stats, tbl.Stats.Columns)
	}
	for _, k := range keys {
		view.Columns = append(view.Columns, catalog.Column{Name: k.name, Type: k.typ, Ordinal: -1})
		if k.unique {
			scan.UniqueKeys = append(scan.UniqueKeys, []string{k.name})
		}
		if k.stats != nil {
			stats = append(stats, *k.stats)
		} else {
			stats = append(stats, catalog.ColumnStats{})
		}
	}
	if tbl.Stats != nil {
		st := *tbl.Stats
		st.Columns = stats
		view.Stats = &st
	}
	return out, scan
}

// exprKeyVariable finds the key that e over the rows of child is, and the
// relation of the index.
func exprKeyVariable(e Expr, child Node) (baseColumnRef, *exprKey, bool) {
	e = withoutRelabel(e)
	if _, isCol := e.(*ColumnRef); isCol {
		return baseColumnRef{}, nil, false
	}
	vars, ok := groupVarsOfExpr(e)
	if !ok || len(vars) == 0 {
		return baseColumnRef{}, nil, false
	}
	var rel baseColumnRef
	names := map[int]string{}
	for i, v := range vars {
		ref, ok := resolveBaseColumn(v.Index, child)
		if !ok || i > 0 && ref.scan != rel.scan || len(scanExprKeys(ref.scan)) == 0 {
			return baseColumnRef{}, nil, false
		}
		rel, names[v.Index] = ref, ref.col
	}
	k := findExprKey(scanExprKeys(rel.scan), e, rel.table, func(cr *ColumnRef) string { return names[cr.Index] })
	return rel, k, k != nil
}

// findExprKey finds e among the keys of tbl; name says which column of tbl a
// reference in e is.
func findExprKey(keys []exprKey, e Expr, tbl *catalog.Table, name func(*ColumnRef) string) *exprKey {
	own, ok := CloneExprReplacingColumnRefs(e, func(cr *ColumnRef) Expr {
		n := name(cr)
		return &ColumnRef{Index: slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == n })}
	})
	if !ok {
		return nil
	}
	id, ok := exprIdentityKey(own, scopeVeto)
	if !ok {
		return nil
	}
	for i := range keys {
		if keys[i].id == id {
			return &keys[i]
		}
	}
	return nil
}

// joinExprKey finds the key that an operand of a join clause is, and the number of
// its relation. Above an outer join it is still that key
// (remove_nulling_relids in examine_variable).
func (s *searchCtx) joinExprKey(e Expr, relids RelSet) (int, *exprKey) {
	e = withoutRelabel(BelowComparedCast(e))
	if len(s.itemSpans) > 0 {
		if own, ok := relidsOfExpr(e, s.itemSpans); ok {
			relids = own
		}
	}
	if relids == 0 || relids&(relids-1) != 0 {
		return 0, nil
	}
	i := bits.TrailingZeros32(uint32(relids))
	rels := s.levelRels(1)
	if i >= len(rels) || rels[i] == nil || i >= len(s.relInfos) {
		return 0, nil
	}
	leaf := rels[i].baseLeaf
	for {
		f, ok := leaf.(*Filter)
		if !ok {
			break
		}
		leaf = f.Child
	}
	keys := scanExprKeys(leaf)
	if len(keys) == 0 {
		return 0, nil
	}
	return i, findExprKey(keys, e, scanTable(leaf), func(cr *ColumnRef) string { return cr.Name })
}
