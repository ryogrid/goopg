package optimizer

import "github.com/goopg/goopg/internal/parser"

// M0146-0112 — a dummy UNION ALL member is dropped from the Append.
//
// PG plans a UNION ALL as an Append over its members and skips every member
// whose rel is dummy (set_append_rel_pathlist / generate_union_paths ignore
// is_dummy_rel children). With one member left the Append itself is removed
// (a single-child Append is elided by setrefs), and with none left the whole
// set operation is a dummy rel — a childless `Result  One-Time Filter:
// false`. A member is dummy when its WHERE is constant false (M0146-0111):
//
//	select a from f1 where false union all select a from f2
//	PG:     Seq Scan on f2
//	goopg:  Append -> Result (One-Time Filter: false), Seq Scan on f2
//
// A UNION (distinct) keeps its dummy member under the Append, as PG's
// distinct path does (`HashAggregate -> Append -> Result, Seq Scan`), so
// only the UNION ALL links outside a distinct step are pruned.

// pruneDummyUnionAllArms rewrites the UNION ALL links of a planned set
// operation tree, dropping members that produce no rows. The surviving
// member keeps the link's output column names through a renaming Project
// (never printed), because the set operation's columns are named by its
// first member.
func pruneDummyUnionAllArms(n Node) Node {
	s, ok := n.(*SetOp)
	if !ok || s.Op != parser.SetOpUnion || !s.All || s.UnionDistinctInput || s.Left == nil || s.Right == nil {
		return n
	}
	left, right := pruneDummyUnionAllArms(s.Left), pruneDummyUnionAllArms(s.Right)
	ld, rd := isDummyRelNode(left), isDummyRelNode(right)
	switch {
	case ld && rd:
		schema := s.Output()
		dummy := &Result{pos: s.pos, Targets: identityResultTargets(schema),
			OneTimeFilter: &BooleanConst{pos: s.pos, Value: false}, schema: schema}
		keepDroppedCTEs(dummy, left)
		keepDroppedCTEs(dummy, right)
		return dummy
	case ld:
		member := renameSetOpMember(onlySetOpMember(right, s.appendRel != nil && s.appendMemberRight == 0), s.Output(), s.pos)
		keepDroppedCTEs(member, left)
		return member
	case rd:
		member := renameSetOpMember(onlySetOpMember(left, s.appendRel != nil && s.appendMemberLeft == 0), s.Output(), s.pos)
		keepDroppedCTEs(member, right)
		return member
	}
	if left == s.Left && right == s.Right {
		return s
	}
	cp := *s
	cp.Left, cp.Right = left, right
	return &cp
}

// loneAppendMember is the number of the one member of a simple UNION ALL that
// pruneDummyUnionAllArms leaves, if PostgreSQL keeps it as a subquery; else 0.
func loneAppendMember(n Node) int {
	if s, ok := n.(*SetOp); ok && unionAllChainTypesDiffer(s) {
		return 0
	}
	left, number := 0, 0
	var visit func(n Node, member int)
	visit = func(n Node, member int) {
		if s, ok := n.(*SetOp); ok && s.Op == parser.SetOpUnion && s.All && s.appendRel != nil {
			visit(s.Left, s.appendMemberLeft)
			visit(s.Right, s.appendMemberRight)
		} else if !isDummyRelNode(n) {
			left, number = left+1, member
		}
	}
	visit(n, 0)
	if left != 1 {
		return 0
	}
	return number
}

// onlySetOpMember marks the relation of a member that is left alone: it is not the one
// that the query reads. simple is for one that needs no Subquery Scan. In a chain of
// three the outer link does not know that of the first member; its scan is marked by the
// inner link already, and foreignInputOf does not find it again.
func onlySetOpMember(member Node, simple bool) Node {
	if simple {
		n := member
		for {
			if x, ok := n.(*Project); ok {
				n = x.Child
				continue
			}
			break
		}
		if x, ok := n.(interface{ setLoneMember() }); ok && isTargetLeaf(n) {
			x.setLoneMember()
		}
	}
	if in := foreignInputOf(member); in != nil {
		for _, b := range in.ctx.BaseContexts() {
			b.Scan.alone, b.Scan.onlyMember = true, simple && in.ctx.Join == nil
		}
		// The search of the query above takes the node.
		n := member
		for {
			switch x := n.(type) {
			case *Project:
				n = x.Child
				continue
			case *Filter:
				n = x.Child
				continue
			case *Sort:
				n = x.Child
				continue
			case *ForeignScan:
				x.alone, x.onlyMember = true, simple && in.ctx.Join == nil
			}
			return member
		}
	}
	return member
}

// isDummyRelNode reports whether n produces no rows by construction: a
// childless Result whose one-time filter is constant false (PG's dummy rel),
// possibly under the projection and label wrappers a member carries.
func isDummyRelNode(n Node) bool {
	for {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *SubqueryScan:
			n = x.Child
		case *Result:
			if x.Child != nil {
				return false
			}
			b, ok := x.OneTimeFilter.(*BooleanConst)
			return ok && !b.Value
		default:
			return false
		}
	}
}

// renameSetOpMember returns member publishing schema's column names: the
// surviving member of a pruned UNION ALL link stands for the link, whose
// columns are named by its first member.
func renameSetOpMember(member Node, schema Schema, pos int) Node {
	out := member.Output()
	if len(out) != len(schema) {
		return member
	}
	same := true
	for i := range out {
		if out[i].Name != schema[i].Name {
			same = false
			break
		}
	}
	if same {
		return member
	}
	targets := make([]Expr, len(out))
	for i, c := range out {
		targets[i] = &ColumnRef{pos: pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	renamed := make(Schema, len(schema))
	copy(renamed, schema)
	return &Project{pos: pos, Child: member, Targets: targets, schema: renamed}
}
