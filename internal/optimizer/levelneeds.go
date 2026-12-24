package optimizer

import (
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// needCollector collects the references of one query level for a foreignNeed. A
// column counts for the relation that it resolves to, that of a pulled-up subquery
// for the columns it stands for, and one of another level for none. What does not
// resolve here, the name of an output column or of a relation, is
// kept as written: it counts for every relation that has the name.
type needCollector struct {
	ctx *resolveContext
	// left is the scope of the items before a pulled-up LATERAL subquery, which
	// is part of the same level.
	left *resolveContext
}

// relationKey is the qualifier of a resolved reference. No name can be equal.
func relationKey(sourceIdx int16) string { return "\x00" + strconv.Itoa(int(sourceIdx)) }

func (n *ForeignScan) setNeed(need *foreignNeed) {
	n.need, n.needKey = need, ""
	if len(n.schema) > 0 && n.schema[0].SourceTableIdx != 0 {
		n.needKey = relationKey(n.schema[0].SourceTableIdx)
	}
}

func (c *needCollector) collect(r *foreignRefs, v reflect.Value) (sublink bool) {
	if c == nil || c.ctx == nil || c.ctx.cat == nil || len(c.ctx.bindings) == 0 {
		return r.collect(v, false)
	}
	w := &aggWalker{cat: c.ctx.cat, ctx: c.ctx}
	w.enterQuery = func() { sublink = true }
	w.column = func(x *parser.ColumnRef) {
		nested := len(w.scopes) > 0
		if x.Column == "*" {
			if !nested || w.level(x) == len(w.scopes) {
				r.addStar(x.Table)
			}
			return
		}
		if nested {
			if l := w.level(x); l >= 0 && l < len(w.scopes) {
				r.addElsewhere(x)
				return
			}
		}
		c.column(r, x)
	}
	w.bareStar = func() {
		if len(w.scopes) == 0 {
			r.addStar("")
		}
	}
	if w.walk(v) != nil {
		// A misplaced aggregate, reported elsewhere, ended the walk early.
		return r.collect(v, false)
	}
	return sublink
}

// column adds a reference that is not one of a subquery's own.
func (c *needCollector) column(r *foreignRefs, x *parser.ColumnRef) {
	for _, ctx := range []*resolveContext{c.ctx, c.left} {
		if ctx == nil {
			continue
		}
		at := *x
		e, ok, err := resolveColumnRefAt(&at, ctx, 0)
		if err != nil {
			break
		}
		if !ok {
			if _, row, _ := resolveWholeRowAt(&at, ctx, 0); row && x.Table == "" {
				break
			}
			continue
		}
		var cols []*ColumnRef
		known := WalkExprHostScope(e, func(sub Expr) {
			if cr, ok := sub.(*ColumnRef); ok {
				cols = append(cols, cr)
			}
		})
		if !known || len(cols) == 0 || exprHasSublinkPlan(e) {
			break
		}
		for _, cr := range cols {
			if cr.SourceTableIdx == 0 {
				r.add(x.Table, x.Column)
				r.at = append(r.at, foreignRefPos{strings.ToLower(x.Column), x.Pos()})
				return
			}
		}
		for _, cr := range cols {
			r.add(relationKey(cr.SourceTableIdx), cr.Name)
			r.at = append(r.at, foreignRefPos{strings.ToLower(cr.Name), cr.Pos()})
		}
		return
	}
	r.add(x.Table, x.Column)
	r.at = append(r.at, foreignRefPos{strings.ToLower(x.Column), x.Pos()})
}

// addResolved adds the columns of e.
func (r *foreignRefs) addResolved(e Expr) {
	WalkExprHostScope(e, func(x Expr) {
		if c, ok := x.(*ColumnRef); ok {
			r.add(relationKey(c.SourceTableIdx), c.Name)
			r.at = append(r.at, foreignRefPos{strings.ToLower(c.Name), c.Pos()})
		}
	})
}

// usingReads are the conditions of the joins with USING in the FROM list. A join
// of which the relation of a column cannot be told is missing.
func (c *needCollector) usingReads() []usingRead {
	if c == nil || c.ctx == nil {
		return nil
	}
	var out []usingRead
	unknown := map[int]bool{}
	for i := range c.ctx.bindings {
		for _, u := range c.ctx.bindings[i].usingReads {
			for _, e := range []Expr{u.left, u.right} {
				walked := WalkExprHostScope(e, func(x Expr) {
					if cr, ok := x.(*ColumnRef); ok && cr.SourceTableIdx == 0 {
						unknown[u.pos] = true
					}
				})
				unknown[u.pos] = unknown[u.pos] || !walked
			}
			out = append(out, u)
		}
	}
	return slices.DeleteFunc(out, func(u usingRead) bool { return unknown[u.pos] })
}

// addElsewhere notes a reference to a column of another level.
func (r *foreignRefs) addElsewhere(x *parser.ColumnRef) {
	r.n++
	r.at = append(r.at, foreignRefPos{strings.ToLower(x.Column), x.Pos()})
}

func (r *foreignRefs) addStar(table string) {
	if r.whole == nil {
		r.whole = map[string]bool{}
	}
	table = strings.ToLower(table)
	r.whole[table] = true
	r.seq = append(r.seq, foreignRef{table, foreignRowRef})
	r.at = append(r.at, foreignRefPos{}) // never found again
}

// namesOutput reports whether e is the name of a column of the select list.
func namesOutput(e parser.Expr, targets []parser.ResTarget) bool {
	name, ok := e.(*parser.ColumnRef)
	return ok && name.Table == "" && slices.ContainsFunc(targets, func(t parser.ResTarget) bool {
		if t.Alias != "" {
			return strings.EqualFold(t.Alias, name.Column)
		}
		c, ok := t.Expr.(*parser.ColumnRef)
		return ok && strings.EqualFold(c.Column, name.Column)
	})
}
