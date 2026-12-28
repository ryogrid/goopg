package optimizer

import (
	"math/bits"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Expressions that are keys of an index are variables with statistics to
// examine_variable (docs/design/postgres-fdw/17-expression-indexes.md, section 4).

// exprKey is an expression that is a key of an index of a relation.
type exprKey struct {
	id     string // exprIdentityKey over the relation's own columns
	expr   Expr   // over the relation's own columns; not to be changed
	name   string
	typ    catalog.Type
	stats  *catalog.ColumnStats // of a non-partial index, nil without ANALYZE
	unique bool                 // the only key of a unique, non-partial index
}

// known reports whether anything about the values of the key is known.
func (k *exprKey) known() bool { return k.stats != nil || k.unique }

// exprKeysOf returns the keys of tbl's indexes that are expressions, one for each
// different expression. A scan of tbl carries them, as it does UniqueKeys.
func exprKeysOf(cat catalog.Catalog, tbl *catalog.Table) []exprKey {
	if cat == nil || tbl == nil {
		return nil
	}
	var keys []exprKey
	for _, idx := range plannerIndexes(cat, tbl) {
		if idx == nil {
			continue
		}
		for i, expr := range idx.ColExprs {
			if expr == nil || i >= len(idx.Columns) || idx.Columns[i] != "" {
				continue
			}
			e := resolveIndexExpr(cat, idx, i, tbl)
			id, ok := exprKeyID(e)
			t, typed := ExprResultType(e)
			if e == nil || !ok || !typed {
				continue
			}
			at := exprKeyByID(keys, id)
			if at < 0 {
				at = len(keys)
				keys = append(keys, exprKey{id: id, expr: withoutRelabel(e), name: indexExprColumnKey(idx, i), typ: t})
			}
			// "We only consider stats for non-partial indexes, since partial
			// indexes probably don't reflect whole-relation statistics."
			if idx.HasPredicate {
				continue
			}
			k := &keys[at]
			k.unique = k.unique || idx.Unique && len(idx.Columns) == 1
			if k.stats == nil {
				k.stats = indexExprStats(idx, i)
			}
		}
	}
	return keys
}

// resolveIndexExpr is the expression in key column i of idx over the columns of
// tbl, or nil.
func resolveIndexExpr(cat catalog.Catalog, idx *catalog.Index, i int, tbl *catalog.Table) Expr {
	return resolveStoredExpr(cat, *idx.ColExprs[i], tbl)
}

// InlinedIndexExpr is resolveIndexExpr outside of a statement, for EXPLAIN.
func InlinedIndexExpr(cat catalog.Catalog, idx *catalog.Index, i int) Expr {
	return resolveIndexExpr(&stmtCatalog{Catalog: cat, st: &planState{statement: true}}, idx, i, idx.Table)
}

// resolveStoredExpr is an expression that belongs to tbl over its columns, simplified
// as those of the query are, or nil. The functions in it are not the query's
// (noteRoutine).
func resolveStoredExpr(cat catalog.Catalog, expr parser.Expr, tbl *catalog.Table) Expr {
	if st := planStateOf(cat); st != nil {
		uses, unsafe := st.uses, st.parallelUnsafe
		st.uses = nil
		defer func() { st.uses, st.parallelUnsafe = uses, unsafe }()
	}
	e, err := ResolveIndexPredicate(cat, expr, tbl)
	if err != nil {
		return nil
	}
	return e
}

func exprKeyID(e Expr) (string, bool) {
	if e == nil {
		return "", false
	}
	return exprIdentityKey(withoutRelabel(e), scopeVeto)
}

// indexExprID is the exprKey.id of key column i of idx.
func indexExprID(cat catalog.Catalog, idx *catalog.Index, i int, tbl *catalog.Table) (string, bool) {
	if i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
		return "", false
	}
	return exprKeyID(resolveIndexExpr(cat, idx, i, tbl))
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

// bindExprKeys prepares a clause over a scan for an estimate: what equals a key of
// which something is known becomes a column, as in an exprKeyView, and the scan
// returned for child has that column, with its statistics. The clause may also
// come from such a view.
//
// Both are for the estimate only and must not get into a plan.
func bindExprKeys(e Expr, child Node) (Expr, Node) {
	leaf := belowFilters(child)
	keys := scanExprKeys(leaf)
	if len(keys) == 0 {
		return e, child
	}
	tbl := scanTable(leaf)
	out, found := replaceExprKeys(e, keys, len(tbl.Columns), func(k int) bool {
		return keys[k].known() && keys[k].typ.Name != "bool"
	})
	if !found {
		visitColumnRefNodes(e, func(cr *ColumnRef) { found = found || isExprKeyColumn(cr.Name) }, func() {})
	}
	if !found {
		return e, child
	}
	scan := &SeqScan{Table: exprKeyTable(tbl, keys)}
	switch x := leaf.(type) {
	case *SeqScan:
		scan.UniqueKeys, scan.EstRelRows = slices.Clone(x.UniqueKeys), x.EstRelRows
	case *IndexScan:
		scan.UniqueKeys = slices.Clone(x.UniqueKeys)
	}
	for _, k := range keys {
		if k.unique {
			scan.UniqueKeys = append(scan.UniqueKeys, []string{k.name})
		}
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
	return rel, k, k != nil && k.known()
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
	if id, ok := exprIdentityKey(own, scopeVeto); ok {
		if k := exprKeyByID(keys, id); k >= 0 {
			return &keys[k]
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
	leaf := belowFilters(rels[i].baseLeaf)
	keys := scanExprKeys(leaf)
	if len(keys) == 0 {
		return 0, nil
	}
	return i, findExprKey(keys, e, scanTable(leaf), func(cr *ColumnRef) string { return cr.Name })
}

// IsExprKeyColumn reports whether column stands for an expression that is a key of
// an index of its table.
func IsExprKeyColumn(column string) bool { return isExprKeyColumn(column) }

// IsLeadingExprKey reports whether the first key of idx, an index of tbl, is the
// expression that column stands for.
func IsLeadingExprKey(cat catalog.Catalog, idx *catalog.Index, tbl *catalog.Table, column string) bool {
	if len(idx.Columns) == 0 || idx.Columns[0] != "" {
		return false
	}
	id, ok := indexExprID(cat, idx, 0, tbl)
	keys := exprKeysOf(cat, tbl)
	k := exprKeyByID(keys, id)
	return ok && k >= 0 && keys[k].name == column
}
