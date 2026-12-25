package postgresfdw

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/rexpr"
)

// A restriction of the relation as PostgreSQL's planner hands it to the wrapper.
// Several can come from one goopg expression, and one that follows from an
// equivalence class from several.
type clause struct {
	node rexpr.Node
	from []int // the goopg conjuncts that hold if this and its siblings do
}

// restrictions resolves the conjuncts of a base relation. unresolved lists the
// ones without a certain meaning.
func (p *relPrivate) restrictions(conds []optimizer.Expr) (clauses []clause, unresolved []int) {
	for i, e := range conds {
		nodes, reason := p.scope.ResolveQual(e)
		if reason != "" {
			unresolved = append(unresolved, i)
			continue
		}
		for _, n := range nodes {
			clauses = append(clauses, clause{n, []int{i}})
		}
	}
	return p.equivalences(clauses), unresolved
}

// eqClass is an EquivalenceClass of one relation's restrictions.
type eqClass struct {
	op      *rexpr.OpExpr // the operator, taken from the first source
	members []rexpr.Node
	sources []clause
}

// equivalences is what process_equivalence and generate_base_implied_equalities
// make of the equalities in a relation's restrictions: they move behind the
// others, and are replaced by those that connect the members of their classes
// in the simplest way. X = X becomes X IS NOT NULL.
func (p *relPrivate) equivalences(clauses []clause) []clause {
	var out []clause
	var classes []*eqClass
	for _, c := range clauses {
		op := p.mergeClause(c.node)
		if op == nil {
			out = append(out, c)
			continue
		}
		left, right := op.Args[0], op.Args[1]
		if rexpr.Equal(left, right) {
			if f := p.cat.Proc(op.Func); f != nil && f.Strict {
				c.node = &rexpr.NullTest{Base: rexpr.Base{TypeOID: boolOID, TypeMod: -1}, Arg: left}
			}
			out = append(out, c)
			continue
		}
		left, right = canonicalMember(left, op.InColl), canonicalMember(right, op.InColl)
		find := func(n rexpr.Node) int {
			return slices.IndexFunc(classes, func(ec *eqClass) bool {
				return ec.op.Op == op.Op && ec.op.InColl == op.InColl &&
					slices.ContainsFunc(ec.members, func(m rexpr.Node) bool { return rexpr.Equal(m, n) })
			})
		}
		l, r := find(left), find(right)
		switch {
		case l >= 0 && r >= 0:
			ec := classes[l]
			ec.sources = append(ec.sources, c)
			if l != r {
				ec.members = append(ec.members, classes[r].members...)
				ec.sources = append(ec.sources, classes[r].sources...)
				classes = slices.Delete(classes, r, r+1)
			}
		case l >= 0:
			classes[l].members, classes[l].sources = append(classes[l].members, right), append(classes[l].sources, c)
		case r >= 0:
			classes[r].members, classes[r].sources = append(classes[r].members, left), append(classes[r].sources, c)
		default:
			classes = append(classes, &eqClass{op: op, members: []rexpr.Node{left, right}, sources: []clause{c}})
		}
	}
	for _, ec := range classes {
		out = append(out, p.impliedEqualities(ec)...)
	}
	return out
}

// mergeClause returns the clause as an operator call if it can be the source of
// an equivalence class (check_mergejoinable).
func (p *relPrivate) mergeClause(n rexpr.Node) *rexpr.OpExpr {
	op, ok := n.(*rexpr.OpExpr)
	if !ok || len(op.Args) != 2 {
		return nil
	}
	if o := p.cat.Oper(op.Op); o == nil || !o.CanMerge || !p.hasVar(op) || containVolatileFunctions(p.cat, op) {
		return nil
	}
	return op
}

func (p *relPrivate) hasVar(n rexpr.Node) bool {
	found := false
	rexpr.Walk(n, func(c rexpr.Node) bool {
		if v, ok := c.(*rexpr.Var); ok && p.rel.scanRel().member(v.RTIndex) {
			found = true
		}
		return !found
	})
	return found
}

// canonicalMember is canonicalize_ec_expression, as far as it is about the
// collation: a member shows the one its class compares with.
func canonicalMember(n rexpr.Node, coll uint32) rexpr.Node {
	if n.Coll() == coll {
		return n
	}
	b := rexpr.Base{TypeOID: n.Type(), TypeMod: n.Typmod(), Collation: coll}
	if c, ok := n.(*rexpr.Const); ok {
		cp := *c
		cp.Base = b
		return &cp
	}
	return &rexpr.RelabelType{Base: b, Arg: n, Format: rexpr.ImplicitCast}
}

func (p *relPrivate) impliedEqualities(ec *eqClass) []clause {
	constAt := -1
	for i, m := range ec.members {
		if p.hasVar(m) {
			continue
		}
		if _, ok := m.(*rexpr.Const); ok {
			constAt = i
			break
		}
		if constAt < 0 {
			constAt = i
		}
	}
	// One clause says it all. The same is done if the implied clauses could not
	// be written down.
	if constAt >= 0 && len(ec.sources) == 1 && len(ec.members) == 2 {
		return ec.sources
	}
	var from []int
	for _, s := range ec.sources {
		from = append(from, s.from...)
	}
	slices.Sort(from)
	from = slices.Compact(from)
	var out []clause
	add := func(l, r rexpr.Node) bool {
		// A constant can have been folded for a type it does not show.
		if l.Type() != ec.op.Args[0].Type() || r.Type() != ec.op.Args[1].Type() {
			return false
		}
		op := *ec.op
		op.Args = []rexpr.Node{l, r}
		out = append(out, clause{&op, from})
		return true
	}
	ok := true
	if constAt >= 0 {
		for i, m := range ec.members {
			if i != constAt && ok {
				ok = p.hasVar(m) && add(m, ec.members[constAt])
			}
		}
	} else {
		for i := 1; i < len(ec.members) && ok; i++ {
			ok = add(ec.members[i-1], ec.members[i])
		}
	}
	if !ok {
		return ec.sources
	}
	return out
}

// classify splits the restrictions into those for the server and those for
// goopg, the latter as indexes into the relation's conjuncts.
//
// It also adds up what the evaluation costs, in cpu_operator_cost, of all and of
// the local ones; goopg's planner knows no costs of functions.
func (p *relPrivate) classify(c *optimizer.FdwRelContext) (remote []rexpr.Node, local []int) {
	clauses, local := p.restrictions(c.Restrict)
	for _, i := range local {
		ops := 1.0
		if unit := c.Env.Settings.CPUOperatorCost; unit > 0 {
			start, cost := c.QualCost(c.Restrict[i : i+1])
			ops = cost / unit
			p.restrictStart += start
			p.localStart += start
		}
		p.restrictOps += ops
		p.localOps += ops
	}
	for _, c := range clauses {
		cost := qualCost(p.cat, c.node)
		p.restrictOps += cost
		// A condition without a column is a one-time filter upstream.
		if p.hasVar(c.node) && IsForeignExpr(p.cat, p.rel, c.node) {
			remote = append(remote, c.node)
		} else {
			local = append(local, c.from...)
			p.localOps += cost
		}
	}
	slices.Sort(local)
	return remote, slices.Compact(local)
}

// addLocalCond adds a condition of a join or a grouping that is checked here.
func (p *relPrivate) addLocalCond(c *optimizer.FdwRelContext, e optimizer.Expr) {
	p.localConds = append(p.localConds, e)
	if unit := c.Env.Settings.CPUOperatorCost; unit > 0 {
		start, cost := c.QualCost([]optimizer.Expr{e})
		p.localOps += cost / unit
		p.localStart += start
	}
}

// orderQuals is order_qual_clauses: cheap conditions first.
func orderQuals(cat *rexpr.Catalog, quals []rexpr.Node) []rexpr.Node {
	out := slices.Clone(quals)
	slices.SortStableFunc(out, func(a, b rexpr.Node) int {
		switch x, y := qualCost(cat, a), qualCost(cat, b); {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	return out
}

// qualCost is cost_qual_eval_walker's per-tuple cost in units of
// cpu_operator_cost.
func qualCost(cat *rexpr.Catalog, n rexpr.Node) float64 {
	cost := 0.0
	proc := func(oid uint32) float64 {
		if p := cat.Proc(oid); p != nil {
			return p.Cost
		}
		return 1
	}
	rexpr.Walk(n, func(c rexpr.Node) bool {
		switch x := c.(type) {
		case *rexpr.FuncExpr:
			cost += proc(x.Func)
		case *rexpr.OpExpr:
			cost += proc(x.Func)
		case *rexpr.DistinctExpr:
			cost += proc(x.Func)
		case *rexpr.ScalarArrayOpExpr:
			cost += proc(x.Func) * arrayLength(x.Args[1]) * 0.5
		case *rexpr.CoerceViaIO:
			cost += 2
		case *rexpr.Other:
			cost++
		}
		return true
	})
	return cost
}

// arrayLength is estimate_array_length.
func arrayLength(n rexpr.Node) float64 {
	switch x := rexpr.StripImplicitCoercions(n).(type) {
	case *rexpr.ArrayExpr:
		return float64(len(x.Elems))
	case *rexpr.Const:
		if !x.IsNull && strings.Trim(x.Value, "{}") != "" {
			return float64(1 + strings.Count(x.Value, ","))
		}
		return 0
	}
	return 10
}
