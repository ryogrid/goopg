-- Prints the results of PostgreSQL's immutable built-in functions, casts and
-- operators for sample constants, one call per line and tab separated: kind (F
-- function call, C cast, T cast to a type with a modifier, O operator, I input
-- function, with the type instead of a function), OID of the function or operator, result
-- type, result ("!" for an error, \N for NULL), then type OID and text of each
-- argument.
-- TestFoldableFunctions compares goopg's evaluator with it; see foldable.tsv.
--
--   psql -XqAt -f consteval.sql >consteval.out   (UTF8 database, C locale)
SET datestyle = 'ISO, MDY';
SET timezone = 'America/New_York';
CREATE TEMP TABLE sample (typ regtype, n int, v text);
INSERT INTO sample
SELECT t::regtype, n, v FROM (VALUES
	('int2', '{0,1,-7,12,32767}'::text[]),
	('int4', '{0,1,-7,3,100,2147483647}'),
	('int8', '{0,1,-7,5,3000000000,9223372036854775807}'),
	('numeric', '{0,1,-1.5,7,3.14159,1000000.250,0.0001,2.50}'),
	('text', '{"",a,"Foo bar",it''s,ab%," x ",été,12,"a,b",10,"b\\c"}'),
	('varchar', '{"",a,"Foo bar"," x ",日本}'),
	('bpchar', '{"","a  ","Foo bar"," x "}'),
	('name', '{a,Foo,pg_class}'),
	('"char"', '{a,Z}'),
	('bool', '{t,f}'),
	('oid', '{0,1,4294967295}'),
	('bytea', '{"\\x","\\x00ff","\\x616263"}'),
	('bit', '{1010,1,0110,00000000000000000000000000000101}'),
	('varbit', '{"",1010,1,0110}'),
	('date', '{2020-02-29,1999-12-31,2000-01-01,infinity,0044-03-15 BC}'),
	('time', '{00:00:00,12:34:56.789,23:59:59}'),
	('timetz', '{00:00:00+00,12:34:56.789-05,23:59:59+09}'),
	('timestamp', '{2020-02-29 12:34:56.789,1999-12-31 23:59:59,2000-01-01 00:00:00,infinity}'),
	('interval', '{1 day,1 mon -2 days 03:04:05.6,-01:00:00,00:00:00,1 year 2 mons,36:00:00}'),
	('uuid', '{a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11,00000000-0000-0000-0000-000000000000}'),
	('int4[]', '{"{}","{1,2,3}","{3,NULL,1}","{7}"}'),
	('text[]', '{"{}","{a,b}","{b,NULL,\"x y\"}"}')
) s(t, vs), unnest(vs) WITH ORDINALITY u(v, n);

CREATE TEMP TABLE input (typ regtype, v text);
\copy input FROM 'consteval_input.txt'

CREATE FUNCTION pg_temp.try(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE r text;
BEGIN
	EXECUTE q INTO r;
	RETURN r;
EXCEPTION WHEN OTHERS THEN
	RETURN '!';
END $$;

WITH proc AS (
	SELECT p.oid, p.proname, p.prorettype, 
		ARRAY(SELECT unnest(p.proargtypes::oid[])) AS args, p.pronargs, p.provariadic
	FROM pg_proc p
	WHERE p.oid < 10000 AND provolatile = 'i' AND NOT proretset AND prokind = 'f'
	  AND prolang <> 14 AND pronargs BETWEEN 1 AND 4 AND provariadic = 0
	  AND prorettype IN (SELECT typ FROM sample UNION SELECT 'int4[]'::regtype UNION SELECT 'text[]'::regtype)
	  AND NOT EXISTS (SELECT FROM unnest(proargtypes::oid[]) a WHERE a NOT IN (SELECT typ FROM sample))
), call AS (
	SELECT 'F' AS kind, oid AS id, prorettype AS ret, args, format('pg_catalog.%I(', proname) AS before, ', ' AS mid, ')' AS after
	FROM proc WHERE proname !~ '(in|out|recv|send|_support|typmodin|typmodout)$' OR proname IN ('sin','min','asin','join')
	UNION ALL
	SELECT 'C', p.oid, prorettype, args[1:1], '(', '', ')::' || format_type(prorettype, NULL)
	FROM pg_cast c JOIN proc p ON p.oid = castfunc WHERE castsource <> casttarget
	UNION ALL
	SELECT 'O', o.oid, prorettype, args, CASE WHEN oprkind = 'l' THEN 'OPERATOR(pg_catalog.' || oprname || ') (' ELSE '(' END,
		') OPERATOR(pg_catalog.' || oprname || ') (', ')'
	FROM pg_operator o JOIN proc p ON p.oid = oprcode
), pick AS ( -- up to 24 argument lists per call
	SELECT c.*, i, a.vals, a.lits
	FROM call c, generate_series(0, 23) i, LATERAL (
		SELECT array_agg(s.v ORDER BY ord) AS vals,
			array_agg(format('%L::%s', s.v, CASE s.typ WHEN 'bit'::regtype THEN 'bit(' || length(s.v) || ')' WHEN 'bpchar'::regtype THEN 'bpchar' ELSE s.typ::text END) ORDER BY ord) AS lits
		FROM unnest(c.args) WITH ORDINALITY u(t, ord),
			LATERAL (SELECT count(*)::int AS cnt FROM sample WHERE typ = t) k,
			LATERAL (SELECT * FROM sample WHERE typ = t AND n = 1 + (i / (ARRAY[1, 5, 3, 7])[ord] + i * (ord - 1)) % k.cnt) s) a
)
SELECT DISTINCT ON (kind, id, vals) concat_ws(E'\t', kind, id, ret::oid,
	coalesce(pg_temp.try(
		'SELECT CASE WHEN x IS NOT NULL THEN format(''%s'', x) END FROM (SELECT ' || before || array_to_string(lits, mid) || after || ') s(x)'), '\N'),
	(SELECT string_agg(args[k] || E'\t' || vals[k], E'\t' ORDER BY k) FROM generate_subscripts(args, 1) k))
FROM pick WHERE cardinality(vals) = cardinality(args)
ORDER BY kind, id, vals, i;

SELECT concat_ws(E'\t', 'T', c.castfunc, typ::oid,
	coalesce(pg_temp.try(format('SELECT format(''%%s'', %L::%s::%s)', v, CASE typ WHEN 'bit'::regtype THEN 'bit(' || length(v) || ')' WHEN 'bpchar'::regtype THEN 'bpchar' ELSE typ::text END, format_type(typ, m))), '\N'),
	typ::oid, v, 23, m)
FROM (VALUES ('numeric', '{655366,196613,327684}'::int[]), ('bpchar', '{5,9}'), ('varchar', '{5,9}'), ('bit', '{4,8}'), ('varbit', '{2,8}'),
	('timestamp', '{0,1,3}'), ('time', '{0,1,3}'), ('timetz', '{0,1,3}')) t(name, ms), unnest(ms) m, sample s, pg_cast c
WHERE typ = t.name::regtype AND castsource = typ AND casttarget = typ
ORDER BY 1;

SELECT concat_ws(E'\t', 'I', typ::oid, typ::oid, pg_temp.try(format('SELECT format(''%%s'', %L::%s)', v, CASE typ WHEN 'bpchar'::regtype THEN 'bpchar' ELSE typ::text END)), typ::oid, v) FROM input ORDER BY typ, v;
