package postgresfdw

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/rexpr"
)

// collateState is FDWCollateState: how far a collation can be traced to a
// column of the foreign relation.
type collateState uint8

const (
	collateNone   collateState = iota // not collatable, or default and not from a foreign column
	collateSafe                       // from a foreign column
	collateUnsafe                     // not default and from something else
)

type locCxt struct {
	collation uint32
	state     collateState
}

type exprWalker struct {
	cat    *rexpr.Catalog
	rel    *RelInfo
	relids []int
}

// ClassifyConditions is classifyConditions.
func ClassifyConditions(cat *rexpr.Catalog, rel *RelInfo, conds []rexpr.Node) (remote, local []rexpr.Node) {
	for _, c := range conds {
		if IsForeignExpr(cat, rel, c) {
			remote = append(remote, c)
		} else {
			local = append(local, c)
		}
	}
	return remote, local
}

// IsForeignExpr is is_foreign_expr: whether the remote server computes the same
// value for n as the local one.
func IsForeignExpr(cat *rexpr.Catalog, rel *RelInfo, n rexpr.Node) bool {
	w := exprWalker{cat: cat, rel: rel, relids: rel.scanRel().Relids()}
	var cxt locCxt
	if n == nil || !w.walk(n, &cxt, nil) || cxt.state == collateUnsafe {
		return false
	}
	return !ContainMutableFunctions(cat, n)
}

func (w *exprWalker) shippable(oid, class uint32) bool { return w.rel.Server.IsShippable(oid, class) }

// constShippable: a constant of a reg* type names an object, which the remote server
// must have as well.
func (w *exprWalker) constShippable(c *rexpr.Const) bool {
	if c.IsNull {
		return true
	}
	class := uint32(0)
	switch c.TypeOID {
	case catalog.OIDRegproc, catalog.OIDRegprocedure:
		class = ProcedureRelationID
	case catalog.OIDRegoper, catalog.OIDRegoperator:
		class = OperatorRelationID
	case catalog.OIDRegclass:
		class = RelationRelationID
	case catalog.OIDRegtype:
		class = TypeRelationID
	case catalog.OIDRegcollation:
		class = CollationRelationID
	case catalog.OIDRegconfig, catalog.OIDRegdictionary:
		// What initdb makes has no fixed OID, but it is on every server.
		if c.Object != 0 && c.Object < catalog.FirstNormalObjectId {
			return true
		}
		class = TSConfigRelationID
		if c.TypeOID == catalog.OIDRegdictionary {
			class = TSDictionaryRelationID
		}
	case catalog.OIDRegnamespace:
		class = NamespaceRelationID
	case catalog.OIDRegrole:
		class = AuthIDRelationID
	default:
		return true
	}
	if c.Object == 0 && c.Value != "-" {
		return false // whoever made the constant did not look up the name
	}
	return w.shippable(c.Object, class)
}

// derived is the state of a node whose collation comes from its inputs.
func derived(coll uint32, inner locCxt) collateState {
	switch {
	case coll == 0:
		return collateNone
	case inner.state == collateSafe && coll == inner.collation:
		return collateSafe
	case coll == parsefunc.DefaultCollationOID:
		return collateNone
	}
	return collateUnsafe
}

// inputOK checks a function's input collation: it must come from a foreign
// column.
func inputOK(inColl uint32, inner locCxt) bool {
	return inColl == 0 || inner.state == collateSafe && inColl == inner.collation
}

func untraced(coll uint32) collateState {
	if coll == 0 || coll == parsefunc.DefaultCollationOID {
		return collateNone
	}
	return collateUnsafe
}

func (w *exprWalker) walkList(ns []rexpr.Node, outer, caseArg *locCxt) bool {
	for _, n := range ns {
		if n != nil && !w.walk(n, outer, caseArg) {
			return false
		}
	}
	return true
}

// walk is foreign_expr_walker.
func (w *exprWalker) walk(n rexpr.Node, outer, caseArg *locCxt) bool {
	if n == nil {
		return true
	}
	var inner locCxt
	coll := n.Coll()
	state := collateNone
	switch x := n.(type) {
	case *rexpr.Var:
		if slices.Contains(w.relids, x.RTIndex) {
			if x.AttNo < 0 && x.AttNo != ctidAttNo {
				return false
			}
			if coll != 0 {
				state = collateSafe
			}
		} else {
			state = untraced(coll)
		}
	case *rexpr.Const:
		if !w.constShippable(x) {
			return false
		}
		state = untraced(coll)
	case *rexpr.Param:
		state = untraced(coll)
	case *rexpr.SubscriptingRef:
		var up, low locCxt
		if !w.walkList(x.Upper, &up, caseArg) || !w.walkList(x.Lower, &low, caseArg) || !w.walk(x.Expr, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.FuncExpr:
		if !w.shippable(x.Func, ProcedureRelationID) || !w.walkList(x.Args, &inner, caseArg) || !inputOK(x.InColl, inner) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.OpExpr:
		if !w.walkOp(x, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.DistinctExpr:
		if !w.walkOp(&x.OpExpr, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.ScalarArrayOpExpr:
		if !w.shippable(x.Op, OperatorRelationID) || !w.walkList(x.Args, &inner, caseArg) || !inputOK(x.InColl, inner) {
			return false
		}
		coll = 0
	case *rexpr.RelabelType:
		if !w.walk(x.Arg, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.BoolExpr:
		if !w.walkList(x.Args, &inner, caseArg) {
			return false
		}
		coll = 0
	case *rexpr.NullTest:
		if !w.walk(x.Arg, &inner, caseArg) {
			return false
		}
		coll = 0
	case *rexpr.CaseExpr:
		var arg locCxt
		if !w.walk(x.Arg, &arg, caseArg) {
			return false
		}
		for _, when := range x.Whens {
			if x.Arg != nil {
				// Constant folding may have changed the comparison into
				// something the CASE x WHEN y form cannot express.
				op, ok := when.Cond.(*rexpr.OpExpr)
				if !ok || len(op.Args) != 2 {
					return false
				}
				if _, ok := rexpr.StripImplicitCoercions(op.Args[0]).(*rexpr.CaseTestExpr); !ok {
					return false
				}
			}
			var tmp locCxt
			if !w.walk(when.Cond, &tmp, &arg) || !w.walk(when.Result, &inner, caseArg) {
				return false
			}
		}
		if !w.walk(x.Default, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.CaseTestExpr:
		if caseArg == nil {
			return false
		}
		state = derived(coll, *caseArg)
	case *rexpr.ArrayExpr:
		if !w.walkList(x.Elems, &inner, caseArg) {
			return false
		}
		state = derived(coll, inner)
	case *rexpr.Aggref:
		if w.rel.Kind != UpperRel || !w.shippable(x.Func, ProcedureRelationID) {
			return false
		}
		for _, t := range x.Args {
			if !w.walk(t.Expr, &inner, caseArg) {
				return false
			}
		}
		for _, s := range x.Order {
			t := sortGroupTarget(s.Ref, x.Args)
			if t == nil {
				return false
			}
			lt, _, gt, ok := w.cat.SortOperators(t.Expr.Type())
			if !(ok && (s.SortOp == lt || s.SortOp == gt)) && !w.shippable(s.SortOp, OperatorRelationID) {
				return false
			}
		}
		if !w.walk(x.Filter, &inner, caseArg) || !inputOK(x.InColl, inner) {
			return false
		}
		state = derived(coll, inner)
	default:
		return false
	}
	if !w.shippable(n.Type(), TypeRelationID) {
		return false
	}

	// Merge into the parent's state.
	if state > outer.state {
		*outer = locCxt{coll, state}
	} else if state == outer.state && state == collateSafe && coll != outer.collation {
		if outer.collation == parsefunc.DefaultCollationOID {
			outer.collation = coll
		} else if coll != parsefunc.DefaultCollationOID {
			outer.state = collateUnsafe
		}
	}
	return true
}

func (w *exprWalker) walkOp(x *rexpr.OpExpr, inner, caseArg *locCxt) bool {
	return w.shippable(x.Op, OperatorRelationID) && w.walkList(x.Args, inner, caseArg) && inputOK(x.InColl, *inner)
}

// ContainMutableFunctions is contain_mutable_functions. Nodes that call
// functions this does not see (CoerceViaIO and everything under rexpr.Other)
// count as mutable; they do not ship in any case.
func ContainMutableFunctions(cat *rexpr.Catalog, n rexpr.Node) bool {
	return containFunctions(cat, n, "i")
}

// containVolatileFunctions is contain_volatile_functions, with the same
// exception.
func containVolatileFunctions(cat *rexpr.Catalog, n rexpr.Node) bool {
	return containFunctions(cat, n, "is")
}

// containFunctions reports a function whose volatility is not among allowed.
func containFunctions(cat *rexpr.Catalog, n rexpr.Node, allowed string) bool {
	mutable := false
	check := func(fn uint32) {
		if p := cat.Proc(fn); p == nil || strings.IndexByte(allowed, p.Volatile) < 0 {
			mutable = true
		}
	}
	rexpr.Walk(n, func(c rexpr.Node) bool {
		switch x := c.(type) {
		case *rexpr.FuncExpr:
			check(x.Func)
		case *rexpr.OpExpr:
			check(x.Func)
		case *rexpr.DistinctExpr:
			check(x.Func)
		case *rexpr.ScalarArrayOpExpr:
			check(x.Func)
		case *rexpr.Aggref:
			check(x.Func)
		case *rexpr.CoerceViaIO, *rexpr.Other:
			mutable = true
		}
		return !mutable
	})
	return mutable
}

// IsForeignParam is is_foreign_param: whether n is sent as a parameter when the
// remote query of rel uses it.
func IsForeignParam(rel *RelInfo, n rexpr.Node) bool {
	switch x := n.(type) {
	case *rexpr.Var:
		return !rel.scanRel().member(x.RTIndex)
	case *rexpr.Param:
		return true
	}
	return false
}

// IsForeignSortKey is is_foreign_pathkey for the expression the caller found
// for the path key: opfamily must be shippable and the expression must be
// computable remotely.
func IsForeignSortKey(cat *rexpr.Catalog, rel *RelInfo, n rexpr.Node, opfamily uint32) bool {
	return rel.Server.IsShippable(opfamily, OperatorFamilyRelationID) && IsForeignExpr(cat, rel, n)
}

func sortGroupTarget(ref int, tlist []rexpr.TargetEntry) *rexpr.TargetEntry {
	for i := range tlist {
		if tlist[i].Ref == ref {
			return &tlist[i]
		}
	}
	return nil
}
