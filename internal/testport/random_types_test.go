package testport

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Random statements over enums, composite types, arrays, domains and a type with an
// operator "=" and casts of the user, for TestPort_PostgresFdwRandomTypes.

const (
	sqlMood  sqlType = 'm' // an enum whose order is not that of its labels
	sqlPoint sqlType = 'p' // (x int, m mood, t text)
	sqlNest  sqlType = 'q' // (p pt, a int[])
	sqlInts  sqlType = 'A'
	sqlTexts sqlType = 'S'
	sqlMoods sqlType = 'M'
	sqlSmall sqlType = 'd' // a domain over int
	sqlDPt   sqlType = 'D' // a domain over pt
	sqlVer   sqlType = 'w' // (a int, b int) of which "=" compares only a
)

var typeNames = map[sqlType]string{sqlInt: "int", sqlText: "text", sqlBool: "bool", sqlMood: "mood", sqlPoint: "pt", sqlNest: "nest",
	sqlInts: "int[]", sqlTexts: "text[]", sqlMoods: "mood[]", sqlSmall: "small", sqlDPt: "dpt", sqlVer: "ver"}

var typesBefore = []string{
	"create type mood as enum ('zz', 'mm', 'aa', 'b c')",
	"create type pt as (x int, m mood, t text)",
	"create type nest as (p pt, a int[])",
	"create domain small as int check (value < 1000000)",
	"create domain dpt as pt check ((value).x is null or (value).x < 1000000)",
	"create type ver as (a int, b int)",
	"create function ver_eq(ver, ver) returns bool language sql immutable as 'select ($1).a = ($2).a'",
	"create operator = (leftarg = ver, rightarg = ver, function = ver_eq, commutator = =)",
	"create function ver_int(ver) returns int language sql immutable strict as 'select ($1).a * 10 + ($1).b'",
	"create cast (ver as int) with function ver_int(ver) as implicit",
	"create function mood_int(mood) returns int language sql immutable strict as $$select case $1 when 'zz' then 1 when 'mm' then 2 else 3 end$$",
	"create cast (mood as int) with function mood_int(mood) as assignment",
	"create function mood_text_eq(mood, text) returns bool language sql immutable as 'select left($1::text, 1) = left($2, 1)'",
	"create operator = (leftarg = mood, rightarg = text, function = mood_text_eq)",
}

var typeTables = randomTableSet{
	before: typesBefore,
	path:   ", public",
	tables: []randomTable{
		{"a", "id int, k int, m mood, p pt, a int[], d small, w ver, s text",
			`(1,0,'zz','(1,mm,a)','{1,2}',1,'(1,1)','a'),(2,1,'aa','(1,,)','{}',null,'(1,2)','zz'),(3,1,null,'(,,)','{NULL,3}',2,null,null),(4,2,'mm',null,null,2,'(2,)','b c'),` +
				`(5,null,'zz','(2,aa,"b c")','{2}',3,'(,)','mm'),(6,3,'b c','(3,zz,"")','{1,2,3}',0,'(3,0)',''),(7,3,'mm','(1,mm,a)','[2:3]={3,4}',5,'(2,2)','a,b')`, "list (k)"},
		{"b", "id int, k int, m mood, p pt, a text[], ms mood[], w ver",
			`(1,1,'zz','(1,mm,a)','{a,b}','{zz,aa}','(1,3)'),(2,1,'mm','(1,mm,)','{NULL}','{}',null),(3,2,null,null,null,null,'(2,2)'),(4,null,'aa','(,aa,zz)','{"a,b",""}','{NULL,mm}','(,1)'),` +
				`(5,4,'b c','(2,"b c","a""b")','{}','{"b c"}','(5,)'),(12,0,'aa','(,,)','{a}','{aa,zz}','(1,1)')`, "list (m)"},
		{"c", "id int, k int, q nest, dp dpt, m mood",
			`(1,1,'("(1,mm,a)","{1,2}")','(1,mm,a)','aa'),(2,null,'(,)','(,,)',null),(3,3,null,null,'zz'),(4,3,'("(,,)",{})','(2,zz,)','mm'),(11,0,'(,"{NULL}")','(3,,x)','aa')`, "range (id)"},
	},
	views: []string{
		"create view va as select id, k, coalesce(m, 'mm'::mood) as m, p, (p).t as s, w from a where k is not null",
		"create view vj as select a.id, b.m, b.p, b as r, c.dp, a.a || b.id as a from a left join b on a.id = b.id left join c on c.m = b.m",
	},
	statement: typeStatement,
}

var typeRels = []sqlRel{
	{"a", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"m", sqlMood}, {"p", sqlPoint}, {"a", sqlInts}, {"d", sqlSmall}, {"w", sqlVer}, {"s", sqlText}}},
	{"b", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"m", sqlMood}, {"p", sqlPoint}, {"a", sqlTexts}, {"ms", sqlMoods}, {"w", sqlVer}}},
	{"c", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"q", sqlNest}, {"dp", sqlDPt}, {"m", sqlMood}}},
	{"va", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"m", sqlMood}, {"p", sqlPoint}, {"s", sqlText}, {"w", sqlVer}}},
	{"vj", []sqlColumn{{"id", sqlInt}, {"m", sqlMood}, {"p", sqlPoint}, {"dp", sqlDPt}, {"a", sqlInts}}},
}

// TestPort_PostgresFdwRandomTypes is TestPort_PostgresFdwRandomQueries for columns of
// types of the user, whole rows, arrays and domains.
// GOOPG_RANDOM_TYPES=<first seed>:<number> runs other ones.
func TestPort_PostgresFdwRandomTypes(t *testing.T) {
	runRandomStatements(t, typeTables, "GOOPG_RANDOM_TYPES", 300, nil)
}

type typeMaker struct {
	*choices
	aliases, budget int
	changed         string // the table that the statement changes, which nothing else reads
}

func (m *typeMaker) pick(from ...string) string { return from[m.n(len(from))] }

func (m *typeMaker) alias() string {
	m.aliases++
	return "t" + strconv.Itoa(m.aliases)
}

func (m *typeMaker) column(typ sqlType, s *sqlScope) string {
	for up := s; up != nil; up = up.outer {
		if up != s && m.n(3) > 0 {
			break
		}
		var refs []string
		for _, r := range up.rels {
			for _, c := range r.cols {
				if c.typ == typ {
					refs = append(refs, r.alias+"."+c.name)
				}
			}
		}
		if len(refs) > 0 {
			return refs[m.n(len(refs))]
		}
	}
	return ""
}

func (m *typeMaker) constant(typ sqlType) string {
	switch typ {
	case sqlInt:
		return m.pick("1", "2", "0", "3", "null::int")
	case sqlText:
		return m.pick("'a'::text", "'zz'::text", "''::text", "null::text", "'mm'::text")
	case sqlBool:
		return m.pick("true", "false")
	case sqlMood:
		return m.pick("'mm'::mood", "'zz'::mood", "'aa'::mood", "'b c'::mood", "null::mood")
	case sqlPoint:
		return m.pick("'(1,mm,a)'::pt", "'(,,)'::pt", "null::pt", "row(1, 'mm', null)::pt", "row(2, 'aa', 'b c')::pt")
	case sqlNest:
		return m.pick("row('(1,mm,a)'::pt, '{1,2}')::nest", "'(,)'::nest", "null::nest")
	case sqlInts:
		return m.pick("'{1,2}'::int[]", "'{}'::int[]", "array[1, null]", "null::int[]", "'[0:1]={1,2}'::int[]")
	case sqlTexts:
		return m.pick("'{a,b}'::text[]", "'{}'::text[]", "array['a,b', null]", "null::text[]")
	case sqlMoods:
		return m.pick("'{zz,aa}'::mood[]", "'{}'::mood[]", "array['mm'::mood, null]", "null::mood[]")
	case sqlSmall:
		return m.pick("1::small", "2::small", "null::small")
	case sqlDPt:
		return m.pick("'(1,mm,a)'::dpt", "'(,,)'::dpt", "null::dpt")
	}
	return m.pick("'(1,1)'::ver", "'(1,2)'::ver", "'(2,)'::ver", "'(,)'::ver", "null::ver")
}

// ref is a column of the type or a constant.
func (m *typeMaker) ref(typ sqlType, s *sqlScope) string {
	if r := m.column(typ, s); r != "" {
		return r
	}
	return m.constant(typ)
}

func (m *typeMaker) row(s *sqlScope) string { return s.rels[m.n(len(s.rels))].alias }

func (m *typeMaker) expr(typ sqlType, s *sqlScope, depth int) string {
	if typ == sqlBool {
		return m.pred(s, depth)
	}
	kind := m.n(12)
	if depth <= 0 || kind < 5 {
		return m.ref(typ, s)
	}
	d := depth - 1
	switch kind {
	case 5:
		return m.constant(typ)
	case 6:
		return "coalesce(" + m.expr(typ, s, d) + ", " + m.expr(typ, s, d) + ")"
	case 7:
		if m.n(2) == 0 {
			on := m.comparable()
			return "case " + m.expr(on, s, d) + " when " + m.expr(on, s, d) + " then " + m.expr(typ, s, d) + " when " + m.constant(on) + " then " + m.expr(typ, s, d) + " end"
		}
		return "case when " + m.pred(s, d) + " then " + m.expr(typ, s, d) + " else " + m.expr(typ, s, d) + " end"
	case 8:
		return "nullif(" + m.expr(typ, s, d) + ", " + m.expr(typ, s, d) + ")"
	case 9:
		if m.budget > 0 {
			m.budget--
			from, in := m.from(s, d)
			if aggregates(typ) {
				return "(select " + m.pick("max", "min") + "(" + m.expr(typ, in, 0) + ")" + from + m.where(in, d) + ")"
			}
			return "(select " + m.expr(typ, in, d) + from + m.where(in, d) + " order by 1 limit 1)"
		}
	}
	e := func(t sqlType) string { return m.expr(t, s, d) }
	var forms []string
	add := func(f ...string) { forms = append(forms, f...) }
	// Each form asks for what it needs, so only the chosen one is made.
	which := m.n(8)
	switch typ {
	case sqlInt:
		switch which {
		case 0:
			add("(" + e(sqlPoint) + ").x")
		case 1:
			add("(" + e(sqlInts) + ")[" + m.pick("1", "2", "0") + "]")
		case 2:
			add("cardinality(" + e([]sqlType{sqlInts, sqlTexts, sqlMoods}[m.n(3)]) + ")")
		case 3:
			add("(" + e(sqlVer) + ")." + m.pick("a", "b"))
		case 4:
			add("(" + e(sqlSmall) + " + 1)")
		case 5:
			add(e(sqlMood) + "::int")
		case 6:
			add("(" + e(sqlDPt) + ").x")
		default:
			add("(" + e(sqlVer) + " + " + e(sqlInt) + ")")
		}
	case sqlText:
		from := []sqlType{sqlMood, sqlPoint, sqlInts, sqlVer, sqlNest, sqlMoods, sqlDPt}[m.n(7)]
		switch which {
		case 0:
			add("(" + e(sqlPoint) + ").t")
		case 1:
			add("(" + e(sqlTexts) + ")[" + m.pick("1", "2") + "]")
		case 2:
			add(m.row(s) + "::text")
		case 3:
			add("row_to_json(" + m.row(s) + ")::text")
		case 4:
			add("array_to_string(" + e([]sqlType{sqlInts, sqlTexts, sqlMoods}[m.n(3)]) + ", '/', '-')")
		case 5:
			add("(" + e(sqlMood) + " || " + e(sqlText) + ")")
		default:
			add("(" + e(from) + ")::text")
		}
	case sqlMood:
		switch which {
		case 0, 1:
			add("(" + e(sqlPoint) + ").m")
		case 2:
			add("(" + e(sqlMoods) + ")[1]")
		case 3:
			add(m.pick("greatest", "least") + "(" + e(sqlMood) + ", " + e(sqlMood) + ")")
		case 4:
			add("(" + e(sqlDPt) + ").m")
		default:
			add("((" + e(sqlNest) + ").p).m")
		}
	case sqlPoint:
		switch which {
		case 0, 1, 2:
			add("row(" + e(sqlInt) + ", " + e(sqlMood) + ", " + e(sqlText) + ")::pt")
		case 3:
			add("(" + e(sqlNest) + ").p")
		default:
			add("(" + e(sqlDPt) + ")::pt")
		}
	case sqlNest:
		add("row(" + e(sqlPoint) + ", " + e(sqlInts) + ")::nest")
	case sqlDPt:
		add("(" + e(sqlPoint) + ")::dpt")
	case sqlSmall:
		add("(" + e(sqlInt) + ")::small")
	case sqlVer:
		add("row(" + e(sqlInt) + ", " + e(sqlInt) + ")::ver")
	default:
		elem := map[sqlType]sqlType{sqlInts: sqlInt, sqlTexts: sqlText, sqlMoods: sqlMood}[typ]
		switch which {
		case 0, 1:
			add("(" + e(typ) + " || " + e(typ) + ")")
		case 2:
			add("(" + e(typ) + " || " + e(elem) + ")")
		case 3:
			add("(" + e(elem) + " || " + e(typ) + ")")
		case 4:
			add("array[" + e(elem) + ", " + e(elem) + "]")
		case 5:
			add("array_remove(" + e(typ) + ", " + e(elem) + ")")
		case 6:
			add("(" + e(typ) + ")[1:2]")
		default:
			if m.budget > 0 {
				m.budget--
				from, in := m.from(s, d)
				add("array(select " + m.expr(elem, in, d) + from + m.where(in, d) + " order by 1)")
			} else {
				add("array[" + e(elem) + "]")
			}
		}
	}
	return forms[0]
}

// aggregates tells whether max and min give the type back: over a composite type the
// result is a record.
func aggregates(t sqlType) bool {
	return t != sqlDPt && t != sqlSmall && t != sqlVer && t != sqlPoint && t != sqlNest
}

func (m *typeMaker) comparable() sqlType {
	return []sqlType{sqlInt, sqlMood, sqlPoint, sqlVer, sqlInts, sqlText, sqlMoods, sqlSmall, sqlTexts, sqlDPt, sqlNest}[m.n(11)]
}

func (m *typeMaker) pred(s *sqlScope, depth int) string {
	typ := m.comparable()
	d := depth - 1
	kind := m.n(24)
	if depth <= 0 && kind > 13 {
		kind = 0
	}
	e := func(t sqlType) string { return m.expr(t, s, d) }
	switch kind {
	case 0, 1, 2:
		return e(typ) + " = " + e(typ)
	case 3:
		if typ == sqlVer { // is not unique with the cast to int
			return e(typ) + " = " + e(typ)
		}
		return e(typ) + m.pick(" < ", " <> ", " >= ") + e(typ)
	case 4, 5:
		return "(" + e(typ) + ") is " + m.pick("null", "not null")
	case 6, 7:
		if typ == sqlVer {
			return e(typ) + " in (" + e(typ) + ", " + m.constant(typ) + ")"
		}
		return e(typ) + m.pick(" in (", " not in (") + e(typ) + ", " + m.constant(typ) + ")"
	case 8, 9:
		return e(typ) + m.pick(" is distinct from ", " is not distinct from ") + e(typ)
	case 10:
		return m.row(s) + m.pick(" is null", " is not null", " is distinct from null")
	case 11:
		elem := []sqlType{sqlInt, sqlText, sqlMood}[m.n(3)]
		return e(elem) + m.pick(" = any (", " <> all (", " = all (") + e(map[sqlType]sqlType{sqlInt: sqlInts, sqlText: sqlTexts, sqlMood: sqlMoods}[elem]) + ")"
	case 12:
		array := []sqlType{sqlInts, sqlTexts, sqlMoods}[m.n(3)]
		return e(array) + m.pick(" @> ", " && ", " <@ ") + e(array)
	case 13: // through the casts and the operator of the user
		switch m.n(4) {
		case 0:
			return e(sqlMood) + "::int" + m.pick(" = ", " < ", " is distinct from ") + e(sqlVer)
		case 1:
			return e(sqlMood) + " = " + e(sqlText)
		case 2:
			return e(sqlVer) + " > " + e(sqlInt)
		}
		return e(sqlMood) + " in ('zz', 'aa')"
	case 14, 15:
		return "(" + m.pred(s, d) + m.pick(" or ", " and ") + m.pred(s, d) + ")"
	case 16:
		return "not (" + m.pred(s, d) + ")"
	case 17:
		other := m.comparable()
		if typ == sqlVer || other == sqlVer { // needs a btree operator family
			typ, other = sqlPoint, sqlMood
		}
		return "(" + e(typ) + ", " + e(other) + ") " + m.pick("=", "<>") + " (" + e(typ) + ", " + e(other) + ")"
	case 18:
		return "(" + m.pred(s, d) + ") is " + m.pick("true", "not true", "unknown")
	}
	if m.budget <= 0 {
		return e(typ) + " = " + m.constant(typ)
	}
	m.budget--
	from, in := m.from(s, d)
	switch kind {
	case 19, 20:
		return m.pick("", "not ") + "exists (select 1" + from + m.where(in, depth) + ")"
	case 21:
		other := m.comparable()
		if typ == sqlVer || other == sqlVer {
			typ, other = sqlMood, sqlInts
		}
		return "(" + e(typ) + ", " + e(other) + ")" + m.pick(" in ", " not in ") + "(select " + m.expr(typ, in, d) + ", " + m.expr(other, in, d) + from + m.where(in, d) + ")"
	}
	if typ == sqlVer {
		return e(typ) + " in (select " + m.expr(typ, in, d) + from + m.where(in, d) + ")"
	}
	return e(typ) + m.pick(" in ", " not in ", " = any ") + "(select " + m.expr(typ, in, d) + from + m.where(in, d) + ")"
}

func (m *typeMaker) where(s *sqlScope, depth int) string {
	var conds []string
	for range []int{0, 1, 1, 2}[m.n(4)] {
		conds = append(conds, m.pred(s, depth))
	}
	if len(conds) == 0 {
		return ""
	}
	return " where " + strings.Join(conds, " and ")
}

func (m *typeMaker) item(outer *sqlScope, depth int) (string, sqlRel) {
	name := m.alias()
	if m.n(4) == 3 && depth > 0 && m.budget > 0 {
		m.budget--
		sql, cols := m.query(outer, depth-1)
		return "(" + sql + ") " + name, sqlRel{name, cols}
	}
	rels := typeRels
	if m.changed != "" {
		rels = slices.DeleteFunc(slices.Clone(typeRels), func(r sqlRel) bool { return r.alias == m.changed || r.alias[0] == 'v' })
	}
	r := rels[m.n(len(rels))]
	return r.alias + " " + name, sqlRel{name, r.cols}
}

func (m *typeMaker) from(outer *sqlScope, depth int) (string, *sqlScope) {
	sql, rel := m.item(outer, depth)
	s := &sqlScope{rels: []sqlRel{rel}, outer: outer}
	for n := m.n(3); n > 0 && m.budget > 0; n-- {
		m.budget--
		right, rel := m.item(outer, depth)
		kind := m.pick(" join ", " left join ", " left join ", " right join ", " full join ")
		rs := &sqlScope{rels: []sqlRel{rel}}
		ls := &sqlScope{rels: s.rels}
		// The types that both have, so that columns meet.
		var both []sqlType
		for _, c := range rel.cols {
			if m2 := (&typeMaker{choices: &choices{}}); m2.column(c.typ, ls) != "" && (kind != " full join " || c.typ != sqlVer) {
				both = append(both, c.typ)
			}
		}
		on := "true"
		if len(both) > 0 {
			typ := both[m.n(len(both))]
			on = m.column(typ, ls) + " = " + m.column(typ, rs)
		} else if kind == " full join " {
			kind = " left join "
		}
		s.rels = append(slices.Clone(s.rels), rel)
		if kind != " full join " && m.n(3) == 2 {
			extra := m.pred(s, depth-1)
			if m.n(3) == 2 {
				on = extra
			} else {
				on += " and " + extra
			}
		}
		sql += kind + right + " on " + on
	}
	return " from " + sql, s
}

// query is a SELECT whose rows do not depend on the plan.
func (m *typeMaker) query(outer *sqlScope, depth int) (string, []sqlColumn) {
	from, s := m.from(outer, depth)
	var cols []sqlColumn
	var list []string
	kind := m.n(12)
	where := m.where(s, depth)
	var by []string
	for i := range 1 + m.n(4) {
		typ := m.comparable()
		if m.rare(15) {
			typ = sqlBool
		}
		var e string
		switch {
		case kind < 9:
			e = m.expr(typ, s, depth)
		case i%2 == 0: // a group: a column, for an expression may be constant
			if e = m.column(typ, s); e == "" {
				typ = s.rels[0].cols[0].typ
				e = s.rels[0].alias + "." + s.rels[0].cols[0].name
			}
			by = append(by, e)
		default:
			in := &sqlScope{rels: s.rels}
			switch n := m.n(6); {
			case n < 2 && aggregates(typ) && typ != sqlBool:
				e = m.pick("max", "min") + "(" + m.expr(typ, in, 1) + ")"
			case n == 2:
				typ, e = sqlInt, "count(distinct "+m.expr(typ, in, 0)+")::int"
			case n == 3:
				typ, e = sqlInt, "count("+m.row(in)+")::int"
			case n == 4:
				arg := m.expr(sqlMood, in, 1)
				typ, e = sqlMoods, "array_agg("+arg+" order by "+arg+")"
			default:
				typ, e = sqlInt, "sum("+m.expr(sqlInt, in, 1)+")::int"
			}
		}
		name := "c" + strconv.Itoa(i+1)
		cols = append(cols, sqlColumn{name, typ})
		list = append(list, e+" as "+name)
	}
	sql := "select "
	if kind == 8 {
		sql += "distinct "
	}
	sql += strings.Join(list, ", ") + from + where
	if len(by) > 0 {
		sql += " group by " + strings.Join(by, ", ")
	}
	if m.rare(20) {
		order := make([]string, len(cols))
		for i := range order {
			order[i] = strconv.Itoa(i+1) + m.pick("", " desc", " nulls first")
		}
		sql += " order by " + strings.Join(order, ", ") + " limit " + strconv.Itoa(1+m.n(5))
	}
	return sql, cols
}

func (m *typeMaker) change() []string {
	target := typeRels[m.n(3)]
	m.changed = target.alias
	name := m.alias()
	s := &sqlScope{rels: []sqlRel{{name, target.cols}}}
	from, match := "", ""
	if m.n(2) == 1 { // the ids are unique
		others := slices.DeleteFunc(slices.Clone(typeRels[:3]), func(r sqlRel) bool { return r.alias == target.alias })
		o := others[m.n(2)]
		x := m.alias()
		s.rels = append(s.rels, sqlRel{x, o.cols})
		from, match = o.alias+" "+x, name+".id = "+x+".id"
	}
	where := m.where(s, 1)
	if match != "" {
		where = strings.TrimSuffix(" where "+match+" and "+strings.TrimPrefix(where, " where "), " and ")
	}
	returning := " returning " + m.pick(name+".*", name, m.expr(m.comparable(), s, 1)+", "+name+".id", "old, new", "old.id, new."+target.cols[3].name)
	after := "select t, t.* from " + target.alias + " t"
	switch m.n(4) {
	case 0:
		if from != "" {
			from = " using " + from
		}
		return []string{"delete from " + target.alias + " " + name + from + where + returning, after}
	case 1:
		var cols, vals []string
		in := &sqlScope{}
		sql, scope := "", in
		if from != "" {
			in.rels = s.rels[1:]
			sql, scope = " from "+from+m.where(in, 1), in
		}
		for _, c := range target.cols {
			cols = append(cols, c.name)
			switch {
			case c.name == "id" && from != "":
				vals = append(vals, s.rels[1].alias+".id + 100")
			case c.name == "id":
				vals = append(vals, "100")
			case len(in.rels) == 0:
				vals = append(vals, m.constant(c.typ))
			default:
				vals = append(vals, m.expr(c.typ, scope, 1))
			}
		}
		return []string{"insert into " + target.alias + " as " + name + " (" + strings.Join(cols, ", ") + ") select " + strings.Join(vals, ", ") + sql + " returning " + name + ", " + name + ".*", after}
	}
	var set []string
	for _, c := range target.cols[2:] {
		if c.typ == sqlMood && target.alias == "b" || m.n(2) == 0 { // not the partition key
			continue
		}
		value := m.expr(c.typ, s, 2)
		if m.n(3) == 2 {
			switch c.typ {
			case sqlPoint:
				set = append(set, c.name+".x = "+m.expr(sqlInt, s, 1), c.name+".t = "+m.expr(sqlText, s, 1))
				continue
			case sqlInts:
				set = append(set, c.name+"[2] = "+m.expr(sqlInt, s, 1))
				continue
			case sqlVer:
				set = append(set, c.name+".b = "+m.expr(sqlInt, s, 1))
				continue
			case sqlNest:
				set = append(set, c.name+".p.t = "+m.expr(sqlText, s, 1))
				continue
			}
		}
		set = append(set, c.name+" = "+value)
	}
	if len(set) == 0 {
		set = []string{"k = " + name + ".k"}
	}
	if from != "" {
		from = " from " + from
	}
	return []string{"update " + target.alias + " " + name + " set " + strings.Join(set, ", ") + from + where + returning, after}
}

func typeStatement(c *choices) (stmts, settings []string) {
	m := &typeMaker{choices: c, budget: 5}
	if m.rare(20) {
		stmts = m.change()
	} else {
		sql, _ := m.query(nil, 1+m.n(3))
		stmts = []string{sql}
	}
	for _, name := range []string{"enable_hashjoin", "enable_mergejoin", "enable_nestloop", "enable_hashagg", "enable_partitionwise_join", "enable_partitionwise_aggregate"} {
		if m.rare(15) {
			settings = append(settings, fmt.Sprintf("set local %s = %v", name, strings.Contains(name, "wise")))
		}
	}
	return stmts, settings
}
