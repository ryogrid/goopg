package postgresfdw

import (
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/contrib/postgresfdw/rexpr"
	"github.com/goopg/goopg/internal/optimizer"
)

const (
	int4Lt = 97
	int4Gt = 521
)

// scan is a foreign scan of fs as range-table entry rt.
type scan struct {
	*RelInfo
	f *fixture
	t *testing.T
}

func (f *fixture) scan(t *testing.T, rt int, remote string) scan {
	s := scan{&RelInfo{Server: f.rel.Server, RTIndex: rt, Table: f.fs, AttrsUsed: AttrSet{}}, f, t}
	if remote != "" {
		s.RemoteConds = s.conds(remote)
	}
	return s
}

func (s scan) scope() *rexpr.Scope {
	scope := *s.f.scope
	scope.Rels = []rexpr.Rel{{RTIndex: s.RTIndex, Table: s.f.fs}}
	return &scope
}

func (s scan) conds(cond string) []rexpr.Node {
	s.t.Helper()
	ns, reason := s.f.where(s.t, s.scope(), "fs", cond)
	if reason != "" {
		s.t.Fatalf("%s: %s", cond, reason)
	}
	return ns
}

func (s scan) expr(sql string) rexpr.Node {
	s.t.Helper()
	plan, err := s.f.plan(s.t, "SELECT "+sql+" FROM fs")
	if err != nil {
		s.t.Fatal(err)
	}
	p, ok := plan.(*optimizer.Project)
	if !ok {
		s.t.Fatalf("%s: %T", sql, plan)
	}
	if a, ok := p.Child.(*optimizer.Aggregate); ok {
		n, reason := s.scope().ResolveAggregate(a.Aggs[0])
		if reason != "" {
			s.t.Fatalf("%s: %s", sql, reason)
		}
		return n
	}
	n, reason := s.scope().Resolve(p.Targets[0])
	if reason != "" {
		s.t.Fatalf("%s: %s", sql, reason)
	}
	return n
}

func (s scan) exprs(sqls ...string) []rexpr.Node {
	s.t.Helper()
	var out []rexpr.Node
	for _, q := range sqls {
		out = append(out, s.expr(q))
	}
	return out
}

func (s scan) wholeRow() rexpr.Node {
	return &rexpr.Var{Base: rexpr.Base{TypeOID: 2249, TypeMod: -1}, RTIndex: s.RTIndex}
}

func int4Op(op uint32, a, b rexpr.Node) rexpr.Node {
	fn := map[uint32]uint32{96: 65, int4Lt: 66}[op]
	return &rexpr.OpExpr{Base: rexpr.Base{TypeOID: 16, TypeMod: -1}, Op: op, Func: fn, Args: []rexpr.Node{a, b}}
}

func join(typ JoinType, outer, inner *RelInfo, target []rexpr.Node, clauses ...rexpr.Node) *RelInfo {
	return &RelInfo{Kind: JoinRel, Server: outer.Server, Outer: outer, Inner: inner, JoinType: typ, JoinClauses: clauses, Target: target}
}

func int8Const(v string) rexpr.Node {
	return &rexpr.Const{Base: rexpr.Base{TypeOID: 20, TypeMod: -1}, Value: v}
}

func attrs(ns ...int) AttrSet {
	s := AttrSet{}
	for _, n := range ns {
		s[n] = true
	}
	return s
}

func asc(n rexpr.Node) SortKey  { return SortKey{Expr: n, SortOp: int4Lt} }
func desc(n rexpr.Node) SortKey { return SortKey{Expr: n, SortOp: int4Gt, NullsFirst: true} }

// TestStatementsMatchPostgresFdw describes each statement of stmts.txt to the
// deparser as the planner will, and compares the SQL.
func TestStatementsMatchPostgresFdw(t *testing.T) {
	f := newFixture(t)
	a, b := f.scan(t, 1, ""), f.scan(t, 2, "")
	eq := int4Op(96, a.expr("x"), b.expr("x"))
	ab := slices.Concat(a.exprs("x"), b.exprs("y"))

	sel := func(rel *RelInfo, conds []rexpr.Node, keys []SortKey, limit bool) []string {
		stmt, err := DeparseSelectStmtForRel(f.cat, rel, BuildTlistToDeparse(rel), conds, keys, limit, &Params{})
		if err != nil {
			t.Fatal(err)
		}
		return []string{stmt.SQL}
	}
	base := func(cond string, used AttrSet, more func(*RelInfo)) []string {
		s := f.scan(t, 1, cond)
		s.AttrsUsed = used
		if more != nil {
			more(s.RelInfo)
		}
		return sel(s.RelInfo, s.RemoteConds, nil, false)
	}
	locked := func(l LockStrength) []string {
		return base("", attrs(0), func(r *RelInfo) { r.RowMarks = map[int]LockStrength{1: l} })
	}
	group := func(outer *RelInfo, having []rexpr.Node, keys []SortKey, groupCol int, tlist ...rexpr.Node) []string {
		rel := &RelInfo{Kind: UpperRel, Server: f.rel.Server, Outer: outer, GroupClause: []rexpr.SortGroupClause{{Ref: 1, EqOp: 96, SortOp: int4Lt}}}
		for i, n := range tlist {
			te := rexpr.TargetEntry{Expr: n}
			if i == groupCol {
				te.Ref = 1
			}
			rel.GroupedTlist = append(rel.GroupedTlist, te)
		}
		return sel(rel, having, keys, false)
	}
	target := &ModifyTarget{RTIndex: 1, Table: f.fs}
	returning := func(cols ...string) *ModifyTarget {
		return &ModifyTarget{RTIndex: 1, Table: f.fs, Returning: a.exprs(cols...)}
	}
	one := func(s SelectStmt, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s.SQL
	}
	insert := func(tgt *ModifyTarget, doNothing bool) []string {
		s, err := DeparseInsertSQL(f.cat, tgt, []int{1, 2, 3, 4}, doNothing)
		if err != nil {
			t.Fatal(err)
		}
		return []string{s.SQL}
	}
	rowScan := func(used AttrSet) string {
		return base("", used, func(r *RelInfo) { r.ResultRels = []int{1} })[0]
	}
	entries := func(ns ...rexpr.Node) []rexpr.TargetEntry {
		var out []rexpr.TargetEntry
		for _, n := range ns {
			out = append(out, rexpr.TargetEntry{Expr: n})
		}
		return out
	}

	cases := map[string]func() []string{
		"base": func() []string { return base("x > 1", attrs(1, 3), nil) },
		"base_order": func() []string {
			s := f.scan(t, 1, "")
			s.AttrsUsed = attrs(1, 4)
			return sel(s.RelInfo, nil, []SortKey{desc(s.expr("x")), {Expr: s.expr("w"), SortOp: int4Lt, NullsFirst: true}}, false)
		},
		"base_order_expr": func() []string {
			s := f.scan(t, 1, "")
			s.AttrsUsed = attrs(1)
			return sel(s.RelInfo, nil, []SortKey{asc(s.expr("x + 1"))}, false)
		},
		"base_limit": func() []string {
			s := f.scan(t, 1, "")
			s.AttrsUsed, s.LimitCount, s.LimitOffset = attrs(1), int8Const("10"), int8Const("5")
			return sel(s.RelInfo, nil, []SortKey{asc(s.expr("x"))}, true)
		},
		"base_limit_only": func() []string {
			s := f.scan(t, 1, "")
			s.AttrsUsed, s.LimitCount = attrs(1), int8Const("10")
			return sel(s.RelInfo, nil, nil, true)
		},
		"base_whole_row":  func() []string { return base("", attrs(0), nil) },
		"base_ctid":       func() []string { return base("", attrs(1, ctidAttNo), nil) },
		"base_no_columns": func() []string { return base("", attrs(), nil) },
		"base_for_update": func() []string {
			return base("x = 1", attrs(0), func(r *RelInfo) { r.RowMarks = map[int]LockStrength{1: LockForUpdate} })
		},
		"base_for_share":         func() []string { return locked(LockForShare) },
		"base_for_no_key_update": func() []string { return locked(LockForNoKeyUpdate) },
		"base_for_key_share":     func() []string { return locked(LockForKeyShare) },

		"join_inner": func() []string {
			return sel(join(JoinInner, a.RelInfo, b.RelInfo, ab, eq, a.conds("w > 1")[0]), nil, nil, false)
		},
		"join_left": func() []string {
			return sel(join(JoinLeft, a.RelInfo, b.RelInfo, ab, eq, b.conds("w > 1")[0]), nil, nil, false)
		},
		"join_left_where": func() []string {
			return sel(join(JoinLeft, a.RelInfo, b.RelInfo, ab, eq), a.conds("w > 1"), nil, false)
		},
		"join_right": func() []string {
			return sel(join(JoinLeft, b.RelInfo, a.RelInfo, ab, eq, a.conds("w > 1")[0]), nil, nil, false)
		},
		"join_full": func() []string { return sel(join(JoinFull, a.RelInfo, b.RelInfo, ab, eq), nil, nil, false) },
		"join_full_subquery": func() []string {
			o, i := f.scan(t, 4, "w > 1"), f.scan(t, 5, "w < 5")
			o.RelationIndex, i.RelationIndex = 4, 5
			o.Target, i.Target = o.exprs("x"), i.exprs("y", "x")
			j := join(JoinFull, o.RelInfo, i.RelInfo, slices.Concat(o.exprs("x"), i.exprs("y")), int4Op(96, o.expr("x"), i.expr("x")))
			j.MakeOuterSubquery, j.MakeInnerSubquery, j.LowerSubqueryRels = true, true, []int{4, 5}
			return sel(j, nil, nil, false)
		},
		"join_semi": func() []string {
			j := join(JoinSemi, a.RelInfo, b.RelInfo, a.exprs("x"), b.conds("w > 2")[0], int4Op(int4Lt, a.expr("x"), b.expr("x")))
			return sel(j, a.conds("w > 1"), nil, false)
		},
		"join_three": func() []string {
			c := f.scan(t, 4, "")
			j := join(JoinLeft, a.RelInfo, b.RelInfo, ab, eq)
			return sel(join(JoinLeft, j, c.RelInfo, slices.Concat(ab, c.exprs("z")), int4Op(96, b.expr("x"), c.expr("x"))), nil, nil, false)
		},
		"join_whole_row": func() []string {
			return sel(join(JoinLeft, a.RelInfo, b.RelInfo, []rexpr.Node{a.wholeRow(), b.expr("x")}, eq), nil, nil, false)
		},
		"join_cross": func() []string {
			return sel(join(JoinInner, a.RelInfo, b.RelInfo, []rexpr.Node{a.expr("x"), b.expr("x")}, a.conds("x < 3")...), nil, nil, false)
		},
		"join_order_limit": func() []string {
			j := join(JoinInner, a.RelInfo, b.RelInfo, ab, eq)
			j.LimitCount = int8Const("3")
			return sel(j, nil, []SortKey{asc(a.expr("x"))}, true)
		},
		"join_for_update": func() []string {
			j := join(JoinInner, a.RelInfo, b.RelInfo, slices.Concat(ab, []rexpr.Node{a.wholeRow(), b.wholeRow()}), eq)
			j.RowMarks = map[int]LockStrength{1: LockForUpdate}
			return sel(j, nil, nil, false)
		},

		"group_by": func() []string {
			s := f.scan(t, 1, "x > 1")
			return group(s.RelInfo, nil, nil, 0, s.expr("w"), s.expr("sum(x)"))
		},
		"group_having": func() []string {
			having := &rexpr.OpExpr{Base: rexpr.Base{TypeOID: 16, TypeMod: -1}, Op: 419, Func: 477, // int8 > int4
				Args: []rexpr.Node{a.expr("sum(x)"), &rexpr.Const{Base: rexpr.Base{TypeOID: 23, TypeMod: -1}, Value: "2"}}}
			return group(a.RelInfo, []rexpr.Node{having}, nil, 0, a.expr("w"), a.expr("sum(x)"))
		},
		"group_order": func() []string {
			return group(a.RelInfo, nil, []SortKey{asc(a.expr("w"))}, 0, a.expr("w"), a.expr("count(*)"))
		},
		"group_expr":   func() []string { return group(a.RelInfo, nil, nil, 0, a.expr("w + 1"), a.expr("count(*)")) },
		"group_hidden": func() []string { return group(a.RelInfo, nil, nil, 1, a.expr("count(*)"), a.expr("w")) },
		"group_join": func() []string {
			return group(join(JoinInner, a.RelInfo, b.RelInfo, nil, eq), nil, nil, 0, a.expr("w"), b.expr("sum(x)"))
		},

		"insert":           func() []string { return insert(target, false) },
		"insert_returning": func() []string { return insert(returning("x", "w"), false) },
		"insert_nothing":   func() []string { return insert(target, true) },
		"insert_default":   func() []string { return insert(target, false) },
		"update": func() []string {
			return []string{one(DeparseUpdateSQL(f.cat, target, []int{2, 4})), rowScan(attrs(0, ctidAttNo))}
		},
		"update_returning": func() []string {
			return []string{one(DeparseUpdateSQL(f.cat, returning("x", "y"), []int{2})), rowScan(attrs(0, ctidAttNo))}
		},
		"delete": func() []string { return []string{one(DeparseDeleteSQL(f.cat, target)), rowScan(attrs(1, ctidAttNo))} },
		"delete_returning": func() []string {
			return []string{one(DeparseDeleteSQL(f.cat, returning("x"))), rowScan(attrs(1, ctidAttNo))}
		},
		"direct_update": func() []string {
			return []string{one(DeparseDirectUpdateSQL(f.cat, a.RelInfo, target, []int{2, 4}, a.exprs("'a'::text", "w + 1"), a.conds("x = 1"), nil, &Params{}))}
		},
		"direct_update_returning": func() []string {
			return []string{one(DeparseDirectUpdateSQL(f.cat, a.RelInfo, returning("x", "y"), []int{2}, a.exprs("NULL::text"), a.conds("x = 1"), nil, &Params{}))}
		},
		"direct_delete": func() []string {
			return []string{one(DeparseDirectDeleteSQL(f.cat, a.RelInfo, returning("w"), a.conds("x = 1"), nil, &Params{}))}
		},
		"direct_update_join": func() []string {
			j := join(JoinInner, a.RelInfo, b.RelInfo, nil, eq)
			return []string{one(DeparseDirectUpdateSQL(f.cat, j, target, []int{2}, b.exprs("y"), nil, nil, &Params{}))}
		},
		"direct_update_join_returning": func() []string {
			j := join(JoinInner, a.RelInfo, b.RelInfo, nil, eq, b.conds("w > 1")[0])
			return []string{one(DeparseDirectUpdateSQL(f.cat, j, target, []int{2}, b.exprs("y"), nil, entries(a.expr("x"), b.expr("z")), &Params{}))}
		},
		"direct_delete_join": func() []string {
			j := join(JoinInner, a.RelInfo, b.RelInfo, nil, eq)
			return []string{one(DeparseDirectDeleteSQL(f.cat, j, target, nil, entries(a.expr("x")), &Params{}))}
		},
	}
	for _, l := range readFixture(t, "stmts.out") {
		build := cases[l[0]]
		if build == nil {
			t.Errorf("%s: no case", l[0])
			continue
		}
		if got := build(); !slices.Equal(got, l[2:]) {
			t.Errorf("%s: %s\n got %s\nwant %s", l[0], l[1], strings.Join(got, "\n     "), strings.Join(l[2:], "\n     "))
		}
	}
}

// The expected statements were logged by the server that an original
// postgres_fdw with use_remote_estimate, batch_size 3 and each analyze_sampling
// method was connected to.
func TestMaintenanceStatements(t *testing.T) {
	f := newFixture(t)
	tbl := *f.fs
	tbl.Columns = append([]catalog.Column(nil), f.fs.Columns[:3]...)
	tbl.Columns[2].Name, tbl.Columns[2].GeneratedAlways = "g", true

	ins, err := DeparseInsertSQL(f.cat, &ModifyTarget{RTIndex: 1, Table: &tbl}, []int{1, 2, 3}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{DeparseAnalyzeSizeSQL(&tbl), `SELECT pg_catalog.pg_relation_size('"S 1"."T 2"'::pg_catalog.regclass) / 8192`},
		{DeparseAnalyzeInfoSQL(&tbl), `SELECT reltuples, relkind FROM pg_catalog.pg_class WHERE oid = '"S 1"."T 2"'::pg_catalog.regclass`},
		{DeparseAnalyzeSQL(&tbl, SampleRandom, 0.06).SQL, `SELECT x, y, g FROM "S 1"."T 2" WHERE pg_catalog.random() < 0.060000`},
		{DeparseAnalyzeSQL(&tbl, SampleSystem, 0.06).SQL, `SELECT x, y, g FROM "S 1"."T 2" TABLESAMPLE SYSTEM(6.000000)`},
		{DeparseAnalyzeSQL(&tbl, SampleBernoulli, 0.06).SQL, `SELECT x, y, g FROM "S 1"."T 2" TABLESAMPLE BERNOULLI(6.000000)`},
		{DeparseAnalyzeSQL(&tbl, SampleOff, 0).SQL, `SELECT x, y, g FROM "S 1"."T 2"`},
		{DeparseTruncateSQL([]*catalog.Table{&tbl}, false, false), `TRUNCATE "S 1"."T 2" CONTINUE IDENTITY RESTRICT`},
		{DeparseTruncateSQL([]*catalog.Table{&tbl}, true, true), `TRUNCATE "S 1"."T 2" RESTART IDENTITY CASCADE`},
		{RebuildInsertSQL(&tbl, ins.SQL, []int{1, 2, 3}, ins.ValuesEndLen, 2, 2),
			`INSERT INTO "S 1"."T 2"(x, y, g) VALUES ($1, $2, DEFAULT), ($3, $4, DEFAULT), ($5, $6, DEFAULT)`},
	} {
		if c[0] != c[1] {
			t.Errorf("got %s\nwant %s", c[0], c[1])
		}
	}
}
