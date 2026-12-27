package testport

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// Random calls of built-in functions, operators and casts over columns of many types,
// for TestPort_PostgresFdwRandomFunctions.

const (
	fnChar    sqlType = 'c'
	fnVarchar sqlType = 'v'
	fnName    sqlType = 'n'
	fnNum     sqlType = 'e'
	fnFloat   sqlType = 'f'
	fnDate    sqlType = 'D'
	fnStamp   sqlType = 'T'
	fnSpan    sqlType = 'Y'
	fnInet    sqlType = 'h'
	fnJSON    sqlType = 'j'
	fnRange   sqlType = 'r'
	fnBytes   sqlType = 'x'
	fnBits    sqlType = 'u'
	fnChars   sqlType = 'C'
	fnDates   sqlType = 'E'
	fnNums    sqlType = 'N'
)

// fnTypes are the types with some constants.
var fnTypes = map[sqlType][]string{
	sqlInt:    {"0", "1", "2", "3", "-1", "null::int"},
	sqlText:   {"''::text", "'a'::text", "'ab '::text", "' b'::text", "'10.0.0.1/32'::text", "null::text"},
	sqlBool:   {"true", "false", "null::bool"},
	fnChar:    {"'a'::char(4)", "'ab'::char(4)", "''::char(4)", "'b c'::char(4)", "null::char(4)"},
	fnVarchar: {"'a'::varchar", "'ab '::varchar(5)", "null::varchar"},
	fnName:    {"'ab'::name", "'q r'::name"},
	fnNum:     {"1.50", "0.0", "-2.25", "3::numeric", "null::numeric"},
	fnFloat:   {"1.5::float8", "0::float8", "'nan'::float8", "1e20::float8", "null::float8"},
	fnDate:    {"'2020-01-31'::date", "'1999-12-31'::date", "null::date"},
	fnStamp:   {"'2020-02-29 12:30'::timestamp", "'1999-12-31 23:59:59.5'::timestamp", "null::timestamp"},
	fnSpan:    {"'1 day'::interval", "'1 mon -2 hours'::interval", "'0'::interval", "null::interval"},
	fnInet:    {"'10.0.0.1'::inet", "'10.0.0.0/8'::inet", "'::1'::inet", "null::inet"},
	fnJSON:    {`'{"a": 1}'::jsonb`, "'[1, null]'::jsonb", "'null'::jsonb", `'"ab"'::jsonb`, "null::jsonb"},
	fnRange:   {"'[1,5)'::int4range", "'empty'::int4range", "'(,3)'::int4range", "null::int4range"},
	fnBytes:   {`'\x6162'::bytea`, "''::bytea", "null::bytea"},
	fnBits:    {"b'101'", "b'010'", "null::bit(3)"},
	fnChars:   {"'{a,b}'::char(4)[]", "'{}'::char(4)[]", "null::char(4)[]"},
	fnDates:   {"'{2020-01-31,null}'::date[]", "'{}'::date[]"},
	fnNums:    {"'{1.5,2}'::numeric[]", "'{null}'::numeric[]"},
}

// fnForms are the expressions for each type; "%" and the letter of a type stand for an
// argument.
var fnForms = map[sqlType][]string{
	sqlInt: {"length(%c)", "length(%t)", "octet_length(%c)", "octet_length(%v)", "strpos(%t, %t)", "strpos(%c, %t)", "position(%c in %t)", "ascii(%c)", "(%i + %i)", "(%i - %i)",
		"abs(%i)", "mod(%i, 3)", "(%D - %D)", "extract(year from %D)::int", "extract(dow from %T)::int", "date_part('month', %D)::int", "masklen(%h)", "family(%h)", "lower(%r)", "upper(%r)",
		"length(%x)", "array_length(%C, 1)", "cardinality(%N)", "array_position(%C, %c)", "array_position(%E, %D)", "%e::int", "jsonb_array_length('[1,2]' || %j)", "coalesce(%i, %i)",
		"nullif(%i, %i)", "greatest(%i, %i)", "length(%n)", "sign(%i)::int", "trunc(%e)::int", "bit_length(%x)", "bit_count(%u)::int", "regexp_count(%c, 'b')", "get_byte(%x || 'z', 0)", "case when %b then %i else %i end"},
	sqlText: {"%c::text", "%v::text", "%n::text", "%h::text", "%D::text", "%T::text", "%Y::text", "%j::text", "%r::text", "%x::text", "%u::text", "%e::text", "%f::text", "%b::text", "%C::text", "%E::text", "%N::text",
		"(%t || %t)", "(%c || %t)", "(%c || %c)", "(%v || %c)", "(%h || %t)", "(%D || %t)", "(%T || %t)", "(%t || %Y)", "(%t || %b)", "(%e || %t)", "(%f || %t)", "(%t || %r)", "(%n || %t)", "(%i || %t)", "(%x::text || %t)",
		"lower(%c)", "upper(%t)", "initcap(%c)", "substr(%c, %i)", "substr(%t, 1, 2)", "substring(%c from 2 for 2)", "left(%c, 3)", "right(%c, 2)", "lpad(%c, 5, '*')", "rpad(%c, 6, '.')", "btrim(%c)", "ltrim(%t)",
		"rtrim(%c, 'b')", "reverse(%c)", "repeat(%c, 2)", "replace(%c, ' ', '_')", "translate(%c, 'a ', 'x_')", "split_part(%c, 'b', 1)", "md5(%c)", "md5(%t)", "quote_literal(%c)", "quote_ident(%c)", "quote_nullable(%h)",
		"concat(%c, %h, %b)", "concat_ws('-', %c, %D, %e)", "format('%%s|%%L', %c, %h)", "overlay(%c placing 'X' from 2)", "regexp_replace(%c, ' +$', '#')", "to_char(%D, 'YYYY Mon')", "to_char(%T, 'HH24:MI:SS')",
		"to_char(%e, '990.99')", "to_char(%i, 'S09')", "host(%h)", "abbrev(%h)", "text(%h)", "encode(%x, 'hex')", "(%j ->> 'a')", "(%j ->> 0)", "jsonb_typeof(%j)", "array_to_string(%C, ',')", "array_to_string(%E, ',', '*')",
		"coalesce(%t, %c)", "coalesce(%h::text, %t)", "nullif(%t, %t)", "greatest(%t, %t)", "case when %b then %c else %t end", "to_json(%c)::text", "to_json(%D)::text", "row_to_json(row(%c, %h))::text", "row(%c, %D, %h)::text",
		"starts_with(%c, 'a ')::text", "to_hex(%i)", "chr(65 + abs(%i))"},
	sqlBool: {"(%c = %c)", "(%c = %t)", "(%c < %c)", "(%t >= %t)", "(%v = %c)", "(%n = %t)", "(%h = %h)", "(%h << '10.0.0.0/8'::inet)", "(%h > %h)", "(%e = %i)", "(%f = %e)", "(%f > %f)", "(%D < %T)", "(%D = %D)", "(%T > %D)",
		"(%Y = %Y)", "(%Y > %Y)", "(%j @> %j)", "(%j = %j)", "(%j ? 'a')", "(%r @> %i)", "(%r && %r)", "(%r = %r)", "isempty(%r)", "(%x = %x)", "(%u = %u)", "(%C @> %C)", "(%c = any (%C))", "(%D = any (%E))", "(%e = any (%N))",
		"(%C = %C)", "(%c like 'a%%')", "(%c ~ ' $')", "(%t like %t || '%%')", "(%c in (%c, 'ab'))", "(%c in ('a', 'ab ', null))", "(%t in ('a', %t))", "(%h in ('10.0.0.1', %h))", "(%D between %D and %D)", "(%c is distinct from %c)",
		"(%h is null)", "(%c is not null)", "(%b and %b)", "(%b or %b)", "(not %b)", "(%b is true)", "(%i < %i)", "(%i = %e)", "coalesce(%b, false)", "(%e <> all (%N))", "((%c, %i) = (%c, %i))", "((%D, %i) < (%D, %i))"},
	fnChar:    {"%t::char(4)", "%h::text::char(4)", "coalesce(%c, 'x')", "nullif(%c, %c)", "greatest(%c, %c)", "case when %b then %c end", "%i::char(4)", "(%C)[1]"},
	fnVarchar: {"%t::varchar(4)", "%c::varchar", "coalesce(%v, 'q ')", "%h::varchar"},
	fnName:    {"%c::name", "%t::name"},
	fnNum:     {"(%e + %e)", "(%e * %i)", "(%e - %i)", "round(%e, 1)", "abs(%e)", "%i::numeric", "coalesce(%e, %i)", "greatest(%e, %i)", "trunc(%e)", "extract(epoch from %Y)", "(%N)[1]", "nullif(%e, %i)", "%e::numeric(8,1)", "ceil(%e)"},
	fnFloat:   {"(%f + %i)", "(%f * %e)", "%e::float8", "abs(%f)", "%i::float8", "coalesce(%f, %i)", "date_part('hour', %T)", "greatest(%f, %e)"},
	fnDate:    {"(%D + %i)", "(%D - %i)", "%T::date", "coalesce(%D, %D)", "greatest(%D, %D)", "make_date(2020, 1 + abs(%i) %% 12, 1)", "(%E)[1]", "case when %b then %D else %D end"},
	fnStamp:   {"(%D + %Y)", "(%T - %Y)", "%D::timestamp", "date_trunc('month', %T)", "date_trunc('day', %D::timestamp)", "coalesce(%T, %D)", "least(%T, %D)"},
	fnSpan:    {"(%T - %T)", "(%Y + %Y)", "(%Y * %i)", "age(%T, %T)", "make_interval(days => %i)", "justify_hours(%Y)", "(- %Y)", "coalesce(%Y, '3 h')", "(%T - %D)"},
	fnInet:    {"set_masklen(%h, 8)", "network(%h)::inet", "broadcast(%h)", "coalesce(%h, '1.2.3.4')", "netmask(%h)", "greatest(%h, %h)", "case when %b then %h end"},
	fnJSON: {"(%j || %j)", "to_jsonb(%c)", "to_jsonb(%h)", "to_jsonb(%D)", "to_jsonb(%e)", "to_jsonb(%C)", "to_jsonb(%b)", "jsonb_build_object('k', %c, 'd', %T)", "jsonb_build_array(%i, %t, %h, %r)", "(%j -> 'a')", "(jsonb_build_object('a', %i) - 'a')",
		"to_jsonb(row(%c, %e))", "coalesce(%j, '{}')", "jsonb_strip_nulls(%j)"},
	fnRange:  {"int4range(%i, null)", "(%r * %r)", "coalesce(%r, 'empty')", "range_merge(%r, %r)", "int4range(1, 2 + abs(%i), '[]')"},
	fnBytes:  {"(%x || %x)", "convert_to(%c, 'UTF8')", "convert_to(%t, 'UTF8')", "substr(%x, 1, 1)", "coalesce(%x, 'q')", "sha256(%x)", "decode(encode(%x, 'base64'), 'base64')"},
	fnBits:   {"(%u & %u)", "(%u | %u)", "(~ %u)", "(%u << 1)", "%i::bit(3)"},
	fnChars:  {"(%C || %c)", "(%c || %C)", "(%C || %C)", "array[%c, %c]", "array_append(%C, %c)", "array_remove(%C, %c)", "array_replace(%C, 'a', %c)", "(%C)[1:1]", "coalesce(%C, '{}')", "array[%c] || 'z'::char(4)"},
	fnDates:  {"(%E || %D)", "array[%D, %D]", "array_prepend(%D, %E)", "array_remove(%E, %D)", "(%E || %E)"},
	fnNums:   {"(%N || %e)", "(%N || %i)", "array[%e, %i]", "array_append(%N, %i)", "array_cat(%N, %N)", "(%i || %N)"},
}

// fnOrder has the types in a fixed order.
var fnOrder = []sqlType{sqlInt, sqlText, sqlBool, fnChar, fnVarchar, fnName, fnNum, fnFloat, fnDate, fnStamp, fnSpan, fnInet, fnJSON, fnRange, fnBytes, fnBits, fnChars, fnDates, fnNums}

var fnTables = randomTableSet{
	path: ", public",
	tables: []randomTable{
		{"a", "id int, k int, c char(4), v varchar(5), t text, h inet, dt date, ts timestamp, e numeric(6,2), ca char(4)[]",
			`(1,0,'ab','ab ','ab','10.0.0.1','2020-01-31','2020-01-31 00:00',1.50,'{a,ab}'),(2,1,'','','',null,'1999-12-31','2020-02-29 12:30',0,'{}'),(3,1,null,null,null,'::1',null,null,null,null),` +
				`(4,2,'b c','b','b c','10.0.0.0/8','2020-02-29',null,-2.25,'{NULL}'),(5,null,'a','a','a ','10.0.0.1','2020-01-31','1999-12-31 23:59:59.5',3,'{"b c"}'),(6,3,'abcd','abcd','{a}',null,null,'2020-01-31 00:00',1.50,'{ab,a}')`, "list (k)"},
		{"b", "id int, k int, n name, f float8, y interval, j jsonb, r int4range, c char(6), da date[], u bit(3)",
			`(1,1,'ab',1.5,'1 day','{"a": 1}','[1,5)','ab','{2020-01-31}','101'),(2,null,'a','nan','24 hours','[1, null]','empty','a','{}','010'),(3,3,null,null,null,null,null,null,null,null),` +
				`(4,2,'b c',0,'1 mon -2 hours','"ab"','(,3)','','{NULL,1999-12-31}','000'),(7,4,'q r',1e20,'0','null','[3,4)','b c','{2020-02-29}','111')`, "range (id)"},
		{"c", "id int, k int, b bool, x bytea, c char(4), h inet, na numeric[], i int, v varchar(8)",
			`(1,2,true,'\x6162','ab','10.0.0.1/8','{1.5,2}',1,'10.0.0.1'),(2,0,false,'','b c','10.0.0.1','{}',0,'ab  '),(3,null,null,null,null,null,null,null,null),(5,1,true,'\x00ff','','::1','{NULL}',5,''),(6,5,false,'\x20','a','1.2.3.4','{3}',-1,'a')`, "list (k)"},
	},
	views: []string{
		"create view va as select id, md5(c) as t, c || '|' as c1, h::text as ht, dt + 1 as dt from a where k is not null",
	},
	statement: fnStatement,
}

var fnRels = []sqlRel{
	{"a", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"c", fnChar}, {"v", fnVarchar}, {"t", sqlText}, {"h", fnInet}, {"dt", fnDate}, {"ts", fnStamp}, {"e", fnNum}, {"ca", fnChars}}},
	{"b", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"n", fnName}, {"f", fnFloat}, {"y", fnSpan}, {"j", fnJSON}, {"r", fnRange}, {"c", fnChar}, {"da", fnDates}, {"u", fnBits}}},
	{"c", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"b", sqlBool}, {"x", fnBytes}, {"c", fnChar}, {"h", fnInet}, {"na", fnNums}, {"i", sqlInt}, {"v", fnVarchar}}},
	{"va", []sqlColumn{{"id", sqlInt}, {"t", sqlText}, {"c1", sqlText}, {"ht", sqlText}, {"dt", fnDate}}},
}

// TestPort_PostgresFdwRandomFunctions is TestPort_PostgresFdwRandomQueries for calls of
// built-in functions. GOOPG_RANDOM_FUNCTIONS=<first seed>:<number> runs other ones.
func TestPort_PostgresFdwRandomFunctions(t *testing.T) {
	runRandomStatements(t, fnTables, "GOOPG_RANDOM_FUNCTIONS", 300, nil)
}

type fnMaker struct {
	*choices
	aliases, sublinks int
}

func (m *fnMaker) alias() string {
	m.aliases++
	return "t" + strconv.Itoa(m.aliases)
}

func (m *fnMaker) expr(typ sqlType, s *sqlScope, depth int) string {
	if depth > 0 && m.n(3) > 0 {
		forms := fnForms[typ]
		return m.fill(forms[m.n(len(forms))], s, depth-1)
	}
	var refs []string
	for up := s; up != nil; up = up.outer {
		for _, r := range up.rels {
			for _, c := range r.cols {
				if c.typ == typ {
					refs = append(refs, r.alias+"."+c.name)
				}
			}
		}
		if len(refs) > 0 && m.n(3) > 0 {
			break
		}
	}
	if len(refs) > 0 && m.n(5) > 0 {
		return refs[m.n(len(refs))]
	}
	if depth > 0 && m.sublinks > 0 && m.n(6) == 0 {
		m.sublinks--
		from, in := m.from(s, 1)
		return "(select " + m.aggregate(typ, in, depth-1) + from + m.where(in, depth-1) + ")"
	}
	values := fnTypes[typ]
	return values[m.n(len(values))]
}

func (m *fnMaker) fill(form string, s *sqlScope, depth int) string {
	var out strings.Builder
	for i := 0; i < len(form); i++ {
		switch {
		case form[i] != '%':
			out.WriteByte(form[i])
		case form[i+1] == '%':
			out.WriteByte('%')
			i++
		default:
			i++
			out.WriteString(m.expr(sqlType(form[i]), s, depth))
		}
	}
	return out.String()
}

// aggregate is a value of the type out of many rows, the same in any order of them.
func (m *fnMaker) aggregate(typ sqlType, s *sqlScope, depth int) string {
	in := &sqlScope{rels: s.rels}
	switch typ {
	case sqlInt:
		return m.fill([]string{"count(*)::int", "count(distinct %c)::int", "count(%h)::int", "sum(%i)::int", "max(length(%c))"}[m.n(5)], in, depth)
	case sqlText:
		e := m.expr([]sqlType{fnChar, sqlText, fnVarchar}[m.n(3)], in, depth)
		return []string{"min(" + e + "::text)", "string_agg(" + e + ", ',' order by " + e + ")", "max(" + e + ")::text"}[m.n(3)]
	case sqlBool:
		return []string{"bool_and(", "bool_or("}[m.n(2)] + m.expr(typ, in, depth) + ")"
	case fnChar, fnDate, fnStamp, fnSpan, fnInet, fnNum, fnFloat:
		return []string{"min(", "max("}[m.n(2)] + m.expr(typ, in, depth) + ")"
	case fnChars:
		e := m.expr(fnChar, in, depth)
		return "array_agg(" + e + " order by " + e + ")"
	case fnDates:
		e := m.expr(fnDate, in, depth)
		return "array_agg(" + e + " order by " + e + ")"
	}
	e := m.expr(typ, in, 0)
	if typ == fnNums {
		return "max(" + e + ")"
	}
	return "(array_agg(" + e + " order by " + e + "))[1]"
}

func (m *fnMaker) from(outer *sqlScope, most int) (string, *sqlScope) {
	s := &sqlScope{outer: outer}
	sql := ""
	for i := range 1 + m.n(most) {
		r, name := fnRels[m.n(len(fnRels))], m.alias()
		s.rels = append(s.rels, sqlRel{name, r.cols})
		if i == 0 {
			sql = r.alias + " " + name
			continue
		}
		kind := []string{" join ", " left join ", " full join ", " right join "}[m.n(4)]
		left, right := &sqlScope{rels: s.rels[:i]}, &sqlScope{rels: s.rels[i:]}
		typ := []sqlType{sqlInt, sqlInt, fnChar, sqlText, fnDate, fnInet, fnNum}[m.n(7)]
		on := m.expr(typ, left, 1) + " = " + m.expr(typ, right, 1)
		if kind == " full join " { // PostgreSQL has to find a clause to merge or hash
			on = s.rels[i-1].alias + "." + []string{"id", "id + 1"}[m.n(2)] + " = " + name + ".id"
		}
		if m.rare(25) && kind != " full join " {
			on += " and " + m.expr(sqlBool, s, 1)
		}
		sql += kind + r.alias + " " + name + " on " + on
	}
	return " from " + sql, s
}

func (m *fnMaker) where(s *sqlScope, depth int) string {
	if m.n(3) == 0 {
		return ""
	}
	return " where " + m.expr(sqlBool, s, depth+1)
}

func fnStatement(c *choices) (stmts, settings []string) {
	m := &fnMaker{choices: c, sublinks: 2}
	from, s := m.from(nil, 3)
	where := m.where(s, 1)
	var list, by []string
	kind := m.n(8)
	for range 1 + m.n(4) {
		typ := fnOrder[m.n(len(fnOrder))]
		switch {
		case kind > 1:
			list = append(list, m.expr(typ, s, 2))
		case len(by) == 0:
			by = append(by, m.expr([]sqlType{sqlInt, sqlText, fnDate, fnInet, fnNum}[m.n(5)], &sqlScope{rels: s.rels}, 1)+" ")
		default:
			list = append(list, m.aggregate(typ, s, 1))
		}
	}
	if len(by) > 0 {
		list = append(list, strings.TrimSpace(by[0]))
		where += fmt.Sprintf(" group by %d", len(list))
	}
	for i := range list {
		list[i] += " as c" + strconv.Itoa(i+1)
	}
	stmts = []string{"select " + strings.Join(list, ", ") + from + where}
	for _, name := range []string{"enable_hashjoin", "enable_mergejoin", "enable_nestloop", "enable_hashagg"} {
		if m.rare(15) {
			settings = append(settings, "set local "+name+" = false")
		}
	}
	return stmts, settings
}
