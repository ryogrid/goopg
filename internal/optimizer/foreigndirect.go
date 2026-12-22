package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// UPDATE and DELETE over joins of foreign tables that the server computes.

// ForeignDirect is an UPDATE or DELETE that a wrapper is asked to run as one
// remote statement.
type ForeignDirect struct {
	// Scan is the planned scan of the target, or of its join with other tables.
	Scan *ForeignScan
	// Values are the new values of the target's SetColumns, in the coordinates of
	// the conditions of Scan.
	Values []Expr
	// Joined are the columns of a join that RETURNING reads, in the order it
	// names them. The rows the wrapper returns then are those of Table.
	Joined []ForeignReturned
	Table  *catalog.Table

	relCols []foreignRelCol
}

// ForeignReturned is an output column of a join, and its place in a row for
// RETURNING. Ref is the column in the coordinates of the join's conditions.
type ForeignReturned struct {
	Ref   Expr
	Place int
}

// scan is the scan that runs the command.
func (d *ForeignDirect) scan(t *ForeignTarget) *ForeignScan {
	n := *d.Scan
	n.Operation = t.Op
	if d.Table != nil {
		n.Table, n.relCols, n.schema, n.Needed, n.Above = d.Table, d.relCols, nil, nil, nil
		for _, c := range d.Table.Columns {
			n.schema = append(n.schema, SchemaColumn{Name: c.Name, Type: c.Type})
		}
	}
	return &n
}

// directJoin is directScan for the join scan with the subplan's target list p.
func (t *ForeignTarget) directJoin(p *Project, scan *ForeignScan) *ForeignDirect {
	c := scan.ctx
	at := slices.IndexFunc(scan.Rels, func(r *ForeignScan) bool { return r.target })
	if c == nil || c.Join == nil || at < 0 {
		return nil
	}
	target := scan.Rels[at]
	d := &ForeignDirect{Scan: scan}
	for _, e := range p.Targets[:len(t.SetColumns)] {
		moved, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
			if cr, isCol := x.(*ColumnRef); isCol {
				return c.OutputRef(cr.Index)
			}
			return x
		}})
		if !ok {
			return nil
		}
		d.Values = append(d.Values, moved)
	}

	// A row for RETURNING has the target's columns, its ctid and Extras.
	n := len(t.Table.Columns)
	d.Table = &catalog.Table{ForeignServerName: scan.Table.ForeignServerName, DBOid: scan.Table.DBOid}
	from := make([]int, n+1, n+1+len(t.Extras)) // of each place, the column of scan
	for i := range from {
		from[i] = slices.Index(scan.relCols, foreignRelCol{target, i})
		col := catalog.Column{Name: "ctid", Type: catalog.Type{Name: "tid"}}
		if i < n {
			col = t.Table.Columns[i]
		}
		d.Table.Columns = append(d.Table.Columns, col)
		d.relCols = append(d.relCols, foreignRelCol{target, i})
	}
	for _, e := range p.Targets[len(p.Targets)-len(t.Extras):] {
		cr, ok := e.(*ColumnRef)
		if !ok || cr.Index < 0 || cr.Index >= len(scan.relCols) {
			return nil
		}
		from = append(from, cr.Index)
		d.Table.Columns = append(d.Table.Columns, scan.Table.Columns[cr.Index])
		d.relCols = append(d.relCols, scan.relCols[cr.Index])
	}
	for i := range d.Table.Columns {
		d.Table.Columns[i].Ordinal = i
	}
	for _, coord := range t.returnedOrder {
		place := coord
		if coord > n {
			place = n + 1 + slices.Index(t.Extras, coord)
		}
		if from[place] < 0 {
			return nil
		}
		d.Joined = append(d.Joined, ForeignReturned{Ref: c.OutputRef(from[place]), Place: place})
	}
	return d
}

// setReturnedOrder lists the columns in the order they are written, as
// build_remote_returning does but for a whole row of the target.
func (t *ForeignTarget) setReturnedOrder(returning []Expr) {
	n := len(t.Table.Columns)
	wanted := func(i int) bool { return i <= n && t.Returned[i] || slices.Contains(t.Extras, i) }
	add := func(i int) {
		if wanted(i) && !slices.Contains(t.returnedOrder, i) {
			t.returnedOrder = append(t.returnedOrder, i)
		}
	}
	for _, e := range returning {
		walkForeignExpr(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok {
				add(cr.Index)
			}
		})
	}
	for i := 0; i < t.Width; i++ {
		add(i)
	}
}

// onlyInnerJoins reports whether c is a table, or made of such by inner joins.
// The server cannot lock the target of a command on the nullable side of an outer
// join, and PostgreSQL sends no semi join: a row mark reads its inner side.
func (c *FdwRelContext) onlyInnerJoins() bool {
	return c.Join == nil || c.Join.Type == parser.JoinInner && c.Join.Outer.onlyInnerJoins() && c.Join.Inner.onlyInnerJoins()
}

// targetJoinsSafe reports whether the joins of an UPDATE's or DELETE's target
// can be left to the server; from is the FROM list of its subplan. goopg plans
// some outer joins and pulled-up subqueries wrongly, also of local tables ("Joins
// of the target" in docs/design/postgres-fdw/06-executor-and-dml.md). Nothing is
// sent for such shapes, as a wrong row would be changed.
func targetJoinsSafe(from Node, ctx *resolveContext) bool {
	if len(ctx.pulledDerived) > 0 {
		return false
	}
	safe := true
	forEachPlanNodeDeep(from, func(n Node) {
		if j, ok := n.(*Join); ok && j.Type != JoinTypeInner && j.Type != JoinTypeCross {
			safe = false
		}
		if scan, ok := n.(*ForeignScan); ok && scan.Planned {
			safe = false // of a subquery
		}
	})
	return safe
}
