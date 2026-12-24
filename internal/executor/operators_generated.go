package executor

// operators_generated.go — evaluation of GENERATED ALWAYS AS … STORED columns.
//
// M0096-0008.

import (
	"fmt"
	"slices"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// generatedCols are the generated columns of a column list; enums are the types
// of its enum columns if there is one.
type generatedCols struct {
	cols  []generatedCol
	enums []*catalog.EnumType
}

// generatedCol is a generation expression compiled for one column list.
type generatedCol struct {
	idx  int
	expr optimizer.Expr
}

// computeStoredGenerated is ExecComputeStoredGenerated (nodeModifyTable.c): it
// computes the generated columns of row, a row of tbl laid out as cols, with the
// normal evaluator, and raises its errors. goopg stores virtual columns too, so
// their errors are raised at the write, PostgreSQL's when they are read.
func computeStoredGenerated(ctx *Context, tbl *catalog.Table, cols []catalog.Column, row Row) error {
	if len(cols) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = &Context{}
	}
	compiled, ok := ctx.generatedCols[&cols[0]]
	if !ok {
		var err error
		if compiled, err = compileGenerated(ctx, tbl, cols); err != nil {
			return err
		}
		if ctx.generatedCols == nil {
			ctx.generatedCols = map[*catalog.Column]generatedCols{}
		}
		ctx.generatedCols[&cols[0]] = compiled
	}
	gen := compiled.cols
	if len(gen) == 0 {
		return nil
	}
	// Labels, which a row that was not read by a scan has, compare as text.
	applyEnumColumns(row, compiled.enums)
	vals := make([]Datum, len(gen))
	for k, g := range gen {
		v, err := evalExpr(g.expr, row, ctx)
		if err != nil {
			return err
		}
		vals[k] = v.MaterializeArena()
	}
	for k, g := range gen {
		row[g.idx] = vals[k]
	}
	return coerceRowForConstraintChecks(cols, row, func(i int) bool { return cols[i].GeneratedExpr != "" }, ctx, 0)
}

// virtualThrough is optimizer.VirtualColumnsThrough, once per statement.
func virtualThrough(ctx *Context, parent *catalog.Table, cols []catalog.Column) ([]optimizer.VirtualColumn, error) {
	if len(cols) == 0 || !slices.ContainsFunc(parent.Columns, func(c catalog.Column) bool { return c.GeneratedVirtual }) {
		return nil, nil
	}
	key := [2]*catalog.Column{&parent.Columns[0], &cols[0]}
	virtual, ok := ctx.parentVirtual[key]
	if !ok {
		var err error
		if virtual, err = optimizer.VirtualColumnsThrough(ctxPlanCatalog(ctx), parent, cols); err != nil {
			return nil, err
		}
		if ctx.parentVirtual == nil {
			ctx.parentVirtual = map[[2]*catalog.Column][]optimizer.VirtualColumn{}
		}
		ctx.parentVirtual[key] = virtual
	}
	return virtual, nil
}

// rowOfParent is a row of a partition, which has cols, as a row of parent: in the
// order of its columns, and with the values of its virtual columns.
func rowOfParent(ctx *Context, parent *catalog.Table, cols []catalog.Column, row Row) (Row, error) {
	out := remapRowForPartition(cols, parent.Columns, row)
	virtual, err := virtualThrough(ctx, parent, cols)
	if err != nil || len(virtual) == 0 {
		return out, err
	}
	return withVirtual(ctx, parent, virtual, slices.Clone(out))
}

// withVirtual computes virtual columns of parent in row.
func withVirtual(ctx *Context, parent *catalog.Table, virtual []optimizer.VirtualColumn, row Row) (Row, error) {
	applyEnumColumns(row, ctx.enumColumns(parent.Columns))
	return row, computeVirtual(ctx, virtual, row)
}

func compileGenerated(ctx *Context, tbl *catalog.Table, cols []catalog.Column) (generatedCols, error) {
	var out generatedCols
	var cat catalog.Catalog
	over := catalog.Table{}
	if tbl != nil {
		over.OID, over.Name, over.Schema, over.DBOid = tbl.OID, tbl.Name, tbl.Schema, tbl.DBOid
	}
	over.Columns = cols
	for i := range cols {
		if cols[i].GeneratedExpr == "" || cols[i].Dropped {
			continue
		}
		if cat == nil && ctx.Catalog != nil {
			cat = storedPlanCatalog(ctx)
		}
		e, err := optimizer.VirtualColumnExpr(cat, &over, i)
		if err != nil {
			return out, err
		}
		out.cols = append(out.cols, generatedCol{i, e})
	}
	if len(out.cols) > 0 {
		out.enums = ctx.enumColumns(cols)
	}
	return out, nil
}

// fillMissingDefaults computes the DEFAULT of each column with missing[i] set
// (slot_fill_defaults of the apply worker, rewriteTargetListIU elsewhere). A
// column without a DEFAULT keeps its value.
func fillMissingDefaults(ctx *Context, tbl *catalog.Table, row Row, missing []bool) error {
	cols, filled := tbl.Columns, make([]bool, len(row))
	any := false
	for i := range cols {
		if i >= len(missing) || !missing[i] {
			continue
		}
		def := optimizer.ColumnDefault(ctx.Catalog, tbl, i)
		if def == nil {
			continue
		}
		e, ok := ctx.columnDefaults[def]
		if !ok {
			var err error
			if e, err = optimizer.ResolveColumnDefault(def, storedPlanCatalog(ctx)); err != nil {
				return err
			}
			if ctx.columnDefaults == nil {
				ctx.columnDefaults = map[parser.Expr]optimizer.Expr{}
			}
			ctx.columnDefaults[def] = e
		}
		v, err := evalExprSlot(e, nil, ctx)
		if err != nil {
			return err
		}
		row[i] = v.MaterializeArena()
		filled[i], any = true, true
	}
	if !any {
		return nil
	}
	return coerceRowForConstraintChecks(cols, row, func(i int) bool { return filled[i] }, ctx, 0)
}

// generatedExprCache maps the TEXT of an expression to the parsed one.
//
// It is fixed by a definition in the catalog, and the readers do not change the
// tree. The key set is bounded by the schema.
var generatedExprCache sync.Map // string -> parser.Expr

func generatedExprAST(exprStr string) (parser.Expr, error) {
	if v, ok := generatedExprCache.Load(exprStr); ok {
		return v.(parser.Expr), nil
	}
	// Wrap in SELECT so the parser can produce a full statement.
	stmts, err := parser.Parse("SELECT " + exprStr)
	if err != nil {
		return nil, fmt.Errorf("generated column expr parse: %w", err)
	}
	if len(stmts) == 0 {
		return nil, fmt.Errorf("generated column expr: empty")
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok || len(sel.Targets) == 0 {
		return nil, fmt.Errorf("generated column expr: not a select")
	}
	expr := sel.Targets[0].Expr
	generatedExprCache.Store(exprStr, expr)
	return expr, nil
}
