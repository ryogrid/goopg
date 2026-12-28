package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Expression key attributes in the tuple key format (M0148-0001c3a8).
//
// PostgreSQL stores an expression index like any other: FormIndexDatum
// evaluates each key expression over the heap row and index_form_tuple stores
// the results, NULL included, typed by the expression (the index's
// pg_attribute row takes exprType). goopg's tuple-format funnels are written
// in terms of one *catalog.Column per key attribute; an expression key gets a
// synthetic column carrying the expression's result type, Ordinal -1 and no
// name, which no table column lookup can match. Only clusters with the
// expression_index_tuple_keys capability use it; elsewhere expression indexes
// keep the blob format.

// indexExprs is what the expressions of an index resolve to in one version of the
// catalog. It is never changed, and neither are the expressions.
type indexExprs struct {
	version uint64
	table   *catalog.Table
	keys    map[*parser.Expr]indexExprKey

	predicate    parser.Expr
	admits       optimizer.Expr
	predicateErr error
}

type indexExprKey struct {
	expr optimizer.Expr
	err  error
	typ  catalog.Type    // no name if it is not known
	col  *catalog.Column // see indexKeyColumn, nil without typ
}

// indexExprsOf resolves the expressions of idx over idx.Table, once for each version
// of the catalog. Without a catalog that of the index's owner is asked, which does
// not see what the session has not committed yet: then the last answer holds.
func indexExprsOf(im *catalog.InMemory, idx *catalog.Index) *indexExprs {
	rc := idx.Relcache
	if rc == nil {
		return resolveIndexExprs(im, idx)
	}
	kept, _ := rc.Exprs.Load().(*indexExprs)
	if kept != nil && !kept.holds(idx) {
		kept = nil
	}
	session := im != nil
	if !session {
		im = idx.Owner()
	}
	// Read before the catalog, see InMemory.Version.
	version := uint64(0)
	if im != nil {
		version = im.Version()
	}
	if kept != nil && kept.version == version {
		return kept
	}
	x := resolveIndexExprs(im, idx)
	if !session && kept != nil {
		for e, k := range kept.keys {
			if k.typ.Name != "" && x.keys[e].typ.Name == "" {
				return kept
			}
		}
	}
	x.version = version
	rc.Exprs.Store(x)
	return x
}

// holds reports whether x was made for the expressions that idx has now. A copy of
// an index can have fewer of its columns (shiftIndexKeys).
func (x *indexExprs) holds(idx *catalog.Index) bool {
	if x.table != idx.Table || x.predicate != optimizer.IndexPredicateExpr(idx) {
		return false
	}
	for _, e := range idx.ColExprs {
		if _, ok := x.keys[e]; e != nil && !ok {
			return false
		}
	}
	return true
}

func resolveIndexExprs(im *catalog.InMemory, idx *catalog.Index) *indexExprs {
	cat := storedExprCatalog(im, idx.Table)
	x := &indexExprs{table: idx.Table, keys: map[*parser.Expr]indexExprKey{}, predicate: optimizer.IndexPredicateExpr(idx)}
	for _, e := range idx.ColExprs {
		if e == nil {
			continue
		}
		var k indexExprKey
		if k.expr, k.err = optimizer.ResolveIndexPredicate(cat, *e, idx.Table); k.err != nil {
			k.expr = nil
		} else if k.expr != nil {
			if t, ok := optimizer.ExprResultType(k.expr); ok {
				col := indexKeyColumn(im, t, idx.Table.DBOid)
				if im != nil {
					t.Class = im.TypeClass(t, idx.Table.DBOid)
				}
				if k.typ = t; t.Name != "" {
					k.col = &col
				}
			}
		}
		x.keys[e] = k
	}
	if x.predicate != nil {
		x.admits, x.predicateErr = optimizer.ResolveIndexPredicate(cat, x.predicate, idx.Table)
	}
	return x
}

// indexKeyExpr is the expression of key i of idx over the columns of idx.Table, nil
// if there is none or it cannot be resolved.
func indexKeyExpr(im *catalog.InMemory, idx *catalog.Index, i int) (optimizer.Expr, catalog.Type) {
	if idx == nil || idx.Table == nil || i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
		return nil, catalog.Type{}
	}
	k := indexExprsOf(im, idx).keys[idx.ColExprs[i]]
	return k.expr, k.typ
}

// pgIndexExprKey is idx's key attribute i when it is an expression: a synthetic
// column typed by the expression's result, and the expression over idx.Table. ok is
// false when the capability is off, the attribute is a plain column, or the
// expression cannot be resolved or typed.
func pgIndexExprKey(im *catalog.InMemory, idx *catalog.Index, i int) (*catalog.Column, optimizer.Expr, bool) {
	if !catalog.ExpressionIndexTupleKeys() || idx == nil || i >= len(idx.Columns) || idx.Columns[i] != "" {
		return nil, nil, false
	}
	if idx.Table == nil || i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
		return nil, nil, false
	}
	k := indexExprsOf(im, idx).keys[idx.ColExprs[i]]
	return k.col, k.expr, k.col != nil
}

// IndexExprColumn is the column of an index over tbl for the key expr, while the
// catalog is loaded. It has no type if expr has none.
func IndexExprColumn(im *catalog.InMemory, expr parser.Expr, tbl *catalog.Table) catalog.Column {
	e, err := optimizer.ResolveIndexPredicate(storedExprCatalog(im, tbl), expr, tbl)
	if err == nil && e != nil {
		if t, ok := optimizer.ExprResultType(e); ok && t.Name != "" {
			return indexKeyColumn(im, t, tbl.DBOid)
		}
	}
	return catalog.Column{Ordinal: -1}
}

// indexKeyColumn is a column of an index for an expression of type t. It has the type
// in the form of a table's column: a domain is its base type and DeclaredTypeName.
func indexKeyColumn(im *catalog.InMemory, t catalog.Type, dbOid uint32) catalog.Column {
	c := catalog.Column{Type: t.SplitArray(), Ordinal: -1}
	if im == nil {
		return c
	}
	if d, ok := im.LookupDomain(c.Type.Name, catalog.NamespaceDBOid(dbOid)); ok && !isBuiltinTypeName(c.Type.Name) {
		if base, ok := im.DomainBaseType(c.Type.Name, catalog.NamespaceDBOid(dbOid)); ok {
			c.Type, c.DeclaredTypeName = domainColumnType(c.Type, base), im.DomainReference(d)
		}
	}
	c.Type.Class = im.TypeClass(c.Type, dbOid)
	return c
}

// storedExprCatalog is the catalog for an expression that belongs to tbl, whose names
// were resolved when it was stored: nobody's rights are checked. nil without im.
func storedExprCatalog(im *catalog.InMemory, tbl *catalog.Table) catalog.Catalog {
	if im == nil {
		return nil
	}
	return &catalog.SearchPathCatalog{Catalog: im, DBOid: catalog.NamespaceDBOid(tbl.DBOid), Resolved: true,
		GetSchemas: func() []string { return []string{"public"} }}
}

// indexBuildExprs is what a build of idx over tbl evaluates: the expressions among the
// keys, parallel to idx.Columns, nil if there are none, and the predicate.
func indexBuildExprs(im *catalog.InMemory, idx *catalog.Index, tbl *catalog.Table) (keys []optimizer.Expr, predicate optimizer.Expr, err error) {
	if indexHasExprKey(idx) {
		keys = make([]optimizer.Expr, len(idx.Columns))
		own := *idx
		if own.Table != tbl {
			own.Table, own.Relcache = tbl, nil
		}
		x := indexExprsOf(im, &own)
		for i, name := range idx.Columns {
			if name != "" || i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
				continue
			}
			k := x.keys[idx.ColExprs[i]]
			if k.err != nil {
				return nil, nil, k.err
			}
			keys[i] = k.expr
		}
	}
	if idx.HasPredicate {
		predicate, err = indexPredicate(im, idx, tbl)
	}
	return keys, predicate, err
}

// indexHasExprKey reports whether any key attribute of idx is an expression.
func indexHasExprKey(idx *catalog.Index) bool {
	if idx == nil {
		return false
	}
	for _, name := range idx.Columns {
		if name == "" {
			return true
		}
	}
	return false
}

// indexRowKeyValuesWithExprs is indexRowKeyValuesOpt for an index with
// expression keys: plain key columns are projected exactly as there (enum
// normalisation included), and each expression key is evaluated over the
// row (FormIndexDatum). ok is false when a key cannot be produced, or is NULL
// and keepNull is off — the projection's "no entry" answer. An error raised
// by a key expression is returned, as FormIndexDatum's ereport aborts the
// INSERT/UPDATE in PG; swallowing it would leave the row out of the index.
//
// known, if it is not nil, has the values of the expressions by their number, or
// gets them if it is empty: FormIndexDatum runs once for the unique check and the
// entry.
func (ctx *Context) indexRowKeyValuesWithExprs(idx *catalog.Index, cols []catalog.Column, row Row, keepNull bool, known *[]Datum) ([]*catalog.Column, []Datum, bool, error) {
	have := known != nil && len(*known) == len(idx.Columns)
	if known != nil && !have {
		*known = make([]Datum, len(idx.Columns))
	}
	noEntry := false // but the other expressions are evaluated
	keyCols := make([]*catalog.Column, 0, len(idx.Columns))
	vals := make([]Datum, 0, len(idx.Columns))
	for i, name := range idx.Columns {
		if name != "" {
			one := &catalog.Index{Columns: []string{name}}
			kc, kv, ok := indexRowKeyValuesOpt(one, cols, row, keepNull, ctx.Catalog)
			if !ok || len(kc) != 1 {
				noEntry = true
				continue
			}
			keyCols = append(keyCols, kc[0])
			vals = append(vals, kv[0])
			continue
		}
		col, e, ok := pgIndexExprKey(ctx.inMemory(), idx, i)
		if !ok {
			var err error
			if idx.Table != nil && i < len(idx.ColExprs) && idx.ColExprs[i] != nil {
				err = indexExprsOf(ctx.inMemory(), idx).keys[idx.ColExprs[i]].err
			}
			return nil, nil, false, err
		}
		var v Datum
		if have {
			v = (*known)[i]
		} else {
			var err error
			if v, err = evalExpr(e, row, ctx); err != nil {
				return nil, nil, false, err
			}
			if known != nil {
				(*known)[i] = v
			}
		}
		noEntry = noEntry || v.IsNull() && !keepNull
		keyCols = append(keyCols, col)
		vals = append(vals, v)
	}
	if noEntry {
		return nil, nil, false, nil
	}
	return keyCols, vals, true, nil
}

// expressionKeyDetail renders expression key k of idx for a 23505 DETAIL as
// BuildIndexValueDescription does: the column text pg_get_indexdef_columns
// prints and the expression's value for row (nullText when it is NULL or
// cannot be evaluated). It does not depend on the key storage format.
func expressionKeyDetail(ctx *Context, idx *catalog.Index, k int, row Row, nullText string) (string, string) {
	name := displayOperators(ctx, indexColumnText(ctx, idx, k+1, true))
	if k >= len(idx.ColExprs) || idx.ColExprs[k] == nil || idx.Table == nil {
		return name, nullText
	}
	e, t := indexKeyExpr(ctx.inMemory(), idx, k)
	if e == nil || t.Name == "" {
		return name, nullText
	}
	if v, known := checkedExprValue(ctx, row, idx, k); known {
		if v.IsNull() {
			return name, nullText
		}
		return name, detailValueText(ctx, t, v)
	}
	v, err := evalExpr(e, row, ctx)
	if err != nil || v.IsNull() {
		return name, nullText
	}
	return name, detailValueText(ctx, t, v)
}

// expressionBuildKeyDescription is "Key (names)=(values)" for a row that CREATE
// INDEX refuses. index_build runs under RestrictSearchPath, so that the names of
// users' functions get their schema.
func expressionBuildKeyDescription(ctx *Context, idx *catalog.Index, row Row, nullText string) string {
	restricted := *ctx
	restricted.GetSetting = func(name string) (string, bool) {
		if name == "search_path" {
			return "pg_catalog, pg_temp", true
		}
		return ctx.FdwSetting(name)
	}
	names, vals := make([]string, len(idx.Columns)), make([]string, len(idx.Columns))
	for i, column := range idx.Columns {
		if column == "" {
			names[i], vals[i] = expressionKeyDetail(&restricted, idx, i, row, nullText)
			continue
		}
		names[i], vals[i] = pgQuoteIdent(column), nullText
		if at := columnNumber(idx.Table, column); at >= 0 && at < len(row) && !row[at].IsNull() {
			vals[i] = detailValueText(ctx, idx.Table.Columns[at].Type, row[at])
		}
	}
	return "Key (" + strings.Join(names, ", ") + ")=(" + strings.Join(vals, ", ") + ")"
}

// IndexExprKey is one expression key restored from pg_index.indexprs.
type IndexExprKey struct {
	Expr *parser.Expr
	Text string // ColExprStrings form (defaultExprToSQL)
}

// ParseIndexExprsText splits a heap-persisted indexprs text (IndexExprsText:
// the expression keys' SQL joined by ", ") back into its expressions, so
// that restart can restore an expression index's keys instead of dropping them. M0148-0001c3a8.
func ParseIndexExprsText(text string, tbl *catalog.Table) ([]IndexExprKey, error) {
	if strings.HasPrefix(text, "({") {
		return storedIndexKeys(text, tbl)
	}
	stmts, err := parser.Parse("SELECT " + text)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("indexprs: %d statements", len(stmts))
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok || len(sel.Targets) == 0 {
		return nil, fmt.Errorf("indexprs: not an expression list")
	}
	out := make([]IndexExprKey, 0, len(sel.Targets))
	for _, t := range sel.Targets {
		out = append(out, indexExprKeyOf(t.Expr))
	}
	return out, nil
}

// prettyIndexColumn turns pg_get_indexdef's column text into the pretty form
// BuildIndexValueDescription prints (pg_get_indexdef_columns_extended with
// PRETTYFLAG_PAREN): the non-pretty deparse already parenthesises an operator
// expression, and the column wrap adds a second pair, `((f1 || f2))`, where
// the pretty form keeps one, `(f1 || f2)`. Only that redundant outer pair is
// dropped; a function-call key has none.
func prettyIndexColumn(s string) string {
	if len(s) >= 4 && s[0] == '(' && s[1] == '(' &&
		matchingParen(s, 0) == len(s)-1 && matchingParen(s, 1) == len(s)-2 {
		return s[1 : len(s)-1]
	}
	return s
}

// matchingParen returns the index of the ')' closing the '(' at open, or -1.
// Quoted literals and identifiers are skipped.
func matchingParen(s string, open int) int {
	depth := 0
	var quote byte
	for i := open; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// indexKeyColumnAt is the column an index range bound on key attribute i is
// encoded under: the table column for a plain key, the expression key's
// synthetic column otherwise (a full scan of an index whose leading key is
// an expression still resolves its unbound column). M0148-0001c3a8.
func indexKeyColumnAt(ctx *Context, tbl *catalog.Table, idx *catalog.Index, i int) (*catalog.Column, bool) {
	if i < len(idx.Columns) && idx.Columns[i] == "" {
		col, _, ok := pgIndexExprKey(ctx.inMemory(), idx, i)
		return col, ok
	}
	return ctx.Catalog.LookupColumn(tbl, idx.Columns[i])
}
