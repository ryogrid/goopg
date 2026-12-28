package executor

import (
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// The catalog rows of a table are written anew from memory by most DDL. For a
// table that a PostgreSQL server made, the expressions in them are its node
// trees, and goopg's text in their place is an error for PostgreSQL ("unrecognized
// integer"). So a tree is kept beside the expression it was read into, and
// written again as long as it says the same about the table's present columns.

// storedTreeHolds reports whether tree reads as text and its columns have the
// types it was made for.
func storedTreeHolds(cat catalog.Catalog, tbl *catalog.Table, tree, text string) bool {
	return tree != "" && StoredExprText(tbl, tree) == text && storedVarsMatch(cat, tbl, tree)
}

func storedVarsMatch(cat catalog.Catalog, tbl *catalog.Table, tree string) bool {
	return nodes.VarsMatch(tree, func(attno int) (uint32, int32, bool) {
		if attno > len(tbl.Columns) {
			return 0, 0, false
		}
		row := buildUserPGAttributeRow(cat, tbl, tbl.Columns[attno-1])
		return uint32(row[attTypidRowIdx].Int), int32(row[attTypmodRowIdx].Int), true
	})
}

func storedAttrdefHolds(cat catalog.Catalog, tbl *catalog.Table, col catalog.Column) bool {
	if col.StoredExpr == "" {
		return false
	}
	if col.GeneratedExpr != "" {
		return storedTreeHolds(cat, tbl, col.StoredExpr, col.GeneratedExpr)
	}
	e, err := StoredDefault(cat, col.StoredExpr, tbl.DBOid)
	if err != nil {
		// A default goopg cannot evaluate. SET and DROP DEFAULT clear StoredExpr.
		return col.DefaultExpr == nil
	}
	return col.DefaultExpr != nil && catalog.FormatExprForAttrdef(e) == catalog.FormatExprForAttrdef(storedRegclass(cat, col.DefaultExpr, tbl.DBOid))
}

// StoredDefault reads a default that PostgreSQL has stored.
func StoredDefault(cat catalog.Catalog, tree string, dbOid uint32) (parser.Expr, error) {
	n, err := nodes.Read(tree)
	if err != nil {
		return nil, err
	}
	e, err := nodes.Rebuild(n)
	if err != nil {
		return nil, err
	}
	return storedRegclass(cat, e, dbOid), nil
}

// storedRegclass gives the constants of regclass in e, which are OIDs or stored
// names, the stored name of the relation as it is called now.
func storedRegclass(cat catalog.Catalog, e parser.Expr, dbOid uint32) parser.Expr {
	im := catalog.BaseInMemory(cat)
	if im == nil {
		return e
	}
	return rewriteParserExpr(e, func(x parser.Expr) (parser.Expr, bool) {
		cast, ok := x.(*parser.CastExpr)
		if !ok || cast.Type.Name != "regclass" {
			return nil, false
		}
		lit, ok := cast.Operand.(*parser.StringConst)
		if !ok {
			return nil, false
		}
		schema, _, _ := splitRegQualifiedName(lit.Value)
		oid, ok := catalog.StoredOID(schema)
		if !ok {
			n, err := strconv.ParseUint(lit.Value, 10, 32)
			if err != nil {
				return nil, false
			}
			oid = uint32(n)
		}
		rel, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(dbOid))
		if !ok {
			return nil, false
		}
		name := quoteQualifiedIdentifier(catalog.StoredName(oid), rel.Name)
		return &parser.CastExpr{Operand: &parser.StringConst{Value: name}, Type: cast.Type}, true
	})
}

// storedIndexExprs is indexprs for an index that PostgreSQL made.
func storedIndexExprs(cat catalog.Catalog, idx *catalog.Index) (string, bool) {
	if idx.StoredExprs == "" || idx.Table == nil {
		return "", false
	}
	now, _ := catalog.IndexExprsText(idx)
	if keys, err := ParseIndexExprsText(nil, idx.StoredExprs, idx.Table); err == nil && storedVarsMatch(cat, idx.Table, idx.StoredExprs) {
		texts := make([]string, len(keys))
		for i, k := range keys {
			texts[i] = k.Text
		}
		if strings.Join(texts, ", ") == now {
			return idx.StoredExprs, true
		}
	}
	keys, err := ParseIndexExprsText(nil, now, idx.Table)
	if err != nil {
		return "", false
	}
	exprs := make([]parser.Expr, len(keys))
	for i, k := range keys {
		exprs[i] = *k.Expr
	}
	return encodeStored(cat, idx.Table, exprs)
}

func encodeStoredText(cat catalog.Catalog, tbl *catalog.Table, text string) (string, bool) {
	e, err := parser.ParseExpr(text)
	if err != nil {
		return "", false
	}
	tree, ok := encodeStored(cat, tbl, []parser.Expr{e})
	return strings.TrimSuffix(strings.TrimPrefix(tree, "("), ")"), ok
}

// encodeStored makes new trees where the stored ones no longer hold: a column
// has got another type (ATPostAlterTypeCleanup), or another name, which goopg's
// text does not follow in every spelling.
func encodeStored(cat catalog.Catalog, tbl *catalog.Table, exprs []parser.Expr) (string, bool) {
	im, ok := underlyingInMemory(cat)
	if !ok {
		return "", false
	}
	return nodes.EncodeKeyExprs(exprs, relationOfNodes(im, tbl), attributeNames(tbl))
}

// storedCheck is the conbin of a CHECK that PostgreSQL made, "" if there is none
// that it could read.
//
// A CHECK that goopg adds to a table with such constraints becomes a tree as
// well, if it can: one in text form makes PostgreSQL fail on all of them.
func storedCheck(cat catalog.Catalog, tbl *catalog.Table, nc catalog.NamedCheckConstraint) string {
	if storedTreeHolds(cat, tbl, nc.StoredExpr, nc.Expr) {
		return nc.StoredExpr
	}
	if !slices.ContainsFunc(tbl.NamedChecks, func(c catalog.NamedCheckConstraint) bool { return c.StoredExpr != "" }) {
		return ""
	}
	tree, _ := encodeStoredText(cat, tbl, nc.Expr)
	return tree
}

// storedIndexPredicate is indpred for an index that PostgreSQL made.
func storedIndexPredicate(cat catalog.Catalog, idx *catalog.Index) (string, bool) {
	if idx.StoredPredicate == "" || idx.Table == nil {
		return "", false
	}
	e, _, err := nodes.DecodeTableQual(idx.StoredPredicate, attributeNames(idx.Table))
	if err != nil {
		return idx.StoredPredicate, idx.PredicateString == idx.StoredPredicate
	}
	if defaultExprToSQL(e) == idx.PredicateString && storedVarsMatch(cat, idx.Table, idx.StoredPredicate) {
		return idx.StoredPredicate, true
	}
	return encodeStoredText(cat, idx.Table, idx.PredicateString)
}

// SetStoredIndexExprs gives idx, read from a pg_index row, the predicate and the
// trees that PostgreSQL stored in it.
func SetStoredIndexExprs(idx *catalog.Index, tbl *catalog.Table, exprs, pred string) {
	if strings.HasPrefix(exprs, "({") {
		idx.StoredExprs = exprs
	}
	if !strings.HasPrefix(pred, "{") {
		return
	}
	idx.StoredPredicate = pred
	if e, _, err := nodes.DecodeTableQual(pred, attributeNames(tbl)); err == nil {
		idx.Predicate, idx.PredicateString = e, defaultExprToSQL(e)
	}
}

// StatisticsExprTexts reads stxexprs as PostgreSQL wrote it.
func StatisticsExprTexts(tbl *catalog.Table, tree string) ([]string, error) {
	exprs, err := nodes.DecodeKeyExprs(tree, attributeNames(tbl))
	if err != nil {
		return nil, err
	}
	out := make([]string, len(exprs))
	for i, e := range exprs {
		out[i] = catalog.FormatExprForAttrdef(e)
	}
	return out, nil
}

// storedStatisticsExprs is stxexprs for an object that PostgreSQL made.
func storedStatisticsExprs(cat catalog.Catalog, tbl *catalog.Table, obj *catalog.StatisticsObject) (string, bool) {
	texts, err := StatisticsExprTexts(tbl, obj.StoredExprs)
	if slices.Equal(texts, obj.Exprs) && (err != nil || storedVarsMatch(cat, tbl, obj.StoredExprs)) {
		return obj.StoredExprs, true
	}
	exprs := make([]parser.Expr, len(obj.Exprs))
	for i, text := range obj.Exprs {
		if exprs[i], err = parser.ParseExpr(text); err != nil {
			return "", false
		}
	}
	return encodeStored(cat, tbl, exprs)
}

// storedIndexKeys reads the expression keys out of PostgreSQL's indexprs.
func storedIndexKeys(im *catalog.InMemory, tree string, tbl *catalog.Table) ([]IndexExprKey, error) {
	exprs, err := nodes.DecodeKeyExprs(tree, attributeNames(tbl))
	if err != nil {
		return nil, err
	}
	out := make([]IndexExprKey, len(exprs))
	for i, e := range exprs {
		out[i] = indexExprKeyOf(im, e, tbl)
	}
	return out, nil
}

func indexExprKeyOf(im *catalog.InMemory, e parser.Expr, tbl *catalog.Table) IndexExprKey {
	k := IndexExprKey{Expr: &e, Text: defaultExprToSQL(e)}
	if tbl != nil {
		if pe, err := optimizer.ResolveIndexPredicate(storedExprCatalog(im, tbl), e, tbl); err == nil && pe != nil {
			if rt, ok := optimizer.ExprResultType(pe); ok {
				k.Type = rt
			}
		}
	}
	return k
}

// renumberStoredExprs follows column number gone out of tbl in the trees.
// tbl.Columns is a list of its own already (execAlterTableDropColumn).
func renumberStoredExprs(ctx *Context, tbl *catalog.Table, gone int) {
	for i := range tbl.Columns {
		tbl.Columns[i].StoredExpr = nodes.RenumberVars(tbl.Columns[i].StoredExpr, gone)
	}
	checks := tbl.NamedChecks
	recordCatalogUndo(ctx, func() { tbl.NamedChecks = checks })
	tbl.NamedChecks = append([]catalog.NamedCheckConstraint(nil), checks...)
	for i := range tbl.NamedChecks {
		tbl.NamedChecks[i].StoredExpr = nodes.RenumberVars(tbl.NamedChecks[i].StoredExpr, gone)
	}
	if triggers := tbl.Triggers; len(triggers) > 0 {
		recordCatalogUndo(ctx, func() { tbl.Triggers = triggers })
		tbl.Triggers = slices.Clone(triggers)
		for i := range tbl.Triggers {
			tbl.Triggers[i].StoredWhen = nodes.RenumberVars(tbl.Triggers[i].StoredWhen, gone)
		}
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		for _, st := range im.StatisticsObjectsForTable(tbl.OID, ctxSeqDBOid(ctx)) {
			if tree := st.StoredExprs; tree != "" {
				recordCatalogUndo(ctx, func() { st.StoredExprs = tree })
				st.StoredExprs = nodes.RenumberVars(tree, gone)
			}
		}
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		exprs, pred := idx.StoredExprs, idx.StoredPredicate
		if exprs == "" && pred == "" {
			continue
		}
		recordCatalogUndo(ctx, func() { idx.StoredExprs, idx.StoredPredicate = exprs, pred })
		idx.StoredExprs, idx.StoredPredicate = nodes.RenumberVars(exprs, gone), nodes.RenumberVars(pred, gone)
	}
}
