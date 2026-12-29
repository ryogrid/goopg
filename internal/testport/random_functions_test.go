package testport

import (
	"fmt"
	"slices"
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
	fnZoned   sqlType = 'Z'
	fnTime    sqlType = 'M'
	fnBig     sqlType = 'B'
	fnInts    sqlType = 'I'
)

// fnTypes are the types with some constants.
var fnTypes = map[sqlType][]string{
	sqlInt:    {"0", "1", "2", "3", "-1", "null::int"},
	sqlText:   {"''::text", "'a'::text", "'ab '::text", "' b'::text", "'日本語'::text", "'ß 日a'::text", "'10.0.0.1/32'::text", "null::text"},
	sqlBool:   {"true", "false", "null::bool"},
	fnChar:    {"'a'::char(4)", "'ab'::char(4)", "''::char(4)", "'b c'::char(4)", "'日本'::char(4)", "null::char(4)"},
	fnVarchar: {"'a'::varchar", "'ab '::varchar(5)", "'a日ß'::varchar", "null::varchar"},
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
	fnZoned:   {"'2020-07-01 12:00+00'::timestamptz", "'2020-01-31 23:30-05'::timestamptz", "null::timestamptz"},
	fnTime:    {"'12:30'::time", "'23:59:59.5'::time", "null::time"},
	fnBig:     {"5000000000", "7::bigint", "-1::bigint", "null::bigint"},
	fnInts:    {"'{1,2,null}'::int[]", "'{}'::int[]", "'{3,1}'::int[]", "null::int[]"},
}

// fnForms are the expressions for each type; "%" and the letter of a type stand for an
// argument.
var fnForms = map[sqlType][]string{
	sqlInt: {"length(%c)", "length(%t)", "octet_length(%c)", "octet_length(%v)", "strpos(%t, %t)", "strpos(%c, %t)", "position(%c in %t)", "ascii(%c)", "(%i + %i)", "(%i - %i)",
		"abs(%i)", "mod(%i, 3)", "(%D - %D)", "extract(year from %D)::int", "extract(dow from %T)::int", "date_part('month', %D)::int", "masklen(%h)", "family(%h)", "lower(%r)", "upper(%r)",
		"length(%x)", "array_length(%C, 1)", "cardinality(%N)", "array_position(%C, %c)", "array_position(%E, %D)", "%e::int", "jsonb_array_length('[1,2]' || %j)", "coalesce(%i, %i)",
		"nullif(%i, %i)", "greatest(%i, %i)", "length(%n)", "sign(%i)::int", "trunc(%e)::int", "bit_length(%x)", "bit_count(%u)::int", "regexp_count(%c, 'b')", "get_byte(%x || 'z', 0)", "case when %b then %i else %i end",
		"num_nulls(%i, %t, %D)", "num_nonnulls(%c, %N)", "width_bucket(%e, 0, 10, 5)", "gcd(%i, 4)", "lcm(%i, 3)", "div(%e, 2)::int", "scale(%e)", "min_scale(%e)", "round(least(%f, 100))::int", "%B::int", "extract(isodow from %D)::int", "extract(week from %Z)::int",
		"extract(minute from %M)::int", "extract(day from %Y)::int", "date_part('second', %T)::int", "array_ndims(%I)", "array_lower(%I, 1)", "array_upper(%C, 1)", "cardinality(%I)", "(%I)[1]", "(%I)[2:3][1]", "array_position(%I, %i)", "regexp_instr(%t, 'b')",
		"char_length(%v)", "(%i / 2)", "(%i %% 2)", "(%i # 3)", "(%i & 3)", "(%i | 4)", "(%i << 2)", "(~ %i)", "least(%i, %i)", "(%D - '2020-01-01')", "hashtext(%t)", "ascii(%t)", "(%j ->> 'a')::int", "bit_count(%x)::int", "octet_length(%u)"},
	sqlText: {"%c::text", "%v::text", "%n::text", "%h::text", "%D::text", "%T::text", "%Y::text", "%j::text", "%r::text", "%x::text", "%u::text", "%e::text", "%f::text", "%b::text", "%C::text", "%E::text", "%N::text",
		"(%t || %t)", "(%c || %t)", "(%c || %c)", "(%v || %c)", "(%h || %t)", "(%D || %t)", "(%T || %t)", "(%t || %Y)", "(%t || %b)", "(%e || %t)", "(%f || %t)", "(%t || %r)", "(%n || %t)", "(%i || %t)", "(%x::text || %t)",
		"lower(%c)", "upper(%t)", "initcap(%c)", "substr(%c, %i)", "substr(%t, 1, 2)", "substring(%c from 2 for 2)", "left(%c, 3)", "right(%c, 2)", "lpad(%c, 5, '*')", "rpad(%c, 6, '.')", "btrim(%c)", "ltrim(%t)",
		"rtrim(%c, 'b')", "reverse(%c)", "repeat(%c, 2)", "replace(%c, ' ', '_')", "translate(%c, 'a ', 'x_')", "split_part(%c, 'b', 1)", "md5(%c)", "md5(%t)", "quote_literal(%c)", "quote_ident(%c)", "quote_nullable(%h)",
		"concat(%c, %h, %b)", "concat_ws('-', %c, %D, %e)", "format('%%s|%%L', %c, %h)", "overlay(%c placing 'X' from 2)", "regexp_replace(%c, ' +$', '#')", "to_char(%D, 'YYYY Mon')", "to_char(%T, 'HH24:MI:SS')",
		"to_char(%e, '990.99')", "to_char(%i, 'S09')", "host(%h)", "abbrev(%h)", "text(%h)", "encode(%x, 'hex')", "(%j ->> 'a')", "(%j ->> 0)", "jsonb_typeof(%j)", "array_to_string(%C, ',')", "array_to_string(%E, ',', '*')",
		"coalesce(%t, %c)", "coalesce(%h::text, %t)", "nullif(%t, %t)", "greatest(%t, %t)", "case when %b then %c else %t end", "to_json(%c)::text", "to_json(%D)::text", "row_to_json(row(%c, %h))::text", "row(%c, %D, %h)::text",
		"starts_with(%c, 'a ')::text", "to_hex(%i)", "chr(65 + abs(%i))",
		"%Z::text", "%M::text", "%B::text", "%I::text", "to_char(%Z, 'YYYY-MM-DD HH24:MI TZH')", "to_char(%Y, 'DD HH24:MI')", "to_char(%f, '9.9EEEE')", "to_char(%B, 'FM999,999,999,999')", "regexp_replace(%t, '[ab]', '<\\&>', 'g')", "regexp_substr(%t, 'b.')",
		"substring(%t from 'a(.)')", "substring(%c, 2)", "array_to_string(regexp_split_to_array(%t, ' '), '/')", "array_to_string(string_to_array(%t, 'b'), '+', '?')", "concat(%c, %v, %n)", "concat_ws(%t, %c, null, %T)", "format('%%1$s %%1$s %%2$I', %t, %n)",
		"trim(leading 'a' from %c)", "trim(both from %v)", "left(%t, -1)", "right(%t, -1)", "lpad(%t, 4)", "encode(%x, 'base64')", "encode(%x, 'escape')", "jsonb_pretty(%j)", "json_build_object('a', %T, 'b', %e)::text", "jsonb_build_array(%Z, %Y)::text", "array_to_json(%I)::text",
		"array_to_json(%E)::text", "to_json(%T)::text", "to_json(%f)::text", "(%j #>> '{a}')", "(%j #>> '{0}')", "jsonb_extract_path_text(%j, 'a')", "pg_typeof(coalesce(%i, %e))::text", "pg_typeof(%D + %Y)::text", "pg_typeof(%i * %B)::text", "pg_typeof(greatest(%f, %i))::text",
		"normalize(%t)", "unistr('\\0061' || %t)", "to_char(%i, 'RN')", "split_part(%t, 'b', -1)", "casefold(%t)", "reverse(%t)", "least(%c, %t)", "%b::int::text", "quote_literal(%e)", "to_bin(%i)", "timezone('UTC', %Z)::text", "substring(%x from 1 for 1)::text"},
	sqlBool: {"(%c = %c)", "(%c = %t)", "(%c < %c)", "(%t >= %t)", "(%v = %c)", "(%n = %t)", "(%h = %h)", "(%h << '10.0.0.0/8'::inet)", "(%h > %h)", "(%e = %i)", "(%f = %e)", "(%f > %f)", "(%D < %T)", "(%D = %D)", "(%T > %D)",
		"(%Y = %Y)", "(%Y > %Y)", "(%j @> %j)", "(%j = %j)", "(%j ? 'a')", "(%r @> %i)", "(%r && %r)", "(%r = %r)", "isempty(%r)", "(%x = %x)", "(%u = %u)", "(%C @> %C)", "(%c = any (%C))", "(%D = any (%E))", "(%e = any (%N))",
		"(%C = %C)", "(%c like 'a%%')", "(%c ~ ' $')", "(%t like %t || '%%')", "(%c in (%c, 'ab'))", "(%c in ('a', 'ab ', null))", "(%t in ('a', %t))", "(%h in ('10.0.0.1', %h))", "(%D between %D and %D)", "(%c is distinct from %c)",
		"(%h is null)", "(%c is not null)", "(%b and %b)", "(%b or %b)", "(not %b)", "(%b is true)", "(%i < %i)", "(%i = %e)", "coalesce(%b, false)", "(%e <> all (%N))", "((%c, %i) = (%c, %i))", "((%D, %i) < (%D, %i))",
		"(%Z = %Z)", "(%Z > %T)", "(%D <= %Z)", "(%M < %M)", "(%B > %i)", "(%B = %e)", "(%B < %f)", "(%I && %I)", "(%I <@ %I)", "(%i = any (%I))", "(%i > all (%I))", "(%I < %I)", "(%i <@ %r)", "(%r << %r)", "(%r -|- %r)", "(%r @> %r)", "upper_inc(%r)", "lower_inf(%r)", "(%i <@ any (array[%r, %r]))",
		"(%j ?| array['a', 'b'])", "(%j <@ '{\"a\": 1, \"b\": 2}')", "(%h <<= %h)", "(%h && %h)", "inet_same_family(%h, %h)", "isfinite(%D)", "isfinite(%Y)", "starts_with(%t, %t)", "(%t ^@ 'a')", "(%t similar to '(a|b)%%')", "(%t ilike 'A%%')", "(%n like 'a%%')", "(%t collate \"C\" < %t)",
		"((%D, %D) overlaps (%D, %D))", "(row(%i, %t) is null)", "(row(%i, %c) is not null)", "(row(%i, %c) = row(%i, %c))", "(%i between symmetric %i and %i)", "(%c between %c and %t)", "(%x < %x)", "(%u < %u)", "(%Y between '0' and %Y)", "(%N = %N)", "(%b <> %b)", "(%b is unknown)", "(%c = any ('{a,b}'))", "(%h = any (array[%h, '::1']))",
		"('{\"a\": 1}' @> %j)", "pg_input_is_valid(%t, 'int')", "(%e between %i and %f)", "(%n = %c)", "(%n in ('ab', %n))", "regexp_like(%t, 'A', 'i')"},
	fnChar:    {"%t::char(4)", "%h::text::char(4)", "coalesce(%c, 'x')", "nullif(%c, %c)", "greatest(%c, %c)", "case when %b then %c end", "%i::char(4)", "(%C)[1]"},
	fnVarchar: {"%t::varchar(4)", "%c::varchar", "coalesce(%v, 'q ')", "%h::varchar"},
	fnName:    {"%c::name", "%t::name"},
	fnNum: {"(%e + %e)", "(%e * %i)", "(%e - %i)", "round(%e, 1)", "abs(%e)", "%i::numeric", "coalesce(%e, %i)", "greatest(%e, %i)", "trunc(%e)", "extract(epoch from %Y)", "(%N)[1]", "nullif(%e, %i)", "%e::numeric(8,1)", "ceil(%e)", "power(%e, 2)", "sqrt(abs(%e))", "mod(%e, 2)", "div(%e, 2)", "round(%e, -1)", "trunc(%e, 1)", "least(%e, %i, 0.5)", "%B::numeric", "(%e / 3)", "(- %e)", "sign(%e)", "ln(abs(%e) + 1)", "exp(%e)", "trim_scale(%e)", "extract(second from %T)", "extract(epoch from %Z)",
		"extract(epoch from %T - %D)", "to_number('12.5' || %i, '99.99')", "extract(julian from %D)", "(%j -> 'a')::numeric", "factorial(abs(%i))", "case when %b then %i else %e end", "nullif(%i, 1.0)", "%f::numeric(30,2)", "(%B * %B)::numeric"},
	fnFloat: {"(%f + %i)", "(%f * %e)", "%e::float8", "abs(%f)", "%i::float8", "coalesce(%f, %i)", "date_part('hour', %T)", "greatest(%f, %e)", "sqrt(abs(%i))", "power(%i, 2)", "(%i ^ 2)", "exp(0.5 * %i)", "ln(abs(%f) + 1)", "round(%f)", "floor(%f)", "ceil(%f)", "sin(%i)", "atan2(%i, 2)", "degrees(%i)", "sign(%f)", "(%f / 3)", "(- %f)", "date_part('epoch', %Y)", "date_part('epoch', %D)", "cbrt(%i)", "(%f - %B)", "erf(%i)", "log(abs(%f) + 1)"},
	fnDate:  {"(%D + %i)", "(%D - %i)", "%T::date", "coalesce(%D, %D)", "greatest(%D, %D)", "make_date(2020, 1 + abs(%i) %% 12, 1)", "(%E)[1]", "case when %b then %D else %D end", "to_date('2020-0' || (1 + abs(%i) %% 5), 'YYYY-MM')", "%Z::date", "least(%D, %D)", "(%i + %D)", "make_date(1999 + %i, 2, 28)", "date_trunc('week', %D)::date", "greatest(%D, '2000-01-01')", "nullif(%D, %D)", "coalesce(%D, '2000-01-01')", "to_timestamp('31 Jan 2020', 'DD Mon YYYY')::date"},
	fnStamp: {"(%D + %Y)", "(%T - %Y)", "%D::timestamp", "date_trunc('month', %T)", "date_trunc('day', %D::timestamp)", "coalesce(%T, %D)", "least(%T, %D)", "(%D + %M)", "%Z::timestamp", "(%Z at time zone 'UTC')", "make_timestamp(2020, 1 + abs(%i) %% 12, 3, 4, 5, 6.5)", "date_bin('15 minutes', %T, '2020-01-01')", "(%Y + %D)", "case when %b then %T else %D end", "date_trunc('quarter', %T)", "(%T + '1 mon')", "greatest(%T, '2000-01-01')", "%T::timestamp(0)"},
	fnZoned: {"(%Z + %Y)", "(%Z - %Y)", "%T::timestamptz", "%D::timestamptz", "(%T at time zone 'Asia/Tokyo')", "date_trunc('day', %Z)", "date_trunc('day', %Z, 'Asia/Tokyo')", "coalesce(%Z, %T)", "greatest(%Z, %D)", "make_timestamptz(2020, 1, 2, 3, 4, %i + 2.25)", "to_timestamp(%i)", "to_timestamp(%f + 1.5)", "date_add(%Z, %Y)", "case when %b then %Z else %D end", "nullif(%Z, %T)"},
	fnTime:  {"(%M + %Y)", "(%M - %Y)", "%T::time", "%Y::time", "make_time(abs(%i) %% 24, 5, 6.25)", "coalesce(%M, '01:02')", "greatest(%M, %M)", "%Z::time", "%M::time(0)"},
	fnBig:   {"%i::bigint", "(%B + %i)", "(%B * %i)", "(%B - %B)", "abs(%B)", "%e::bigint", "coalesce(%B, %i)", "greatest(%i, %B)", "bit_count(%x)", "(%i * %i::bigint)", "mod(%B, 3)", "(- %B)", "extract(epoch from %Z)::bigint", "case when %b then %i else %B end", "(%B / 2)", "(%B & 255)"},
	fnInts: {"(%I || %i)", "(%i || %I)", "(%I || %I)", "array[%i, %i]", "array_append(%I, %i)", "array_prepend(%i, %I)", "array_remove(%I, %i)", "array_replace(%I, 1, %i)", "(%I)[2:]", "array_fill(%i, array[2])", "trim_array(%I, 0)", "array_positions(%I, %i)", "coalesce(%I, array[%i])", "case when %b then %I else %I end",
		"array(select %i)", "string_to_array(nullif(%i::text, ''), ',')::int[]", "array_reverse(%I)", "array_sort(%I)", "nullif(%I, %I)", "greatest(%I, %I)"},
	fnSpan: {"(%T - %T)", "(%Y + %Y)", "(%Y * %i)", "age(%T, %T)", "make_interval(days => %i)", "justify_hours(%Y)", "(- %Y)", "coalesce(%Y, '3 h')", "(%T - %D)", "(%Z - %Z)", "(%Z - %D)", "(%Z - %T)", "(%D - %T)", "(%M - %M)", "%M::interval", "(%Y / 2)", "(%i * %Y)", "(%Y * 1.5)", "(%Y - %Y)", "justify_days(%Y)", "justify_interval(%Y)", "make_interval(hours => %i, secs => 1.5)", "age(%T)", "date_trunc('hour', %Y)", "greatest(%Y, %Y)", "nullif(%Y, %Y)", "(%i || ' days')::interval", "extract(epoch from %Y)::int * '1 s'::interval"},
	fnInet: {"set_masklen(%h, 8)", "network(%h)::inet", "broadcast(%h)", "coalesce(%h, '1.2.3.4')", "netmask(%h)", "greatest(%h, %h)", "case when %b then %h end", "hostmask(%h)", "(%h + %i)", "(~ %h)", "nullif(%h, %h)", "inet_merge('10.0.0.0/8', '10.1.0.0' + %i)::inet", "network(%h)", "(%h::cidr)::inet"},
	fnJSON: {"(%j || %j)", "to_jsonb(%c)", "to_jsonb(%h)", "to_jsonb(%D)", "to_jsonb(%e)", "to_jsonb(%C)", "to_jsonb(%b)", "jsonb_build_object('k', %c, 'd', %T)", "jsonb_build_array(%i, %t, %h, %r)", "(%j -> 'a')", "(jsonb_build_object('a', %i) - 'a')",
		"to_jsonb(row(%c, %e))", "coalesce(%j, '{}')", "jsonb_strip_nulls(%j)", "to_jsonb(%Z)", "to_jsonb(%f)", "to_jsonb(%I)", "to_jsonb(%E)", "to_jsonb(%Y)", "to_jsonb(%r)", "to_jsonb(%t)", "to_json(%c)::jsonb", "jsonb_build_object(%i, %B)", "jsonb_object(array['a', %t])", "(%j #> '{a}')", "(%j -> 0)", "(jsonb_build_array(%j) - 0)", "(jsonb_build_object('b', %j) - 'a')", "(jsonb_build_object('b', %j) #- '{a}')",
		"jsonb_set(jsonb_build_object('b', %j), '{a}', to_jsonb(%i))", "jsonb_insert(jsonb_build_object('c', %j), '{b}', '5')", "case when %b then %j else %j end", "greatest(%j, %j)", "nullif(%j, %j)", "jsonb_extract_path(%j, 'a')", "row_to_json(row(%i, %D))::jsonb", "to_jsonb(row(%h, %x))", "json_build_array(%c, %N)::jsonb"},
	fnRange: {"int4range(%i, null)", "(%r * %r)", "coalesce(%r, 'empty')", "range_merge(%r, %r)", "int4range(1, 2 + abs(%i), '[]')", "(%r + %r)", "int4range(null, %i)", "nullif(%r, %r)", "greatest(%r, %r)", "case when %b then %r else %r end"},
	fnBytes: {"(%x || %x)", "convert_to(%c, 'UTF8')", "convert_to(%t, 'UTF8')", "substr(%x, 1, 1)", "coalesce(%x, 'q')", "sha256(%x)", "decode(encode(%x, 'base64'), 'base64')", "substring(%x from 2)", "overlay(%x placing 'q' from 1)", "set_byte('abc'::bytea, 1, 65 + abs(%i))", "btrim(%x, 'a')", "reverse(%x)", "decode(to_hex(16 + abs(%i)), 'hex')", "case when %b then %x else 'z' end", "greatest(%x, %x)", "sha224(%x)", "nullif(%x, %x)"},
	fnBits:  {"(%u & %u)", "(%u | %u)", "(~ %u)", "(%u << 1)", "%i::bit(3)", "(%u # %u)", "(%u >> 1)", "coalesce(%u, '111')", "set_bit(%u, 0, 1)", "overlay(%u placing b'0' from 1)", "(%u::int + 1)::bit(3)", "nullif(%u, %u)", "case when %b then %u else b'001' end"},
	fnChars: {"(%C || %c)", "(%c || %C)", "(%C || %C)", "array[%c, %c]", "array_append(%C, %c)", "array_remove(%C, %c)", "array_replace(%C, 'a', %c)", "(%C)[1:1]", "coalesce(%C, '{}')", "array[%c] || 'z'::char(4)"},
	fnDates: {"(%E || %D)", "array[%D, %D]", "array_prepend(%D, %E)", "array_remove(%E, %D)", "(%E || %E)"},
	fnNums:  {"(%N || %e)", "(%N || %i)", "array[%e, %i]", "array_append(%N, %i)", "array_cat(%N, %N)", "(%i || %N)"},
}

// fnOrder has the types in a fixed order.
var fnOrder = []sqlType{sqlInt, sqlText, sqlBool, fnChar, fnVarchar, fnName, fnNum, fnFloat, fnDate, fnStamp, fnSpan, fnInet, fnJSON, fnRange, fnBytes, fnBits, fnChars, fnDates, fnNums, fnZoned, fnTime, fnBig, fnInts}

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
	switch m.n(10) {
	case 0, 1:
		return m.inFunction(), nil
	case 2:
		return m.change(), nil
	case 3:
		return m.ordered(), nil
	case 4:
		return m.set(), nil
	}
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

var fnTypeNames = map[sqlType]string{
	sqlInt: "int", sqlText: "text", sqlBool: "bool", fnChar: "char(4)", fnVarchar: "varchar(5)", fnName: "name", fnNum: "numeric(6,2)", fnFloat: "float8", fnDate: "date",
	fnStamp: "timestamp", fnSpan: "interval", fnInet: "inet", fnJSON: "jsonb", fnRange: "int4range", fnBytes: "bytea", fnBits: "bit(3)", fnChars: "char(4)[]", fnDates: "date[]",
	fnNums: "numeric[]", fnZoned: "timestamptz", fnTime: "time", fnBig: "bigint", fnInts: "int[]",
}

// fnUnequal are types with equal values that look different, so that it is not
// determined which one DISTINCT or UNION returns.
var fnUnequal = []sqlType{fnChar, fnVarchar, fnNum, fnFloat, fnSpan, fnJSON, fnChars, fnNums, fnInet}

func (m *fnMaker) anyType(but ...sqlType) sqlType {
	for {
		if t := fnOrder[m.n(len(fnOrder))]; !slices.Contains(but, t) {
			return t
		}
	}
}

// table is one table, whose id is unique.
func (m *fnMaker) table() (string, *sqlScope) {
	r, name := fnRels[m.n(len(fnRels)-1)], m.alias()
	return r.alias + " " + name, &sqlScope{rels: []sqlRel{{name, r.cols}}}
}

// inFunction has the expressions in a function in PL/pgSQL or SQL.
func (m *fnMaker) inFunction() []string {
	from, s := m.table()
	rel := s.rels[0]
	in := &sqlScope{rels: []sqlRel{{alias: "fn"}}}
	var params, args []string
	for _, c := range rel.cols {
		if m.n(2) == 0 {
			in.rels[0].cols = append(in.rels[0].cols, c)
			params = append(params, c.name+" "+fnTypeNames[c.typ])
			args = append(args, rel.alias+"."+c.name)
		}
	}
	typ := m.anyType()
	name := fnTypeNames[typ]
	value := func() string { return m.expr(typ, in, 2) }
	language, body := "plpgsql", ""
	switch m.n(6) {
	case 0:
		body = "begin return " + value() + "; end"
	case 1:
		body = "declare x " + name + " := " + value() + "; begin if x is null then x := " + value() + "; end if; return x; end"
	case 2:
		body = "begin if " + m.expr(sqlBool, in, 1) + " then return " + value() + "; end if; return " + value() + "; end"
	case 3:
		body = "declare x " + name + "; begin select " + value() + " into x; return x; end"
	case 4: // the value of another type is assigned
		from := map[sqlType][]sqlType{sqlInt: {fnNum, fnBig, fnFloat}, sqlText: {fnChar, sqlInt, fnDate, fnInet, sqlBool}, fnNum: {sqlInt, fnFloat}, fnFloat: {fnNum, sqlInt}, fnStamp: {fnDate, fnZoned}, fnZoned: {fnStamp, fnDate}, fnDate: {fnStamp}, fnChar: {sqlText, fnVarchar}, fnVarchar: {fnChar, sqlText}, fnBig: {sqlInt, fnNum}}[typ]
		if len(from) == 0 {
			from = []sqlType{typ}
		}
		body = "declare x " + name + "; begin x := " + m.expr(from[m.n(len(from))], in, 1) + "; return x; end"
	default:
		language, body = "sql", "select "+value()
	}
	return []string{"create function pg_temp.fn(" + strings.Join(params, ", ") + ") returns " + name + " language " + language + []string{"", " stable", " immutable"}[m.n(3)] + " as $fn$ " + body + " $fn$",
		"select " + rel.alias + ".id, pg_temp.fn(" + strings.Join(args, ", ") + ") as c1 from " + from}
}

// change is INSERT or UPDATE with expressions in SET, WHERE and RETURNING.
func (m *fnMaker) change() []string {
	target := []sqlRel{fnRels[0], fnRels[2]}[m.n(2)] // their partitions take a k that is NULL
	s := &sqlScope{rels: []sqlRel{{"n", target.cols}}}
	from, source := "", s
	insert := m.n(2) == 0
	if insert {
		// Another table: a scan of foreign partitions sees rows that were written before
		// it began.
		r, name := fnRels[1], m.alias()
		from, source = r.alias+" "+name, &sqlScope{rels: []sqlRel{{name, r.cols}}}
	}
	var names, values []string
	for _, c := range target.cols[2:] {
		if m.n(3) == 0 {
			names = append(names, c.name)
			values = append(values, m.expr(c.typ, source, 2))
		}
	}
	if len(names) == 0 {
		names, values = []string{target.cols[2].name}, []string{m.expr(target.cols[2].typ, source, 2)}
	}
	returning := " returning n.*, " + m.expr(m.anyType(), &sqlScope{rels: s.rels}, 1) + " as c1"
	check := "select * from " + target.alias
	if insert {
		return []string{"insert into " + target.alias + " as n (id, " + strings.Join(names, ", ") + ") select " + source.rels[0].alias + ".id + 100, " + strings.Join(values, ", ") + " from " + from + m.where(source, 1) + returning, check}
	}
	for i := range names {
		names[i] += " = " + values[i]
	}
	return []string{"update " + target.alias + " as n set " + strings.Join(names, ", ") + m.where(s, 1) + returning, check}
}

// ordered has window functions and functions that return sets.
func (m *fnMaker) ordered() []string {
	from, s := m.table()
	id := s.rels[0].alias + ".id"
	typ := m.anyType()
	e := m.expr(typ, s, 2)
	if m.n(2) == 0 {
		sets := []string{"unnest(%C)", "unnest(%I)", "unnest(%E)", "generate_series(%i, %i)", "generate_series(1, %i, 2)", "jsonb_array_elements(jsonb_build_array(%j, %c))", "jsonb_array_elements_text(jsonb_build_array(%j, %t))",
			"string_to_table(%t, 'b')", "regexp_split_to_table(%c, 'b')", "(regexp_matches(%t, '[ab]', 'g'))[1]", "generate_subscripts(%C, 1)", "jsonb_object_keys(jsonb_build_object('a', %j, 'b', 1))", "generate_series(%D, %D + 2, '1 day')", "unnest(array[%h, %h])"}
		set := m.fill(sets[m.n(len(sets))], s, 1)
		if m.n(2) == 0 {
			return []string{"select " + id + ", " + set + " as c1, " + e + " as c2 from " + from}
		}
		return []string{"select " + id + ", u.x as c1, " + e + " as c2 from " + from + " left join lateral (select " + set + ") u(x) on true"}
	}
	over := " over (partition by " + m.expr([]sqlType{sqlInt, sqlText, fnChar, fnDate, sqlBool, fnInet, fnNum}[m.n(7)], s, 1) + " order by " + id + []string{"", " desc", " rows between 1 preceding and 1 following", " rows between current row and unbounded following"}[m.n(4)] + ")"
	if m.n(3) == 0 {
		over = " over (order by " + id + ")"
	}
	call := []string{"lag(" + e + ")", "lead(" + e + ", 2)", "first_value(" + e + ")", "last_value(" + e + ")", "nth_value(" + e + ", 2)", "array_agg(" + e + ")", "count(" + e + ")", "row_number()", m.fill("sum(%e)", s, 1), m.fill("max(%c)", s, 1), m.fill("min(%h)", s, 1), m.fill("string_agg(%c, '-')", s, 1), m.fill("sum(%i)", s, 1), m.fill("avg(%e)", s, 1), m.fill("sum(%Y)", s, 1)}
	return []string{"select " + id + ", " + call[m.n(len(call))] + over + " as c1, " + call[m.n(len(call))] + over + " as c2 from " + from}
}

// set is a set operation, DISTINCT or a prepared statement.
func (m *fnMaker) set() []string {
	from, s := m.from(nil, 2)
	typ := m.anyType(fnUnequal...)
	one := "select " + m.expr(typ, s, 2) + " as c1" + from + m.where(s, 1)
	switch m.n(3) {
	case 0:
		return []string{"select distinct" + strings.TrimPrefix(one, "select")}
	case 1:
		return []string{"deallocate all", "set local plan_cache_mode = " + []string{"force_generic_plan", "force_custom_plan"}[m.n(2)],
			"prepare fnp(" + fnTypeNames[typ] + ") as " + one + " union all select $1", "execute fnp(" + m.expr(typ, &sqlScope{}, 0) + ")"}
	}
	from, s = m.from(nil, 2)
	return []string{one + []string{" union ", " union all ", " except ", " intersect ", " except all "}[m.n(5)] + "select " + m.expr(typ, s, 2) + from + m.where(s, 1)}
}
