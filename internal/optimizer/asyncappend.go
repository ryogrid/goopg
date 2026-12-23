package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// AppendMembers are the subplans of the Append that a chain of UNION ALL links
// stands for, in order, or of a Merge Append if the links merge.
func AppendMembers(top *SetOp) []Node {
	members, _ := appendMembers(top, nil, nil)
	return members
}

func appendMembers(p *SetOp, members []Node, inner []*SetOp) ([]Node, []*SetOp) {
	for i, side := range [...]Node{p.Left, p.Right} {
		if p.removed[i] {
			continue
		}
		if l, ok := side.(*SetOp); ok && l.All && l.Op == parser.SetOpUnion &&
			(len(l.MergeKeys) > 0) == (len(p.MergeKeys) > 0) {
			members, inner = appendMembers(l, members, append(inner, l))
			continue
		}
		members = append(members, side)
	}
	return members, inner
}

// markAsyncAppends is the async part of create_append_plan. It changes no plan:
// it only says how the foreign scans directly below an Append are run. An Append
// with one cannot be parallel safe, so that condition needs no check here.
func markAsyncAppends(root Node, cat catalog.Catalog) {
	var tops []*SetOp
	below := map[*SetOp]bool{} // not to be marked
	forEachPlanNodeDeep(root, func(n Node) {
		if r, ok := n.(*Result); ok && r.OneTimeFilter != nil {
			// goopg has one gating Result above the Append where PostgreSQL
			// has one in each member.
			child := r.Child
			for f, ok := child.(*Filter); ok; f, ok = child.(*Filter) {
				child = f.Child
			}
			if gated, ok := child.(*SetOp); ok {
				below[gated] = true
			}
		}
		so, ok := n.(*SetOp)
		if !ok || !so.All || so.Op != parser.SetOpUnion || len(so.MergeKeys) > 0 || so.ParallelAware {
			return
		}
		if !so.ordered {
			tops = append(tops, so)
		}
		_, inner := appendMembers(so, nil, nil)
		for _, l := range inner {
			below[l] = true
		}
	})
	for _, so := range tops {
		if below[so] {
			continue
		}
		for _, m := range AppendMembers(so) {
			if scan := asyncCapableScan(m, cat); scan != nil {
				scan.Async, so.AsyncAppend = true, true
			}
		}
	}
}

// RunsAsync reports that the CTE is only a name for a subplan that an Append runs
// asynchronously, so that nothing may come between them.
func (n *CTEScan) RunsAsync() bool {
	if !n.Inlined() {
		return false
	}
	for c := n.Child; ; {
		switch x := c.(type) {
		case *Project:
			c = x.Child
		case *Filter:
			c = x.Child
		case *CTEScan:
			c = x.Child
		case *ForeignScan:
			return x.Async
		default:
			return false
		}
	}
}

// asyncCapableScan is mark_async_capable_plan: the scan that a member of an
// Append consists of, if it can be run asynchronously. The projection and the
// conditions above it are part of PostgreSQL's scan node. A SubqueryScan that is
// left at the end of planning is not trivial.
func asyncCapableScan(n Node, cat catalog.Catalog) *ForeignScan {
	for top := true; ; top = false {
		switch x := n.(type) {
		case *Project:
			if !top && exprListHasVolatileBuiltin(x.Targets, cat) {
				return nil // a subquery that is not pulled up
			}
			n = x.Child
		case *Filter:
			if slices.ContainsFunc(splitAnd(x.Predicate), func(e Expr) bool { return isPseudoconstantConjunct(e, cat) }) {
				return nil // a gating Result
			}
			n = x.Child
		case *CTEScan:
			if !x.Inlined() || x.Child == nil || len(x.Child.Output()) != len(x.Output()) {
				return nil
			}
			n = x.Child
		case *ForeignScan:
			if x.Planned && x.AsyncCapable && x.Operation == ForeignSelect {
				return x
			}
			return nil
		default:
			return nil
		}
	}
}
