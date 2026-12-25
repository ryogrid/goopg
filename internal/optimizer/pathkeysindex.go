package optimizer

// M0127-P5.4c-ii-a — `build_index_pathkeys` (pathkeys.c:740): the ordering a
// B-tree index path delivers, recorded on the path.
//
// PG oracle: `build_index_pathkeys` (pathkeys.c:740), reached from
// `build_index_paths` (indxpath.c:750-800) which stores the result as the index
// path's `pathkeys` for BOTH the plain and the parameterised construction.
// Design: leftdeep-joins 03 §5.3, 04 §2.1.
//
// Why this is a slice of its own, ahead of the merge arm that motivates it.
// P5.4c-i landed `try_mergejoin_path`'s sort-skip branch (joinpath.c:1091-1097)
// as a tested but UNREACHABLE consumer: no path in the search carried an
// ordering, so `pathkeysContainedIn` was always false and every merge candidate
// paid for two sorts. Closing that needs two independent things — a function
// that says what order an index delivers (here), and a producer of an
// UNPARAMETERISED ordered index path for that order to be usable by a merge
// outer (`build_index_paths`' `useful_pathkeys` arm, which needs `cost_index`
// and is P5.4c-ii-b). Landing them together would make neither falsifiable on
// its own, and the cost model half is a genuine design question — 04 §1 forbids
// a second, independently-calibrated index cost model, so it gets its own slice
// rather than being smuggled in beside a pathkey builder.
//
// What this one DOES change today: `addOneParameterizedIndexPath` now records
// the ordering, so `addPath`'s pathkey dimension (`comparePathkeysDim`,
// pathkeys.go) stops being a constant `dimEqual` for the first time. A
// parameterised index path that is more ordered than a cheaper rival now
// survives instead of being pruned on cost alone — which is exactly what PG's
// `add_path` does, since `create_index_path` passes the same `useful_pathkeys`
// to the parameterised path.
//
// No longer inert (M0127-P5.9, 2026-08-06): `GOOPG_PGSHAPED_DP` is ON by
// default and `planSelect` calls the search, so this IS on the production path.
// The isolation coverage in `pathkeysindex_test.go` is now a floor, not the
// whole story — the DS05 fixed-binary A/B moved 86 of 99 plans (09 §3.15).

import (

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// indexIsOrderable is PG's `index->sortopfamily == NULL` test
// (`build_index_pathkeys`, pathkeys.c:748): an access method that does not
// return tuples in key order has no pathkeys to offer, whatever its columns say.
//
// goopg's catalogue has no `amcanorder`, so the test is made of the two facts it
// does record. `isBTreeIndex` excludes GiST/GIN/BRIN/SP-GiST, which are all
// non-orderable in PG too. `DeclaredHash` excludes `USING hash`: goopg builds a
// hash index on the B-tree substrate, so `Method` stays "btree" and the scan
// would in fact come back in key order — but PG's hash AM is not orderable, so a
// pathkey here would be an ordering PG never claims and could hand goopg a merge
// join PG would not plan. Matching the ORACLE is what matters at this seam, not
// exploiting an implementation accident.
func indexIsOrderable(idx *catalog.Index) bool {
	return idx != nil && isBTreeIndex(idx) && !idx.DeclaredHash
}

// buildIndexPathkeys reproduces `build_index_pathkeys` (pathkeys.c:740): the
// pathkey list a forward (or, with `backward`, a reverse) scan of `idx`
// delivers.
//
// `colExprs` maps an index key column NAME to the planner expression that names
// that column of the scanned relation. It is the stand-in for PG's
// `index->indextlist` + `make_pathkey_from_sortinfo`: PG resolves each index
// column to a canonical EquivalenceClass member and drops the key when the
// column is in no class the query cares about, while goopg's pathkeys are
// syntactic (pathkeys.go, design 04 §2.1) and so must be handed the very
// `*ColumnRef` the join clauses were written with — a freshly minted ColumnRef
// would carry a different `Index`/`SourceTableIdx` and `exprEqual` would read it
// as a different column. The caller therefore supplies the expressions it
// already holds rather than this function synthesising them.
//
// Three of PG's loop details are reproduced because each is load-bearing:
//
//   - INCLUDE columns contribute NOTHING (`i >= index->nkeycolumns` break,
//     :763-764): they are stored unordered. goopg keeps them in a separate
//     `IncludeColumns` field, so iterating `Columns` is that break.
//   - A column the caller cannot name STOPS the list rather than skipping to the
//     next one (:815-822). An index on (a, b, c) whose `b` is unusable delivers
//     (a) — NOT (a, c), because rows are ordered by c only within equal b.
//     PG's one exception, `indexcol_is_bool_constant_for_query`, needs the
//     boolean-index special case goopg does not have; ledgered.
//   - A backward scan inverts BOTH the direction and the null placement
//     (:770-774), which is what makes a DESC-index scan equivalent to a forward
//     scan of an ASC index.
//
// The redundancy check is PG's `pathkey_is_redundant` (:800) reduced to its
// reachable half. PG drops a key whose EquivalenceClass is constant — goopg has
// no EC-constant fact at this seam, ledgered — and a key already in the list;
// only the second can fire here, on a pathological `(a, a)` index. goopg
// compares expressions where PG compares canonical pathkey pointers, so it also
// drops a repeat that differs only in direction; that is sound rather than
// merely close, since every row in a group equal on `a` is equal on `a` and no
// second key over it can reorder anything.
func buildIndexPathkeys(idx *catalog.Index, colExprs map[string]Expr, backward bool) []PathKey {
	if !indexIsOrderable(idx) || len(colExprs) == 0 {
		return nil
	}
	var keys []PathKey
	for i, name := range idx.Columns {
		if name == "" {
			// An expression index column (`Columns[i] == ""`, the expression
			// living in `ColExprs[i]`). PG builds a pathkey from the index
			// tlist's expression; the caller names it under
			// indexExprColumnKey when the query orders by that very
			// expression (addQueryPathkeyIndexExprs). Otherwise it stops the
			// list like an unnameable column. M0148-0001c3a8.
			name = indexExprColumnKey(idx, i)
			if name == "" {
				break
			}
		}
		e, ok := colExprs[name]
		if !ok || e == nil {
			break
		}
		if e == constIndexColumn {
			// build_index_pathkeys: a column the restriction pins to a
			// constant contributes a redundant pathkey (its EC holds a
			// Const, pathkey_is_redundant) or is a boolean constant for
			// the query (indexcol_is_bool_constant_for_query) — skipped,
			// not a stop (M0148-0001c3a5 (d)).
			continue
		}
		// `index->reverse_sort[i]` / `index->nulls_first[i]`, which goopg
		// mirrors from pg_index.indoption in `ColDescending`/`ColNullsFirst`. An
		// empty (or short) slice means the PG default for that column, ASC NULLS
		// LAST — the same convention `BuildIndexDef` reads them under.
		desc := i < len(idx.ColDescending) && idx.ColDescending[i]
		nullsFirst := i < len(idx.ColNullsFirst) && idx.ColNullsFirst[i]
		if backward {
			desc = !desc
			nullsFirst = !nullsFirst
		}
		if pathkeyExprIndex(keys, e) >= 0 {
			continue
		}
		keys = append(keys, PathKey{Expr: e, SortAsc: !desc, NullsFirst: nullsFirst})
	}
	return keys
}

// pathkeyExprIndex finds the pathkey already sorting on `expr`, or -1.
func pathkeyExprIndex(keys []PathKey, expr Expr) int {
	for i := range keys {
		if exprEqual(keys[i].Expr, expr) {
			return i
		}
	}
	return -1
}

// constIndexColumn marks a colExprs entry for a column the rel's
// restriction pins to one value (addConstEquatedColumns): buildIndexPathkeys
// skips it, so `b = true ORDER BY i` is served by an index on (b, i).
var constIndexColumn Expr = &BooleanConst{Value: true}

// addConstEquatedColumns marks, in colExprs, the columns of rel the
// restriction pins to a constant: `col = const` (an EquivalenceClass with a
// Const — every row the rel returns has that value) and a boolean column
// alone, negated, or under IS TRUE / IS FALSE (match_boolean_index_clause's
// shapes, indexcol_is_bool_constant_for_query). A column already in
// colExprs keeps its expression. M0148-0001c3a5 (d).
func addConstEquatedColumns(colExprs map[string]Expr, rel *RelOptInfo) {
	if colExprs == nil || rel == nil || rel.baseLeaf == nil {
		return
	}
	addConstEquated(colExprs, extractFilterConjuncts(rel.baseLeaf))
}

func addConstEquated(colExprs map[string]Expr, conjuncts []Expr) {
	for _, conj := range conjuncts {
		name, ok := constEquatedColumn(conj)
		if !ok {
			continue
		}
		if _, dup := colExprs[name]; !dup {
			colExprs[name] = constIndexColumn
		}
	}
}

// constEquatedColumn is the column a restriction conjunct pins to one value.
func constEquatedColumn(conj Expr) (string, bool) {
	// The boolean shapes are match_boolean_index_clause's (booleanIndexQual,
	// the index-qual sibling).
	if name, _, ok := booleanIndexQual(conj); ok {
		return name, true
	}
	x, ok := conj.(*BinaryOp)
	if !ok || x.Op != parser.OpEq {
		return "", false
	}
	if cr, ok := BelowComparedCast(x.Left).(*ColumnRef); ok && cr.Name != "" && isConstExpr(x.Right) {
		if _, isNull := x.Right.(*NullConst); !isNull {
			return cr.Name, true
		}
	}
	if cr, ok := BelowComparedCast(x.Right).(*ColumnRef); ok && cr.Name != "" && isConstExpr(x.Left) {
		if _, isNull := x.Left.(*NullConst); !isNull {
			return cr.Name, true
		}
	}
	return "", false
}

// indexExprColumnKey is the colExprs key of idx's expression column i: its
// stored expression text behind a NUL, which no column name can contain.
// "" when the column is not an expression or has no stored text.
func indexExprColumnKey(idx *catalog.Index, i int) string {
	if idx == nil || i >= len(idx.Columns) || idx.Columns[i] != "" ||
		i >= len(idx.ColExprStrings) || idx.ColExprStrings[i] == "" {
		return ""
	}
	return "\x00expr:" + idx.ColExprStrings[i]
}

// addQueryPathkeyIndexExprs is addQueryPathkeyColumnExprs for idx's expression
// columns: a query pathkey whose expression equals the index expression
// (resolved over tbl) names that column, as PG's EquivalenceClass match of
// the index tlist expression does (build_index_pathkeys). Only a pathkey
// over this rel alone, laid out as tbl's own columns, is compared — planner
// ColumnRefs compare by schema position, so a joined layout would need a
// rebinding this seam does not have. M0148-0001c3a8.
func addQueryPathkeyIndexExprs(out map[string]Expr, cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, keys []PathKey, sourceIdx int16) {
	if out == nil || tbl == nil || idx == nil || len(keys) == 0 || sourceIdx <= 0 {
		return
	}
	for i := range idx.Columns {
		k := indexExprColumnKey(idx, i)
		if _, dup := out[k]; dup {
			continue
		}
		if e, ok := queryPathkeyOfIndexExpr(cat, tbl, idx, i, keys, sourceIdx); ok {
			out[k] = e
		}
	}
}

// queryPathkeyOfIndexExpr is the expression of the query pathkey that expression key
// i of idx is.
func queryPathkeyOfIndexExpr(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, i int, keys []PathKey, sourceIdx int16) (Expr, bool) {
	if indexExprColumnKey(idx, i) == "" || i >= len(idx.ColExprs) || idx.ColExprs[i] == nil || sourceIdx <= 0 {
		return nil, false
	}
	for _, pk := range keys {
		if _, isCol := pk.Expr.(*ColumnRef); isCol || !pathkeyExprOverTableAlone(pk.Expr, tbl, sourceIdx) {
			continue
		}
		if keyMatchesTableColumn(cat, tbl, pk.Expr, "", idx.ColExprs[i]) {
			return pk.Expr, true
		}
	}
	return nil, false
}

// pathkeyExprOverTableAlone reports whether every column e reads is a column
// of the rel at sourceIdx, at tbl's own ordinal.
func pathkeyExprOverTableAlone(e Expr, tbl *catalog.Table, sourceIdx int16) bool {
	ok, any := true, false
	visitColumnRefNodes(e, func(cr *ColumnRef) {
		any = true
		if cr.SourceTableIdx != sourceIdx || cr.Index < 0 || cr.Index >= len(tbl.Columns) ||
			tbl.Columns[cr.Index].Name != cr.Name {
			ok = false
		}
	}, func() { ok = false })
	return ok && any
}
