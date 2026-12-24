package optimizer

import (
	"slices"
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
	if t := ExprType(e); catalog.TypeNameToOID(strings.ToLower(t.Name)) != catalog.TypeNameToOID(strings.ToLower(col.Type.Name)) || t.IsArray != col.Type.IsArray {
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

// assignedVirtual is VirtualColumnExpr with the coercion to the length or
// precision of the column.
func assignedVirtual(cat catalog.Catalog, tbl *catalog.Table, i int) (Expr, error) {
	e, err := VirtualColumnExpr(cat, tbl, i)
	if col := &tbl.Columns[i]; err == nil && len(col.Type.Args) > 0 {
		target := strings.ToLower(col.Type.Name)
		c := &CastExpr{Operand: e, TargetType: target, SourceType: target, Typmod: encodeTypmod(target, col.Type.Args), Assigned: col}
		if col.Type.IsArray {
			c.TargetType, c.SourceType = target+"[]", target+"[]"
		}
		e = c
	}
	return e, err
}

// readThrough is child, a foreign table, with the expressions that parent has for
// its virtual columns: the scan of a foreign table computes them itself.
func readThrough(parent, child *catalog.Table) *catalog.Table {
	if child.ForeignServerName == "" || child == parent {
		return child
	}
	out := child
	for _, c := range parent.Columns {
		at := memberColumn(child, c)
		if at < 0 || !isVirtual(&c) || child.Columns[at].GeneratedExpr == c.GeneratedExpr {
			continue
		}
		if out == child {
			copied := *child
			copied.Columns = slices.Clone(child.Columns)
			out = &copied
		}
		out.Columns[at].GeneratedExpr = c.GeneratedExpr
	}
	return out
}

// virtualMember marks the projection of a child table that has virtual columns
// of its parent.
type virtualMember struct {
	parent  *catalog.Table
	alias   string
	renamed bool // the item has column names of its own
	at      []int
}

// dropUnusedVirtual makes NULL of the virtual columns of parents that the query
// does not read: PostgreSQL computes them where they are read, and one that is
// not read cannot fail.
func dropUnusedVirtual(from Node, need func() *foreignNeed) {
	seen := map[Node]bool{}
	var walk func(Node)
	walk = func(n Node) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if _, ok := n.(*CTEScan); ok {
			return
		}
		if p, ok := n.(*Project); ok && p.virtual != nil {
			v := p.virtual
			as := &ForeignScan{Table: v.parent, Alias: v.alias, schema: p.schema, renamed: v.renamed}
			as.setNeed(need())
			read := as.need.columns(as, nil)
			for _, i := range v.at {
				if !read[i] {
					p.Targets[i] = &NullConst{pos: p.pos, Type: p.schema[i].Type}
				}
			}
			p.virtual = nil
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(from)
}

// VirtualColumnsThrough returns the virtual columns of parent that child computes
// in another way. A row of child that is read through parent has the values of
// parent's expressions.
func VirtualColumnsThrough(cat catalog.Catalog, parent *catalog.Table, child []catalog.Column) ([]VirtualColumn, error) {
	var out []VirtualColumn
	for i := range parent.Columns {
		c := &parent.Columns[i]
		if !isVirtual(c) || slices.ContainsFunc(child, func(o catalog.Column) bool {
			return !o.Dropped && o.Name == c.Name && o.GeneratedVirtual && o.GeneratedExpr == c.GeneratedExpr
		}) {
			continue
		}
		e, err := assignedVirtual(cat, parent, i)
		if err != nil {
			return nil, err
		}
		out = append(out, VirtualColumn{i, e})
	}
	return out, nil
}

// virtualColumnsIn returns the virtual columns that are among used.
func virtualColumnsIn(cat catalog.Catalog, tbl *catalog.Table, used []bool) ([]VirtualColumn, error) {
	var out []VirtualColumn
	for i := range tbl.Columns {
		if i >= len(used) || !used[i] || !isVirtual(&tbl.Columns[i]) {
			continue
		}
		e, err := assignedVirtual(cat, tbl, i)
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
