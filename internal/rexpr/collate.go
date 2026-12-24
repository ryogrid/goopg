package rexpr

// Collation assignment, after parse_collate.c.

import "github.com/goopg/goopg/internal/parser/parsefunc"

type collStrength uint8

const (
	collateNone collStrength = iota
	collateImplicit
	collateConflict
	collateExplicit
)

type collState struct {
	coll     uint32
	strength collStrength
}

// merge is merge_collation_state.
func (s *collState) merge(o collState) {
	if o.strength > s.strength {
		*s = o
		return
	}
	if o.strength != s.strength || o.coll == s.coll {
		return
	}
	switch o.strength {
	case collateImplicit:
		if s.coll == parsefunc.DefaultCollationOID {
			s.coll = o.coll
		} else if o.coll != parsefunc.DefaultCollationOID {
			s.strength = collateConflict
		}
	case collateExplicit:
		parsefunc.Fail("collation mismatch between explicit collations")
	}
}

// assignCollations is assign_expr_collations: it sets the collation and input
// collation of n and everything below it. CaseTestExpr nodes got theirs when
// the CASE was built.
func (c *Catalog) assignCollations(n Node) {
	var st collState
	c.assignCollationsWalker(n, &st)
}

func (c *Catalog) assignCollationsWalker(n Node, ctx *collState) {
	if n == nil {
		return
	}
	var loc, own collState
	switch x := n.(type) {
	case *CollateExpr:
		c.assignCollationsWalker(x.Arg, &loc)
		ctx.merge(collState{x.Collation, collateExplicit})
		return
	case *Var, *Const, *Param, *CaseTestExpr:
		if n.Coll() != 0 {
			own = collState{n.Coll(), collateImplicit}
		}
		ctx.merge(own)
		return
	case *Aggref:
		c.assignAggregateCollations(x, &loc)
		c.assignCollations(x.Filter)
	case *CaseExpr:
		// The test argument's collation was assigned while the WHENs were
		// built and does not contribute.
		for _, w := range x.Whens {
			c.assignCollationsWalker(w.Cond, &loc)
			c.assignCollationsWalker(w.Result, &loc)
		}
		c.assignCollationsWalker(x.Default, &loc)
	case *SubscriptingRef:
		c.assignList(x.Upper)
		c.assignList(x.Lower)
		c.assignCollationsWalker(x.Expr, &loc)
	default:
		for _, ch := range Children(n) {
			c.assignCollationsWalker(ch, &loc)
		}
	}
	if tc := c.TypCollation(n.Type()); tc != 0 {
		if loc.strength > collateNone {
			own = loc
		} else {
			own = collState{tc, collateImplicit}
		}
	}
	coll, inColl := own.coll, loc.coll
	if own.strength == collateConflict {
		coll = 0
	}
	if loc.strength == collateConflict {
		inColl = 0
	}
	setCollation(n, coll, inColl)
	ctx.merge(own)
}

func (c *Catalog) assignList(ns []Node) {
	var st collState
	for _, n := range ns {
		c.assignCollationsWalker(n, &st)
	}
}

func (c *Catalog) assignTargetEntry(t TargetEntry, ctx *collState) {
	var loc collState
	c.assignCollationsWalker(t.Expr, &loc)
	if loc.strength == collateConflict && t.Ref != 0 {
		parsefunc.Fail("collation mismatch between implicit collations")
	}
	ctx.merge(loc)
}

// assignAggregateCollations is assign_aggregate_collations,
// assign_ordered_set_collations and assign_hypothetical_collations.
func (c *Catalog) assignAggregateCollations(a *Aggref, ctx *collState) {
	mergeSort := true
	if a.Kind != 'n' {
		p := c.Proc(a.Func)
		mergeSort = len(a.Args) == 1 && p != nil && p.Variadic == 0
		if a.Kind == 'h' {
			c.assignHypotheticalCollations(a, ctx, mergeSort)
			return
		}
		var direct collState
		for _, d := range a.DirectArgs {
			c.assignCollationsWalker(d, &direct)
		}
		ctx.merge(direct)
	}
	for _, t := range a.Args {
		if t.Junk || !mergeSort {
			var own collState
			c.assignTargetEntry(t, &own)
		} else {
			c.assignTargetEntry(t, ctx)
		}
	}
}

func (c *Catalog) assignHypotheticalCollations(a *Aggref, ctx *collState, mergeSort bool) {
	extra := len(a.DirectArgs) - len(a.Args)
	for _, d := range a.DirectArgs[:extra] {
		c.assignCollationsWalker(d, ctx)
	}
	for i := range a.Args {
		var pair collState
		t := &a.Args[i]
		c.assignCollationsWalker(a.DirectArgs[extra+i], &pair)
		c.assignCollationsWalker(t.Expr, &pair)
		if pair.strength == collateConflict {
			parsefunc.Fail("collation mismatch between implicit collations")
		}
		if pair.coll != 0 && pair.coll != t.Expr.Coll() {
			t.Expr = &RelabelType{Base: Base{TypeOID: t.Expr.Type(), TypeMod: t.Expr.Typmod(), Collation: pair.coll}, Arg: t.Expr, Format: ImplicitCast}
		}
		if mergeSort {
			ctx.merge(pair)
		}
	}
}

func setCollation(n Node, coll, inColl uint32) {
	switch x := n.(type) {
	case *FuncExpr:
		x.Collation, x.InColl = coll, inColl
	case *OpExpr:
		x.Collation, x.InColl = coll, inColl
	case *DistinctExpr:
		x.Collation, x.InColl = coll, inColl
	case *ScalarArrayOpExpr:
		x.InColl = inColl
	case *RelabelType:
		x.Collation = coll
	case *CoerceViaIO:
		x.Collation = coll
	case *CaseExpr:
		x.Collation = coll
	case *ArrayExpr:
		x.Collation = coll
	case *SubscriptingRef:
		x.Collation = coll
	case *Aggref:
		x.Collation, x.InColl = coll, inColl
	case *Other:
		x.Collation = coll
	}
}
