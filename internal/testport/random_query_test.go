package testport

import (
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Random statements for TestPort_PostgresFdwRandomQueries.

// choices is what the generator decides: random numbers, or those of an earlier
// statement with a part taken out, which is a smaller statement (0 is always the
// simplest choice, and there are only zeros at the end).
type choices struct {
	rng    *rand.Rand
	replay []int
	made   []int
}

func (c *choices) n(limit int) int {
	v := 0
	if at := len(c.made); at < len(c.replay) {
		v = c.replay[at] % limit
	} else if c.rng != nil {
		v = c.rng.Intn(limit)
	}
	c.made = append(c.made, v)
	return v
}

// rare is true in p of 100 cases.
func (c *choices) rare(p int) bool { return c.n(100) >= 100-p }

// lateralItems of 100 items that can be LATERAL are.
var lateralItems = 15

func init() {
	if v, err := strconv.Atoi(os.Getenv("GOOPG_RANDOM_LATERAL")); err == nil {
		lateralItems = v
	}
}

type sqlType byte

const (
	sqlInt  sqlType = 'i' // or bigint or numeric
	sqlText sqlType = 't'
	sqlBool sqlType = 'b'
)

type sqlColumn struct {
	name string
	typ  sqlType
}

// sqlRel is a name in FROM with its columns.
type sqlRel struct {
	alias string
	cols  []sqlColumn
}

// sqlScope is what a query level can refer to. names are the columns that an
// unqualified name can mean, one for the columns that USING merges.
type sqlScope struct {
	rels  []sqlRel
	names []sqlColumn
	outer *sqlScope
}

func (s *sqlScope) count(name string) int {
	n := 0
	for _, c := range s.names {
		if c.name == name {
			n++
		}
	}
	return n
}

type queryMaker struct {
	*choices
	aliases int
	with    []sqlRel
	budget  int // of joins and subqueries
	// targets are the tables that the statement changes. Nothing else in it reads
	// them: a remote query sees the rows that were changed before it.
	targets []string
	span    int // if not 0, some constants are below it
}

var baseRels = []sqlRel{
	{"a", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}, {"s", sqlText}}},
	{"b", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"w", sqlInt}, {"s", sqlText}}},
	{"c", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}}},
	{"d", []sqlColumn{{"k", sqlInt}, {"n", sqlInt}, {"s", sqlText}}},
}

var baseViews = []sqlRel{
	{"va", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}}},
	{"vj", []sqlColumn{{"id", sqlInt}, {"bk", sqlInt}, {"w", sqlInt}, {"s", sqlText}}},
	{"vg", []sqlColumn{{"k", sqlInt}, {"v", sqlInt}, {"s", sqlText}}},
	{"vu", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}}},
	{"vd", []sqlColumn{{"k", sqlInt}, {"s", sqlText}}},
	{"vn", []sqlColumn{{"id", sqlInt}, {"one", sqlInt}, {"s", sqlText}}},
}

var viewReads = map[string][]string{"va": {"a"}, "vj": {"a", "b"}, "vg": {"b"}, "vu": {"a", "c"}, "vd": {"d"}, "vn": {"b"}}

// baseViewSQL has the definitions, made in the schema of each kind of tables.
var baseViewSQL = []string{
	"create view va as select id, k, v from a where v is not null",
	"create view vj as select a.id, b.k as bk, b.w, a.s from a left join b on a.k = b.k",
	"create view vg as select k, count(*) as v, max(s) as s from b group by k",
	"create view vu as select id, k, v from a union all select id, k, v from c",
	"create view vd as select distinct k, s from d",
	"create view vn as select b.id, 1 as one, coalesce(b.s, 'z') as s from b",
}

func (q *queryMaker) alias() string {
	q.aliases++
	return "t" + strconv.Itoa(q.aliases)
}

// column is a reference to a column of type typ, or "".
func (q *queryMaker) column(typ sqlType, s *sqlScope) string {
	up := 0
	if s.outer != nil && q.rare(25) {
		up = 1
	}
	inner := s
	if up == 1 {
		s = s.outer
	}
	var refs []string
	for _, r := range s.rels {
		for _, c := range r.cols {
			if c.typ == typ {
				refs = append(refs, r.alias+"."+c.name)
			}
		}
	}
	if len(refs) == 0 {
		return ""
	}
	ref := refs[q.n(len(refs))]
	name := ref[strings.IndexByte(ref, '.')+1:]
	if q.rare(25) && s.count(name) == 1 && (up == 0 || inner.count(name) == 0) {
		return name
	}
	return ref
}

func (q *queryMaker) constant(typ sqlType) string {
	switch typ {
	case sqlText:
		return []string{"'a'", "'b'", "'c'", "''", "'ab'"}[q.n(5)]
	case sqlBool:
		return []string{"true", "false"}[q.n(2)]
	}
	if q.span > 0 && q.rare(30) {
		return strconv.Itoa(q.n(q.span))
	}
	return strconv.Itoa(q.n(7) - 1)
}

func (q *queryMaker) expr(typ sqlType, s *sqlScope, depth int) string {
	if typ == sqlBool {
		return q.pred(s, depth)
	}
	ref := q.column(typ, s)
	kind := q.n(20)
	if ref == "" {
		ref = q.constant(typ)
	}
	if depth <= 0 || kind < 13 {
		return ref
	}
	switch kind {
	case 13:
		return q.constant(typ)
	case 14:
		return "coalesce(" + ref + ", " + q.expr(typ, s, depth-1) + ")"
	case 15:
		return "case when " + q.pred(s, depth-1) + " then " + ref + " else " + q.expr(typ, s, depth-1) + " end"
	case 16:
		return "nullif(" + ref + ", " + q.constant(typ) + ")"
	case 17:
		return q.scalarSublink(typ, s, depth-1)
	}
	if typ == sqlText {
		return "(" + ref + " || " + q.constant(typ) + ")"
	}
	if kind == 18 {
		return "length(" + q.expr(sqlText, s, depth-1) + ")"
	}
	return "(" + ref + []string{" + ", " - "}[q.n(2)] + q.expr(typ, s, depth-1) + ")"
}

func (q *queryMaker) pred(s *sqlScope, depth int) string {
	typ := []sqlType{sqlInt, sqlInt, sqlText}[q.n(3)]
	d := min(depth-1, 1)
	kind := q.n(20)
	if depth <= 0 && kind > 8 {
		kind = 0
	}
	switch kind {
	case 0, 1, 2:
		return q.expr(typ, s, d) + " = " + q.expr(typ, s, d)
	case 3:
		return q.expr(typ, s, d) + []string{" < ", " <> ", " >= ", " > "}[q.n(4)] + q.expr(typ, s, d)
	case 4, 5:
		return q.expr(typ, s, d) + " is null"
	case 6:
		return q.expr(typ, s, d) + " is not null"
	case 7:
		return q.expr(typ, s, d) + " in (" + q.constant(typ) + ", " + q.constant(typ) + ")"
	case 8:
		return q.expr(typ, s, d) + " is distinct from " + q.expr(typ, s, d)
	case 9, 10:
		return "(" + q.pred(s, depth-1) + " or " + q.pred(s, depth-1) + ")"
	case 11:
		return "not (" + q.pred(s, depth-1) + ")"
	case 12, 13:
		return "(" + q.pred(s, depth-1) + " and " + q.pred(s, depth-1) + ")"
	case 14, 15, 16:
		not := []string{"", "not "}[q.n(2)]
		if q.budget <= 0 {
			return q.expr(typ, s, d) + " = " + q.constant(typ)
		}
		sub, _ := q.query(s, depth-1, []sqlType{typ}, false)
		return not + "exists (" + sub + ")"
	default:
		if q.budget <= 0 {
			return q.expr(typ, s, d) + " <> " + q.constant(typ)
		}
		left := q.expr(typ, s, d)
		sub, _ := q.query(s, depth-1, []sqlType{typ}, false)
		return left + []string{" in (", " not in (", " = any ("}[q.n(3)] + sub + ")"
	}
}

// scalarSublink returns at most one row.
func (q *queryMaker) scalarSublink(typ sqlType, s *sqlScope, depth int) string {
	if q.budget <= 0 {
		return q.constant(typ)
	}
	from, scope := q.from(s, depth)
	return "(select " + q.aggregate(typ, scope, depth) + from + q.where(scope, depth) + ")"
}

func (q *queryMaker) aggregate(typ sqlType, s *sqlScope, depth int) string {
	// An aggregate of columns of the level above would belong to that level.
	s = &sqlScope{rels: s.rels, names: s.names}
	d := min(depth, 1)
	var call string
	if typ == sqlText {
		call = []string{"max(", "min("}[q.n(2)] + q.expr(sqlText, s, d) + ")"
		if q.rare(20) {
			arg := q.expr(sqlText, s, 0)
			call = "string_agg(" + arg + ", ',' order by " + arg + ")"
		}
	} else {
		switch q.n(6) {
		case 0:
			call = "count(*)"
		case 1:
			call = "count(" + q.expr(sqlText, s, d) + ")"
		case 2:
			call = "count(distinct " + q.expr(sqlInt, s, d) + ")"
		case 3:
			call = "sum(" + q.expr(sqlInt, s, d) + ")"
		case 4:
			call = "min(" + q.expr(sqlInt, s, d) + ")"
		default:
			call = "max(" + q.expr(sqlInt, s, d) + ")"
		}
	}
	if q.rare(12) {
		call += " filter (where " + q.pred(s, 0) + ")"
	}
	return call
}

func (q *queryMaker) where(s *sqlScope, depth int) string {
	n := q.n(4)
	if n == 3 {
		n = 1
	}
	var conds []string
	for range n {
		conds = append(conds, q.pred(s, depth))
	}
	if len(conds) == 0 {
		return ""
	}
	return " where " + strings.Join(conds, " and ")
}

// fromItem is one item of FROM or a join.
type fromItem struct {
	sql   string
	rels  []sqlRel
	names []sqlColumn
}

func (q *queryMaker) from(outer *sqlScope, depth int) (string, *sqlScope) {
	item := q.joined(outer, depth)
	s := &sqlScope{rels: item.rels, names: item.names, outer: outer}
	sql := " from " + item.sql
	if q.rare(lateralItems) && q.budget > 0 {
		more := q.item(s, depth, true)
		sql += ", " + more.sql
		s.rels = append(slices.Clip(s.rels), more.rels...)
		s.names = append(slices.Clip(s.names), more.names...)
	}
	return sql, s
}

// joined is a tree of joins.
func (q *queryMaker) joined(outer *sqlScope, depth int) fromItem {
	left := q.item(outer, depth, false)
	for n := q.n(4); n > 0 && q.budget > 0; n-- {
		q.budget--
		kind := []string{" join ", " left join ", " left join ", " right join ", " full join ", " cross join "}[q.n(6)]
		var right fromItem
		if q.rare(15) {
			q.budget--
			right = q.joined(outer, depth-1)
			if len(right.rels) > 1 {
				right.sql = "(" + right.sql + ")"
			}
		} else if lateral := kind != " right join " && kind != " full join " && q.rare(lateralItems); lateral {
			right = q.item(&sqlScope{rels: left.rels, names: left.names, outer: outer}, depth, true)
		} else {
			right = q.item(outer, depth, false)
		}
		left = q.join(left, right, kind, outer, depth)
	}
	return left
}

func (q *queryMaker) join(left, right fromItem, kind string, outer *sqlScope, depth int) fromItem {
	out := fromItem{rels: append(slices.Clip(left.rels), right.rels...)}
	if kind == " cross join " {
		out.sql = left.sql + kind + right.sql
		out.names = append(slices.Clip(left.names), right.names...)
		return out
	}
	l, r := &sqlScope{names: left.names}, &sqlScope{names: right.names}
	var common []sqlColumn // of both sides, each once
	unique := true
	for _, c := range left.names {
		if at := r.count(c.name); at > 0 {
			unique = unique && at == 1 && l.count(c.name) == 1
			common = append(common, c)
		}
	}
	if how := q.n(10); how >= 8 && len(common) > 0 && unique {
		if how == 8 {
			common = common[:1+q.n(len(common))]
			var names []string
			for _, c := range common {
				names = append(names, c.name)
			}
			out.sql = left.sql + kind + right.sql + " using (" + strings.Join(names, ", ") + ")"
		} else {
			out.sql = left.sql + " natural" + kind + right.sql
		}
		merged := func(c sqlColumn) bool { return slices.Contains(common, c) }
		out.names = slices.Clone(common)
		out.names = append(out.names, slices.DeleteFunc(slices.Clone(left.names), merged)...)
		out.names = append(out.names, slices.DeleteFunc(slices.Clone(right.names), merged)...)
		return out
	}
	out.names = append(slices.Clip(left.names), right.names...)
	typ := []sqlType{sqlInt, sqlInt, sqlInt, sqlText}[q.n(4)]
	ls, rs := &sqlScope{rels: left.rels}, &sqlScope{rels: right.rels}
	a, b := q.column(typ, ls), q.column(typ, rs)
	if a == "" || b == "" {
		a, b = q.constant(sqlInt), q.constant(sqlInt)
	}
	on := a + " = " + b
	if q.rare(35) {
		both := &sqlScope{rels: out.rels, names: out.names, outer: outer}
		if kind == " full join " { // needs a condition for merge or hash join
			on += " and " + q.column2(ls, rs)
		} else if q.rare(20) {
			on = q.pred(both, depth-1)
		} else {
			on += " and " + q.pred(both, depth-1)
		}
	}
	out.sql = left.sql + kind + right.sql + " on " + on
	return out
}

func (q *queryMaker) column2(l, r *sqlScope) string {
	a, b := q.column(sqlInt, l), q.column(sqlInt, r)
	if a == "" || b == "" {
		return "true"
	}
	return a + " = " + b
}

func (q *queryMaker) item(outer *sqlScope, depth int, lateral bool) fromItem {
	name := q.alias()
	of := func(sql string, cols []sqlColumn) fromItem {
		return fromItem{sql: sql, rels: []sqlRel{{name, cols}}, names: cols}
	}
	if lateral && q.rare(15) {
		sql := "generate_series(1, least(" + q.expr(sqlInt, outer, 0) + ", 4)::int)"
		return of(sql+" "+name+"(k)", []sqlColumn{{"k", sqlInt}})
	}
	if lateral && q.budget > 0 {
		q.budget--
		sql, cols := q.query(outer, depth-1, nil, true)
		return of("lateral ("+sql+") "+name, cols)
	}
	kind := q.n(20)
	readable := func(rels []sqlRel) []sqlRel {
		return slices.DeleteFunc(slices.Clone(rels), func(r sqlRel) bool {
			return slices.ContainsFunc(q.targets, func(t string) bool { return r.alias == t || slices.Contains(viewReads[r.alias], t) })
		})
	}
	switch {
	case kind < 11 || depth <= 0 || q.budget <= 0:
	case kind < 16:
		q.budget--
		sql, cols := q.query(q.beyond(outer), depth-1, nil, true)
		return of("("+sql+") "+name, cols)
	case kind == 16 && len(q.with) > 0:
		w := q.with[q.n(len(q.with))]
		return of(w.alias+" "+name, w.cols)
	case kind == 17:
		return of("(values (1, 'a'), (2, null), (null, 'b')) "+name+"(k, s)", []sqlColumn{{"k", sqlInt}, {"s", sqlText}})
	default:
		views := readable(baseViews)
		v := views[q.n(len(views))]
		return of(v.alias+" "+name, v.cols)
	}
	rels := readable(baseRels)
	r := rels[q.n(len(rels))]
	return of(r.alias+" "+name, r.cols)
}

// beyond is what a subquery in FROM without LATERAL can see: the levels above.
func (q *queryMaker) beyond(s *sqlScope) *sqlScope { return s }

var outputNames = map[sqlType][]string{sqlInt: {"k", "v", "id", "w", "x", "y"}, sqlText: {"s", "u", "z"}, sqlBool: {"p", "q"}}

func (q *queryMaker) outputs(types []sqlType) []sqlColumn {
	used := map[string]bool{}
	var out []sqlColumn
	for _, t := range types {
		pool := outputNames[t]
		name := pool[q.n(len(pool))]
		for i := 1; used[name]; i++ {
			name = pool[0] + strconv.Itoa(i)
		}
		used[name] = true
		out = append(out, sqlColumn{name, t})
	}
	return out
}

// query is a SELECT with columns of types, or any if types is nil. Its rows do
// not depend on the plan.
func (q *queryMaker) query(outer *sqlScope, depth int, types []sqlType, named bool) (string, []sqlColumn) {
	q.budget--
	if types == nil {
		types = []sqlType{sqlInt}
		for range q.n(4) {
			types = append(types, []sqlType{sqlInt, sqlInt, sqlText, sqlText, sqlBool}[q.n(5)])
		}
	}
	cols := q.outputs(types)
	sql := q.selectList(outer, depth, cols, named)
	if q.rare(12) && q.budget > 0 {
		op := []string{" union all ", " union ", " except ", " intersect ", " except all ", " intersect all "}[q.n(6)]
		sql += op + q.selectList(outer, depth, cols, false)
	}
	if q.rare(15) {
		// Rows that are equal in all columns are the same row.
		var by []string
		for i := range cols {
			by = append(by, strconv.Itoa(i+1)+[]string{"", " desc", " nulls first"}[q.n(3)])
		}
		sql += " order by " + strings.Join(by, ", ")
		if n := q.n(5); n > 0 {
			sql += " limit " + strconv.Itoa(n)
		}
		if q.rare(20) {
			sql += " offset " + strconv.Itoa(1+q.n(2))
		}
	}
	return sql, cols
}

func (q *queryMaker) selectList(outer *sqlScope, depth int, cols []sqlColumn, named bool) string {
	from, s := q.from(outer, depth)
	where := q.where(s, depth)
	label := func(i int, e string) string {
		if named {
			return e + " as " + cols[i].name
		}
		return e
	}
	var list []string
	kind := q.n(20)
	switch {
	case kind < 12:
		for i, c := range cols {
			list = append(list, label(i, q.expr(c.typ, s, depth)))
		}
	case kind < 16: // groups
		var by []string
		for i, c := range cols {
			if c.typ == sqlBool || i%2 == 0 && q.n(3) > 0 {
				e := q.expr(c.typ, s, 0)
				if c.typ == sqlBool {
					e = q.pred(s, 0)
				}
				by = append(by, e)
				list = append(list, label(i, e))
				continue
			}
			list = append(list, label(i, q.aggregate(c.typ, s, depth)))
		}
		if len(by) > 0 {
			by = slices.Compact(by)
			for i, e := range by {
				if _, err := strconv.Atoi(strings.TrimPrefix(e, "-")); err == nil || e[0] == '\'' {
					by[i] = e + "::" + map[bool]string{true: "text", false: "int"}[e[0] == '\'']
					for j := range list {
						if list[j] == e || strings.HasPrefix(list[j], e+" as ") {
							list[j] = by[i] + list[j][len(e):]
						}
					}
				}
			}
			where += " group by " + strings.Join(by, ", ")
		}
		if q.rare(30) {
			where += " having " + q.aggregate(sqlInt, s, 0) + []string{" > ", " = ", " <> "}[q.n(3)] + q.constant(sqlInt)
		}
	case kind < 18: // windows: all rows of a peer group have the same value
		for i, c := range cols {
			e := q.expr(c.typ, s, depth)
			if c.typ == sqlInt && q.n(2) == 0 {
				over := "partition by " + q.expr([]sqlType{sqlInt, sqlText}[q.n(2)], s, 0)
				if q.n(2) == 0 {
					over += " order by " + q.expr([]sqlType{sqlInt, sqlText}[q.n(2)], s, 0)
				}
				f := []string{"rank()", "count(*)", "sum(" + q.expr(sqlInt, s, 0) + ")", "max(" + q.expr(sqlInt, s, 0) + ")", "dense_rank()"}[q.n(5)]
				e = f + " over (" + over + ")"
			}
			list = append(list, label(i, e))
		}
	case kind == 18:
		for i, c := range cols {
			list = append(list, label(i, q.expr(c.typ, s, depth)))
		}
		return "select distinct " + strings.Join(list, ", ") + from + where
	default:
		// The first row of a group in an order of all columns.
		for i, c := range cols {
			list = append(list, label(i, q.expr(c.typ, s, 0)))
		}
		by := make([]string, len(cols))
		for i := range by {
			by[i] = strconv.Itoa(i + 1)
		}
		inner := "select distinct on (1) " + strings.Join(list, ", ") + from + where + " order by " + strings.Join(by, ", ")
		return "select * from (" + inner + ") " + q.alias()
	}
	return "select " + strings.Join(list, ", ") + from + where
}

// statement is what is run in a transaction that is rolled back: the statement,
// then a query of the table that it changes.
func (q *queryMaker) statement() []string {
	q.budget = 6
	depth := 1 + q.n(3)
	change := q.rare(18)
	target := baseRels[q.n(3)]
	if change {
		q.targets = []string{target.alias}
	}
	var with string
	if q.rare(20) {
		for i := range 1 + q.n(2) {
			sql, cols := q.query(nil, depth-1, nil, true)
			name := "w" + strconv.Itoa(i+1)
			kind := []string{" as (", " as materialized (", " as not materialized ("}[q.n(3)]
			with += map[bool]string{true: "with ", false: ", "}[i == 0] + name + kind + sql + ")"
			q.with = append(q.with, sqlRel{name, cols})
		}
		with += " "
	}
	if !change {
		sql, _ := q.query(nil, depth, nil, true)
		return []string{with + sql}
	}
	name := q.alias()
	s := &sqlScope{rels: []sqlRel{{name, target.cols}}, names: target.cols}
	// Each row has at most one partner.
	var source, match string
	switch q.n(3) {
	case 1:
		others := slices.DeleteFunc(slices.Clone(baseRels[:3]), func(r sqlRel) bool { return r.alias == target.alias })
		other := others[q.n(len(others))]
		o := q.alias()
		source, match = other.alias+" "+o, name+".id = "+o+".id"
		s.rels = append(s.rels, sqlRel{o, other.cols})
	case 2:
		o := q.alias()
		from, inner := q.from(nil, depth-1)
		key := q.expr(sqlInt, inner, 0)
		if _, err := strconv.Atoi(key); err == nil {
			key += "::int"
		}
		source = "(select " + key + " as k, " + q.aggregate(sqlInt, inner, 0) + " as m, " + q.aggregate(sqlText, inner, 0) + " as u" + from + " group by 1) " + o
		match = name + ".k = " + o + ".k"
		s.rels = append(s.rels, sqlRel{o, []sqlColumn{{"k", sqlInt}, {"m", sqlInt}, {"u", sqlText}}})
	}
	s.names = nil // qualified only
	where := q.where(s, depth)
	if match != "" {
		if where == "" {
			where = " where " + match
		} else {
			where += " and " + match
		}
	}
	returning := " returning " + name + ".*"
	for _, r := range s.rels[1:] {
		returning += ", " + r.alias + ".*"
	}
	if q.rare(30) {
		returning = " returning " + q.expr(sqlInt, s, depth) + ", " + q.expr(sqlText, s, 0)
	}
	after := "select * from " + target.alias
	if q.n(2) == 0 {
		if source != "" {
			source = " using " + source
		}
		return []string{with + "delete from " + target.alias + " " + name + source + where + returning, after}
	}
	var set []string
	for _, c := range target.cols {
		if c.name == "v" || c.name == "w" || c.name == "s" && q.n(2) == 1 {
			set = append(set, c.name+" = "+q.expr(c.typ, s, depth))
		}
	}
	if source != "" {
		source = " from " + source
	}
	return []string{with + "update " + target.alias + " " + name + " set " + strings.Join(set, ", ") + source + where + returning, after}
}

// randomStatement is the statement of c, and the settings of goopg for it.
func randomStatement(c *choices) (stmts, settings []string) {
	q := &queryMaker{choices: c}
	stmts = q.statement()
	for _, name := range []string{"enable_hashjoin", "enable_mergejoin", "enable_nestloop", "enable_hashagg", "enable_partitionwise_join", "enable_partitionwise_aggregate"} {
		if q.rare(15) {
			value := "off"
			if strings.Contains(name, "partitionwise") {
				value = "on"
			}
			settings = append(settings, fmt.Sprintf("set local %s = %s", name, value))
		}
	}
	return stmts, settings
}
