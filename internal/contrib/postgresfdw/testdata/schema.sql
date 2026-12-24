-- Objects the expression fixtures refer to. The oracle and the Go tests both
-- run this file, so it stays within what goopg accepts. Functions named *_ext
-- and operator === are made members of the extension the server lists; the others are not.
CREATE TYPE user_enum AS ENUM ('foo', 'bar', 'it''s');
CREATE DOMAIN dom_int AS int;
CREATE FUNCTION f_ext(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1; END';
CREATE FUNCTION f_local(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1; END';
CREATE FUNCTION f_stable_ext(int) RETURNS int LANGUAGE plpgsql STABLE AS 'BEGIN RETURN $1; END';
CREATE FUNCTION f_text_ext(text, int) RETURNS text LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1; END';
CREATE FUNCTION f_strict_ext(int, text) RETURNS int LANGUAGE plpgsql IMMUTABLE STRICT AS 'BEGIN RETURN $1; END';
CREATE FUNCTION f_over_ext(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN 1; END';
CREATE FUNCTION f_over_ext(text) RETURNS int LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN 2; END';
CREATE SCHEMA s2;
CREATE FUNCTION s2.f_ext(bigint) RETURNS bigint LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1; END';
CREATE FUNCTION same_ext(int, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN $1 = $2; END';
CREATE FUNCTION f_regclass_ext(regclass, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regtype_ext(regtype, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regprocedure_ext(regprocedure, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regproc_ext(regproc, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regoperator_ext(regoperator, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regoper_ext(regoper, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regnamespace_ext(regnamespace, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regconfig_ext(regconfig, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regdictionary_ext(regdictionary, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regrole_ext(regrole, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE FUNCTION f_regcollation_ext(regcollation, int) RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS 'BEGIN RETURN true; END';
CREATE OPERATOR === (LEFTARG = int, RIGHTARG = int, FUNCTION = same_ext);
CREATE OPERATOR ==== (LEFTARG = int, RIGHTARG = int, FUNCTION = same_ext);
CREATE FUNCTION least_accum(anyelement, VARIADIC anyarray) RETURNS anyelement LANGUAGE sql AS 'SELECT least($1, min($2[i])) FROM generate_subscripts($2, 1) g(i)';
CREATE AGGREGATE least_ext(VARIADIC items anyarray) (stype = anyelement, sfunc = least_accum);
CREATE AGGREGATE least_local(VARIADIC items anyarray) (stype = anyelement, sfunc = least_accum);
CREATE TABLE ft (
	c1 int, c2 int, i2 smallint, i8 bigint, f4 real, f8 double precision,
	n numeric, n2 numeric(10,2),
	t text, v varchar(10), vv varchar, c char(5), ch "char", nm name,
	b boolean, by bytea,
	d date, tm time, tmz timetz, ts timestamp, tsz timestamptz, ts3 timestamp(3), iv interval,
	u uuid, bt bit(4), vb bit varying, j json, jb jsonb,
	ia int[], ta text[], va varchar(10)[], na numeric[],
	tc text COLLATE "C", vc varchar(5) COLLATE "POSIX",
	e user_enum, m money, pt point, r int4range, ip inet, o oid,
	"Mixed Name" int, opt int, dm dom_int,
	rc regclass
);
CREATE TABLE fs (x int, y text, z bpchar, w int);
