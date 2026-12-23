package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// VirtualColumn is a virtual generated column of a foreign table, which is never
// the server's value (expand_virtual_generated_columns). goopg stores the virtual
// columns of its own tables.
type VirtualColumn struct {
	Index int
	Expr  Expr // in the table's coordinates
}

func isVirtual(c *catalog.Column) bool {
	return c.GeneratedVirtual && c.GeneratedExpr != "" && !c.Dropped
}

// VirtualColumnExpr is build_generation_expression for column i.
func VirtualColumnExpr(cat catalog.Catalog, tbl *catalog.Table, i int) (Expr, error) {
	col := &tbl.Columns[i]
	stmts, err := parser.Parse("SELECT " + col.GeneratedExpr)
	if err != nil {
		return nil, err
	}
	schema := make(Schema, len(tbl.Columns))
	for j, c := range tbl.Columns {
		schema[j] = SchemaColumn{Name: c.Name, Type: c.Type}
		if c.Dropped {
			schema[j].Name = ""
		}
	}
	e, err := resolveExpr(stmts[0].(*parser.SelectStmt).Targets[0].Expr, &resolveContext{table: tbl, schema: schema, cat: cat,
		bindings: []rangeBinding{{table: tbl, alias: tbl.Name}}})
	if err != nil {
		return nil, err
	}
	if t := ExprType(e); !strings.EqualFold(t.Name, col.Type.Name) || t.IsArray != col.Type.IsArray {
		// The length of char(n) is checked when the value is assigned: a cast to
		// char without one is a cast to char(1).
		target := strings.ToLower(col.Type.Name)
		if catalog.TypeNameToOID(target) == catalog.OIDBpChar {
			target = "bpchar"
		}
		if col.Type.IsArray {
			target += "[]"
		}
		source := t.Name
		if t.IsArray {
			source += "[]"
		}
		e = &CastExpr{Operand: e, TargetType: target, SourceType: source}
	}
	return e, nil
}

// virtualColumnsIn returns the virtual columns that are among used.
func virtualColumnsIn(cat catalog.Catalog, tbl *catalog.Table, used []bool) ([]VirtualColumn, error) {
	var out []VirtualColumn
	for i := range tbl.Columns {
		if i >= len(used) || !used[i] || !isVirtual(&tbl.Columns[i]) {
			continue
		}
		e, err := VirtualColumnExpr(cat, tbl, i)
		if err != nil {
			return nil, err
		}
		out = append(out, VirtualColumn{i, e})
	}
	return out, nil
}

// FetchedColumns replaces in used, a set of columns of the scanned table, the
// virtual ones by those they are computed from. PostgreSQL still fetches them if
// it needs a copy of the whole row.
func (c *FdwRelContext) FetchedColumns(used []bool) error {
	return fetchedColumns(c.Env.Cat, c.Scan.Table, used, c.wholeRow)
}

func fetchedColumns(cat catalog.Catalog, tbl *catalog.Table, used []bool, keep bool) error {
	virtual, err := virtualColumnsIn(cat, tbl, used)
	for _, v := range virtual {
		used[v.Index] = keep
		AddColumns([]Expr{v.Expr}, used)
	}
	return err
}
