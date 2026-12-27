package optimizer

import (
	"fmt"
	"reflect"
	"slices"
)

// A nested loop that binds a parameter pushes its outer row on the executor's
// stack of outer rows, so whatever runs on its inner side sees one more level
// than it did where it was planned. PostgreSQL has no such step: correlation is
// a Param since SS_replace_correlation_vars, and replace_nestloop_params
// (createplan.c) makes other Params for the outer side. Here both are
// OuterColumnRefs, and moveBelowParamLoop keeps them apart.

// nestLoopParamLevel marks a reference to the outer row of the loop that is
// being built, until moveBelowParamLoop numbers all levels at once.
const nestLoopParamLevel = 0

// moveBelowParamLoop returns the inner side of a Join{Lateral} with its levels
// counted from below that join: the parameters outerParamKey made are level 1,
// and every reference that leaves the inner side is one level further out. Nodes
// on the way to a change are copied, all others are shared with n.
func moveBelowParamLoop(what string, n Node) Node {
	r := newPlanRewriter(raiseLevel)
	out := r.node(n, 0)
	if r.failed {
		panic(fmt.Sprintf("createPlan: %s: an expression below a parameterised nested loop is not enumerated in exprChildSlots", what))
	}
	return out
}

// raiseOuterRefs returns e with every reference that leaves it, also from
// inside a sublink's plan, one level further out.
func raiseOuterRefs(e Expr) (Expr, bool) {
	r := newPlanRewriter(raiseLevel)
	out := r.expr(e, 0)
	return out, !r.failed
}

func raiseLevel(n Expr, depth int) (Expr, bool) {
	if o, isOuter := n.(*OuterColumnRef); isOuter {
		switch {
		case o.Level == nestLoopParamLevel && depth == 0:
			o.Level = 1
			return o, true
		case o.Level > depth:
			o.Level++
			return o, true
		}
	}
	return n, false
}

// RaiseHostOuterRefs is raiseOuterRefs for EXPLAIN, which moves a join's clause to
// the inner scan's lines: the plans of sublinks stay the ones it has numbered.
func RaiseHostOuterRefs(e Expr) (Expr, bool) {
	return cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		if o, ok := n.(*OuterColumnRef); ok {
			o.Level++
		}
		return n
	}})
}

type levelKey struct {
	n     any // Node or Expr
	depth int
}

// planRewriter applies on to every expression of a plan, of each node kind and
// also inside sublinks. It copies what lies on the way to a change and shares the
// rest. depth counts the levels between an expression and the plan it started
// with: outer references up to depth are bound on the way. on gets a copy it may
// change, with its children done, and reports whether it did.
type planRewriter struct {
	on func(n Expr, depth int) (Expr, bool)
	// sublink, if set, sees each sublink before its plan is visited. done
	// leaves that plan alone.
	sublink func(n Expr, depth int) (done, changed bool)
	// leaveCTE is asked about each CTE scan, whose plan all references to the
	// CTE share: true leaves it alone.
	leaveCTE func(n *CTEScan, depth int) bool
	// node1, if set, replaces a node whose children are done.
	node1 func(n Node) Node
	// flat takes the plans of sublinks for plans of the same level, so that what
	// two levels share stays shared.
	flat   bool
	seen     map[levelKey]any
	failed   bool
}

func newPlanRewriter(on func(Expr, int) (Expr, bool)) *planRewriter {
	return &planRewriter{on: on, seen: map[levelKey]any{}}
}

func (r *planRewriter) node(n Node, depth int) Node {
	if n == nil {
		return nil
	}
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return n
	}
	if cte, ok := n.(*CTEScan); ok && r.leaveCTE != nil && r.leaveCTE(cte, depth) {
		return n
	}
	if r.flat {
		depth = 0
	}
	key := levelKey{n, depth}
	if out, ok := r.seen[key]; ok {
		return out.(Node)
	}
	cp := reflect.New(v.Elem().Type())
	cp.Elem().Set(v.Elem())
	changed := false
	if j, ok := n.(*Join); ok && j.Lateral {
		c := cp.Interface().(*Join)
		c.Right = r.node(j.Right, depth+1)
		changed = c.Right != j.Right
		right := cp.Elem().FieldByName("Right")
		kept := right.Interface()
		right.SetZero()
		changed = r.fields(cp.Elem(), depth) || changed
		right.Set(reflect.ValueOf(kept))
	} else {
		changed = r.fields(cp.Elem(), depth)
	}
	// The unexported parts, which reflection does not set.
	switch x := cp.Interface().(type) {
	case *Project:
		keys := slices.Clone(x.orderBy)
		for i := range keys {
			if e := r.expr(keys[i].Expr, depth); e != keys[i].Expr {
				keys[i].Expr = e
				x.orderBy, changed = keys, true
			}
		}
	case *SeqScan:
		if ts := x.TableSample; ts != nil {
			own := false
			x.TableSample, _ = ts.rewrite(func(e Expr) (Expr, error) {
				out := r.expr(e, depth)
				own = own || out != e
				return out, nil
			})
			if changed = changed || own; !own {
				x.TableSample = ts
			}
		}
	case *WindowAgg:
		if es, ch := r.exprs(x.partition, depth); ch {
			x.partition, changed = es, true
		}
	case *ForeignScan:
		fs := x
		if es, ch := r.exprs(fs.recheck, depth); ch {
			fs.recheck, changed = es, true
		}
		if lj := r.node(fs.localJoin, depth); lj != fs.localJoin {
			fs.localJoin, changed = lj, true
		}
		if c := r.foreignContext(fs.ctx, depth); c != fs.ctx {
			fs.ctx, changed = c, true
		}
	}
	out := n
	if changed {
		out = cp.Interface().(Node)
	}
	if r.node1 != nil {
		out = r.node1(out)
	}
	r.seen[key] = out
	return out
}

func (r *planRewriter) exprs(es []Expr, depth int) ([]Expr, bool) {
	out, changed := make([]Expr, len(es)), false
	for i, e := range es {
		out[i] = r.expr(e, depth)
		changed = changed || out[i] != e
	}
	if !changed {
		return es, false
	}
	return out, true
}

// foreignContext rewrites the conditions that a scan was planned with: a join with
// foreign tables of the query around it is planned from them.
func (r *planRewriter) foreignContext(c *FdwRelContext, depth int) *FdwRelContext {
	if c == nil || c.Upper != nil {
		return c
	}
	cp := *c
	var changed bool
	cp.Restrict, changed = r.exprs(c.Restrict, depth)
	if j := c.Join; j != nil {
		join := *j
		on, onChanged := r.exprs(j.On, depth)
		filters, filtersChanged := r.exprs(j.Filters, depth)
		join.On, join.Filters = on, filters
		join.Outer, join.Inner = r.foreignContext(j.Outer, depth), r.foreignContext(j.Inner, depth)
		if onChanged || filtersChanged || join.Outer != j.Outer || join.Inner != j.Inner {
			cp.Join, changed = &join, true
		}
	}
	if !changed {
		return c
	}
	return &cp
}

// fields replaces the plans and expressions in the exported fields of the
// struct v, which the caller owns.
func (r *planRewriter) fields(v reflect.Value, depth int) bool {
	changed := false
	for i := 0; i < v.NumField(); i++ {
		if f := v.Field(i); f.CanSet() && r.value(f, depth) {
			changed = true
		}
	}
	return changed
}

func (r *planRewriter) value(f reflect.Value, depth int) bool {
	switch {
	case !carriesExprs(f.Type()):
		return false
	case f.Type() == nodeIfaceType, f.Type() == exprIfaceType:
		if f.IsNil() {
			return false
		}
		var out any
		if f.Type() == nodeIfaceType {
			out = r.node(f.Interface().(Node), depth)
		} else {
			out = r.expr(f.Interface().(Expr), depth)
		}
		if out == f.Interface() {
			return false
		}
		f.Set(reflect.ValueOf(out))
		return true
	case f.Kind() == reflect.Pointer:
		if f.IsNil() {
			return false
		}
		var out any
		if n, ok := f.Interface().(Node); ok {
			out = r.node(n, depth)
		} else if e, ok := f.Interface().(Expr); ok {
			out = r.expr(e, depth)
		}
		if out == nil || out == f.Interface() {
			return false
		}
		f.Set(reflect.ValueOf(out))
		return true
	case f.Kind() == reflect.Slice:
		cp := reflect.MakeSlice(f.Type(), f.Len(), f.Len())
		reflect.Copy(cp, f)
		changed := false
		for i := 0; i < cp.Len(); i++ {
			changed = r.value(cp.Index(i), depth) || changed
		}
		if changed {
			f.Set(cp)
		}
		return changed
	default: // a struct held by value, like SortKey
		return r.fields(f, depth)
	}
}

func (r *planRewriter) expr(e Expr, depth int) Expr {
	if e == nil {
		return nil
	}
	if r.flat {
		depth = 0
	}
	key := levelKey{e, depth}
	if out, ok := r.seen[key]; ok {
		return out.(Expr) // a join's LeftKey is HashKeys[0].Left
	}
	changed := false
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		done := false
		if r.sublink != nil {
			var ch bool
			done, ch = r.sublink(n, depth)
			changed = changed || ch
		}
		var buf [4]exprSlot
		slots, _ := exprChildSlots(buf[:0], n)
		for _, s := range slots {
			if done {
				break
			}
			switch s.kind {
			case slotInnerPlan:
				if p := r.node(*s.plan, depth+1); p != *s.plan {
					*s.plan, changed = p, true
				}
			case slotSubqRow:
				if row := *s.row; row != nil {
					if p := r.node(row.Plan, depth+1); p != row.Plan {
						cp := *row
						cp.Plan = p
						*s.row, changed = &cp, true
					}
				}
			}
		}
		out, ch := r.on(n, depth)
		changed = changed || ch
		return out
	}})
	if !ok {
		r.failed = true
		return e
	}
	if !changed {
		out = e
	}
	r.seen[key] = out
	return out
}

var (
	exprIfaceType = reflect.TypeOf((*Expr)(nil)).Elem()
	optimizerPkg  = reflect.TypeOf(Join{}).PkgPath()
)

// carriesExprs reports whether a plan node's field of type t holds plans or
// expressions of the plan. Pointers to anything else (tables, special joins,
// paths) are not followed.
func carriesExprs(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface:
		return t == nodeIfaceType || t == exprIfaceType
	case reflect.Pointer:
		return t.Implements(nodeIfaceType) || t.Implements(exprIfaceType)
	case reflect.Slice:
		return carriesExprs(t.Elem())
	case reflect.Struct:
		if t.PkgPath() != optimizerPkg {
			return false
		}
		for i := 0; i < t.NumField(); i++ {
			if f := t.Field(i); f.IsExported() && carriesExprs(f.Type) {
				return true
			}
		}
	}
	return false
}
