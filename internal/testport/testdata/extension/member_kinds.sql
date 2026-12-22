CREATE EXTENSION pg_prewarm;
CREATE FUNCTION int_abs(int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT abs($1)';
CREATE OPERATOR === (LEFTARG = int, RIGHTARG = int, PROCEDURE = int4eq, COMMUTATOR = ===);
CREATE OPERATOR public.<^ (LEFTARG = int4, RIGHTARG = int4, PROCEDURE = int4eq);
CREATE OPERATOR public.=^ (LEFTARG = int4, RIGHTARG = int4, PROCEDURE = int4lt);
CREATE OPERATOR public.>^ (LEFTARG = int4, RIGHTARG = int4, PROCEDURE = int4gt);
CREATE OPERATOR FAMILY my_op_family USING btree;
CREATE FUNCTION my_op_cmp(a int, b int) RETURNS int AS
  $$BEGIN RETURN btint4cmp(a, b); END $$ LANGUAGE plpgsql;
CREATE OPERATOR CLASS my_op_class FOR TYPE int USING btree FAMILY my_op_family AS
  OPERATOR 1 public.<^, OPERATOR 3 public.=^, OPERATOR 5 public.>^, FUNCTION 1 my_op_cmp(int, int);
CREATE TEXT SEARCH CONFIGURATION public.custom_search (COPY = pg_catalog.english);
CREATE TEXT SEARCH DICTIONARY custom_dict (TEMPLATE = pg_catalog.simple);
CREATE FUNCTION least_accum(anyelement, VARIADIC anyarray) RETURNS anyelement LANGUAGE sql AS
  'SELECT least($1, min($2[i])) FROM generate_subscripts($2,1) g(i)';
CREATE AGGREGATE least_agg(VARIADIC items anyarray) (STYPE = anyelement, SFUNC = least_accum);

-- the statements of the postgres_fdw regression test
ALTER EXTENSION pg_prewarm ADD FUNCTION int_abs(int);
ALTER EXTENSION pg_prewarm ADD OPERATOR === (int, int);
ALTER EXTENSION pg_prewarm ADD TEXT SEARCH CONFIGURATION public.custom_search;
ALTER EXTENSION pg_prewarm ADD TEXT SEARCH DICTIONARY custom_dict;
ALTER EXTENSION pg_prewarm ADD FUNCTION least_accum(anyelement, VARIADIC anyarray);
ALTER EXTENSION pg_prewarm ADD AGGREGATE least_agg(VARIADIC items anyarray);
ALTER EXTENSION pg_prewarm ADD OPERATOR CLASS my_op_class USING btree;
ALTER EXTENSION pg_prewarm ADD FUNCTION my_op_cmp(a int, b int);
ALTER EXTENSION pg_prewarm ADD OPERATOR FAMILY my_op_family USING btree;
ALTER EXTENSION pg_prewarm ADD OPERATOR public.<^(int, int);
ALTER EXTENSION pg_prewarm ADD OPERATOR public.=^(int, int);
\dx+ pg_prewarm

ALTER EXTENSION pg_prewarm ADD OPERATOR === (int, int);
ALTER EXTENSION pg_prewarm ADD OPERATOR CLASS my_op_class USING btree;
ALTER EXTENSION pg_prewarm DROP OPERATOR public.>^(int, int);
ALTER EXTENSION pg_prewarm ADD OPERATOR ==== (int, text);
ALTER EXTENSION pg_prewarm ADD OPERATOR public.@@@@ (NONE, int);
ALTER EXTENSION pg_prewarm ADD OPERATOR CLASS nosuch USING btree;
ALTER EXTENSION pg_prewarm ADD OPERATOR FAMILY my_op_family USING hash;
ALTER EXTENSION pg_prewarm ADD OPERATOR CLASS my_op_class USING nosuch;
ALTER EXTENSION pg_prewarm ADD TEXT SEARCH CONFIGURATION nosuch;
ALTER EXTENSION pg_prewarm ADD TEXT SEARCH DICTIONARY public.nosuch;

DROP OPERATOR === (int, int);
DROP OPERATOR CLASS my_op_class USING btree;
DROP OPERATOR FAMILY my_op_family USING btree;
DROP TEXT SEARCH CONFIGURATION custom_search;
DROP TEXT SEARCH DICTIONARY custom_dict;
DROP AGGREGATE least_agg(VARIADIC items anyarray);

ALTER EXTENSION pg_prewarm DROP OPERATOR CLASS my_op_class USING btree;
ALTER EXTENSION pg_prewarm DROP FUNCTION my_op_cmp(a int, b int);
ALTER EXTENSION pg_prewarm DROP OPERATOR FAMILY my_op_family USING btree;
ALTER EXTENSION pg_prewarm DROP OPERATOR public.<^(int, int);
ALTER EXTENSION pg_prewarm DROP AGGREGATE least_agg(VARIADIC items anyarray);
ALTER EXTENSION pg_prewarm DROP FUNCTION least_accum(anyelement, VARIADIC anyarray);
\dx+ pg_prewarm
DROP OPERATOR CLASS my_op_class USING btree;
DROP EXTENSION pg_prewarm;
SELECT oprname FROM pg_operator WHERE oid >= 16384 ORDER BY 1;
SELECT opcname FROM pg_opclass WHERE oid >= 16384;
SELECT cfgname FROM pg_ts_config WHERE oid >= 16384;
SELECT dictname FROM pg_ts_dict WHERE oid >= 16384;
SELECT count(*) FROM pg_depend WHERE deptype = 'e' AND objid >= 16384;
